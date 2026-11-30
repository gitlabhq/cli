package login

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactregistry"
	"gitlab.com/gitlab-org/cli/internal/fsx"
)

// dnfManagedMarker opens every .repo file this command writes. A file without
// it was written by someone else, and is never replaced. It names no command,
// so renaming the command does not disown the files an earlier glab wrote.
const dnfManagedMarker = "# Managed by glab. It rewrites this file."

// dnfHost is where a dnf login writes, and the facts about the machine it
// checks first, so that tests can point it at a temporary directory and claim
// root.
type dnfHost struct {
	goos    string
	geteuid func() int
	// reposDir must exist already: its absence means dnf is not installed.
	reposDir string
	varsDir  string
	keysDir  string
}

func defaultDNFHost(goos string) dnfHost {
	return dnfHost{
		goos:     goos,
		geteuid:  os.Geteuid,
		reposDir: "/etc/yum.repos.d",
		varsDir:  "/etc/dnf/vars",
		keysDir:  "/etc/pki/rpm-gpg",
	}
}

type dnfRepo struct {
	repo *artifactregistry.RPMRepository
	host dnfHost
}

// varName is the dnf variable that holds the token: artoken_<host>_<handle>,
// lowercased, with each '.', '-' and ':' as '_', since dnf takes only
// lowercase letters, digits and '_' in a variable name. It is the name the
// GitLab UI's setup snippet uses, so a host set up by hand and then by glab
// keeps one token file. The handle rather than the repository is in the name
// because a token reaches every repository of its organization.
func (d dnfRepo) varName() string {
	return "artoken_" + strings.NewReplacer(".", "_", "-", "_", ":", "_").Replace(d.repo.Host()+"_"+d.repo.Handle())
}

func (d dnfRepo) repoFile() string { return filepath.Join(d.host.reposDir, d.repo.Name()+".repo") }
func (d dnfRepo) varFile() string  { return filepath.Join(d.host.varsDir, d.varName()) }
func (d dnfRepo) keyFile() string {
	return filepath.Join(d.host.keysDir, "RPM-GPG-KEY-glab-"+d.repo.Name())
}

// render returns the .repo file. It holds no secret: dnf reads the token from
// the variable file, which only root can read, while a .repo file is
// world-readable.
func (d dnfRepo) render() []byte {
	return fmt.Appendf(nil, `%s
[%s]
name=%s
baseurl=%s
username=token
password=$%s
repo_gpgcheck=1
gpgcheck=0
gpgkey=file://%s
metadata_expire=5m
skip_if_unavailable=1
enabled=1
`, dnfManagedMarker, d.repo.Name(), d.repo.Name(), d.repo.BaseURL(), d.varName(), d.keyFile())
}

// preflight rejects a host this login cannot configure, before a token is
// minted for it.
func (d dnfRepo) preflight() error {
	if d.host.goos != "linux" {
		return fmt.Errorf("--dnf configures dnf on Linux only (this is %s)", d.host.goos)
	}
	if d.host.geteuid() != 0 {
		return errors.New("--dnf writes under /etc, so it must run as root: run it with sudo")
	}
	if info, err := os.Stat(d.host.reposDir); err != nil || !info.IsDir() {
		return fmt.Errorf("%s is not a directory; is dnf installed?", d.host.reposDir)
	}
	return d.checkRepoFileIsOurs()
}

// checkRepoFileIsOurs refuses a .repo file that this command did not write,
// or wrote for another registry: the file is named after the repository
// alone, as the GitLab UI's snippet names it, so two registries'
// repositories of one name would share it.
func (d dnfRepo) checkRepoFileIsOurs() error {
	existing, err := os.ReadFile(d.repoFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	scanner := bufio.NewScanner(bytes.NewReader(existing))
	if !scanner.Scan() || scanner.Text() != dnfManagedMarker {
		return fmt.Errorf("%s already exists and glab did not write it; remove it or rename the repository it defines", d.repoFile())
	}
	want := "baseurl=" + d.repo.BaseURL().String()
	for scanner.Scan() {
		if scanner.Text() == want {
			return nil
		}
	}
	return fmt.Errorf("%s configures a repository at another URL; remove it to configure %s", d.repoFile(), d.repo.BaseURL())
}

// login fetches and checks the repository's keys, then writes the key file,
// the token and the .repo file, in that order: dnf never reads a .repo file
// whose key or token is missing.
func (d dnfRepo) login(ctx context.Context, httpClient *http.Client, token string) (*artifactregistry.PublicKeys, error) {
	keys, err := artifactregistry.FetchRPMKeys(ctx, httpClient, d.repo, token)
	if err != nil {
		return nil, err
	}
	for _, dir := range []string{d.host.keysDir, d.host.varsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	if err := fsx.WriteWorldReadable(d.keyFile(), keys.Armored); err != nil {
		return nil, fmt.Errorf("writing %s: %w", d.keyFile(), err)
	}
	if err := fsx.WriteOwnerOnly(d.varFile(), []byte(token)); err != nil {
		return nil, fmt.Errorf("writing %s: %w", d.varFile(), err)
	}
	// Again, since preflight checked before the exchange and the fetches.
	if err := d.checkRepoFileIsOurs(); err != nil {
		return nil, err
	}
	if err := fsx.WriteWorldReadable(d.repoFile(), d.render()); err != nil {
		return nil, fmt.Errorf("writing %s: %w", d.repoFile(), err)
	}
	return keys, nil
}

func (o *options) runDNF(ctx context.Context, hostname string) error {
	if o.durationChanged {
		o.io.LogErrorf("%s --duration is ignored for --dnf logins: they always request a %s token.\n", o.io.Color().WarnIcon(), artifactregistry.MaxDuration)
	}

	// The registry requests reuse the GitLab host's HTTP client, and the
	// fingerprints and the key come over the same connection. Without TLS
	// verification, a man-in-the-middle could install its own key as trusted
	// and receive the token.
	if api.SkipsTLSVerify(o.cfg, hostname) {
		return fmt.Errorf("--dnf does not run with skip_tls_verify set for %s: it would trust a signing key read over an unverified connection. Set ca_cert for the host instead", hostname)
	}

	apiClient, err := o.credHelperApiClient(hostname)
	if err != nil {
		return err
	}
	result, err := artifactregistry.NewClient(apiClient.Lab()).ExchangeToken(ctx, artifactregistry.MaxDuration)
	if err != nil {
		return o.exchangeError(hostname, dnfExchange, err)
	}

	keys, err := o.dnfTarget.login(ctx, apiClient.HTTPClient(), result.Token)
	if err != nil {
		return err
	}
	o.io.LogInfof("%s Configured dnf repository %s in %s, trusting keys %s. Token expires at %s, and nothing refreshes it: run this command again before then.\n",
		o.io.Color().GreenCheck(), o.dnfTarget.repo.Name(), o.dnfTarget.repoFile(), strings.Join(keys.Fingerprints, ", "), result.ExpiresAt.Format(time.RFC3339))
	return nil
}
