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
	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/fsx"
)

// jobCredentials ends the sentence that says why --dnf and --apt set up no
// refresh for a token from the job.
const jobCredentials = "this CI/CD job's credentials, which a timer running outside the job does not have"

// dnfManagedMarker opens every .repo file this command writes. A file without
// it was written by someone else, and is never replaced. It names no command,
// so renaming the command does not disown the files an earlier glab wrote.
const dnfManagedMarker = "# Managed by glab. It rewrites this file."

// dnfHost is where a dnf login writes, and the facts about the machine it
// checks first, so that tests can point it at a temporary directory and claim
// root.
type dnfHost struct {
	geteuid func() int
	// reposDir must exist already: its absence means dnf is not installed.
	reposDir string
	varsDir  string
	keysDir  string
	unitDir  string
	// systemdRuntimeDir exists only on a host booted with systemd, where
	// a timer can be installed.
	systemdRuntimeDir string
	// executable is os.Executable: the glab the timer runs.
	executable func() (string, error)
	// trustedUID is root's, 0: the one owner whose files a root timer may
	// run. Tests set their own.
	trustedUID int
	// trustedDir, when set, stops the walk up from a path the timer runs:
	// neither it nor the directories above it are checked. Tests set the
	// parent of their temporary directories, which may sit under /tmp.
	trustedDir string
}

func defaultDNFHost() dnfHost {
	return dnfHost{
		geteuid:  os.Geteuid,
		reposDir: "/etc/yum.repos.d",
		varsDir:  "/etc/dnf/vars",
		keysDir:  "/etc/pki/rpm-gpg",
		unitDir:  "/etc/systemd/system",

		systemdRuntimeDir: "/run/systemd/system",
		executable:        os.Executable,
	}
}

type dnfRepo struct {
	repo *artifactcentral.RPMRepository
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

// unitName names the refresh service and timer. The repository name is
// unique on the host, since its .repo file is named after it. Like
// dnfManagedMarker, it names no command, so a renamed command finds the
// units an earlier glab installed instead of adding a second timer.
func (d dnfRepo) unitName() string { return "glab-dnf-" + d.repo.Name() }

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
//
// A refresh checks only that the .repo file is there. It does not check who
// wrote it, because a refresh never writes it, and refusing one an
// administrator edited would let the token run out.
func (d dnfRepo) preflight(goos string, refresh bool) error {
	if goos != "linux" {
		return fmt.Errorf("--dnf configures dnf on Linux only (this is %s)", goos)
	}
	if d.host.geteuid() != 0 {
		return errors.New("--dnf writes under /etc, so it must run as root: run it with sudo")
	}
	if info, err := os.Stat(d.host.reposDir); err != nil || !info.IsDir() {
		return fmt.Errorf("%s is not a directory; is dnf installed?", d.host.reposDir)
	}
	if !refresh {
		return d.checkRepoFileIsOurs()
	}
	if _, err := os.Stat(d.repoFile()); err != nil {
		return fmt.Errorf("%w; run `glab artifact-central login --dnf` to configure the repository first, or stop this refresh with `systemctl disable --now %s.timer`", err, d.unitName())
	}
	return nil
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
func (d dnfRepo) login(ctx context.Context, httpClient *http.Client, token string) (*artifactcentral.PublicKeys, error) {
	keys, err := artifactcentral.FetchRPMKeys(ctx, httpClient, d.repo, token)
	if err != nil {
		return nil, err
	}
	if err := d.makeDirs(); err != nil {
		return nil, err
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

// refresh writes a new token, then the repository's keys if they changed, and
// reports whether they did.
// The token comes first and does not wait on the keys: refusing a key the API
// does not vouch for leaves the keys dnf already trusts in place, and those
// still verify the repository until a rotation switches its signature.
func (d dnfRepo) refresh(ctx context.Context, httpClient *http.Client, token string) (bool, error) {
	if err := d.makeDirs(); err != nil {
		return false, err
	}
	if err := fsx.WriteOwnerOnly(d.varFile(), []byte(token)); err != nil {
		return false, fmt.Errorf("writing %s: %w", d.varFile(), err)
	}
	keys, err := artifactcentral.FetchRPMKeys(ctx, httpClient, d.repo, token)
	if err != nil {
		return false, fmt.Errorf("refreshed the token, but kept the keys in %s: %w", d.keyFile(), err)
	}
	if existing, err := os.ReadFile(d.keyFile()); err == nil && bytes.Equal(existing, keys.Armored) {
		return false, nil
	}
	if err := fsx.WriteWorldReadable(d.keyFile(), keys.Armored); err != nil {
		return false, fmt.Errorf("writing %s: %w", d.keyFile(), err)
	}
	return true, nil
}

func (d dnfRepo) makeDirs() error {
	for _, dir := range []string{d.host.keysDir, d.host.varsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

func (o *options) runDNF(ctx context.Context, hostname string) error {
	if o.durationChanged {
		o.io.LogErrorf("%s --duration is ignored for --dnf logins: a token exchanged for the stored credential lasts %[2]s, and one exchanged in a CI/CD job lasts until the job's timeout, at most %[2]s.\n", o.io.Color().WarnIcon(), artifactcentral.MaxDuration)
	}

	// The registry requests take the GitLab host's TLS settings, and the
	// fingerprints and the key come over the same connection. Without TLS
	// verification, a man-in-the-middle could install its own key as trusted
	// and receive the token.
	if api.SkipsTLSVerify(o.cfg, hostname) {
		return fmt.Errorf("--dnf does not run with skip_tls_verify set for %s: it would trust a signing key read over an unverified connection. Set ca_cert for the host instead", hostname)
	}

	if o.refresh {
		apiClient, err := o.credHelperApiClient(hostname)
		if err != nil {
			return err
		}
		return o.refreshDNF(ctx, hostname, apiClient)
	}
	return o.loginDNF(ctx, hostname)
}

// refreshDNF exchanges the stored credential and never goes through Obtain:
// it is what the timer runs, and a token from a job that happens to run it
// by hand would stop working when the job ends, with no timer to notice.
func (o *options) refreshDNF(ctx context.Context, hostname string, apiClient *api.Client) error {
	result, err := artifactcentral.NewClient(apiClient.Lab()).ExchangeToken(ctx, artifactcentral.MaxDuration)
	if err != nil {
		return o.exchangeError(hostname, dnfRefreshExchange, err)
	}
	keysChanged, err := o.dnfTarget.refresh(ctx, apiClient.HTTPClient(), result.Token)
	if err != nil {
		return err
	}
	keysNote := ""
	if keysChanged {
		keysNote = fmt.Sprintf(" Updated the keys in %s.", o.dnfTarget.keyFile())
	}
	o.io.LogInfof("%s Refreshed the token for dnf repository %s. It expires at %s.%s\n", o.io.Color().GreenCheck(), o.dnfTarget.repo.Name(), result.ExpiresAt.Format(time.RFC3339), keysNote)
	return nil
}

func (o *options) loginDNF(ctx context.Context, hostname string) error {
	// The stored credential's client is built only when Obtain falls back to
	// it: a job's own credentials must work whatever root's config holds for
	// the host.
	opts := o.obtainOptions(hostname, artifactcentral.MaxDuration, func() (*api.Client, error) {
		return o.credHelperApiClient(hostname)
	})
	// So that a token from the job lasts as long as the job, whatever
	// --duration says.
	opts.DurationSet = false
	out, err := artifactcentral.Obtain(ctx, opts)
	if err != nil {
		return o.obtainError(hostname, dnfLoginExchange, err)
	}
	if err := o.checkTimerPaths(out.FromJob); err != nil {
		return err
	}

	registryClient, err := o.registryAPIClient(hostname)
	if err != nil {
		return err
	}
	if o.noRefreshTimer {
		removed, err := o.removeRefreshTimer(ctx)
		if err != nil {
			return fmt.Errorf("could not remove the refresh timer of dnf repository %s: %w", o.dnfTarget.repo.Name(), err)
		}
		if removed {
			o.io.LogInfof("%s Removed %s.timer.\n", o.io.Color().GreenCheck(), o.dnfTarget.unitName())
		}
	}
	keys, err := o.dnfTarget.login(ctx, registryClient.HTTPClient(), out.Result.Token)
	if err != nil {
		return err
	}
	o.io.LogInfof("%s Configured dnf repository %s in %s, trusting keys %s.%s\n",
		o.io.Color().GreenCheck(), o.dnfTarget.repo.Name(), o.dnfTarget.repoFile(), strings.Join(keys.Fingerprints, ", "), expiryNote(out.Result))

	switch {
	case o.noRefreshTimer:
		o.io.LogInfof("Nothing refreshes the token: run this command again before it expires.\n")
	case out.FromJob:
		o.io.LogInfof("Nothing refreshes the token: it came from %s.\n", jobCredentials)
		if o.dnfTarget.timerInstalled() {
			o.io.LogErrorf("%s %s.timer stays, and its next run replaces this token with one that has no build attribution. Pass --no-refresh-timer to remove it.\n", o.io.Color().WarnIcon(), o.dnfTarget.unitName())
		}
	case !o.dnfTarget.host.systemdBooted():
		o.io.LogErrorf("%s This host is not running systemd, so no timer refreshes the token: run this command again before it expires, or pass --no-refresh-timer to silence this warning.\n", o.io.Color().WarnIcon())
	default:
		timer, err := o.installRefreshTimer(ctx, hostname)
		if err != nil {
			return fmt.Errorf("configured the repository, but no timer refreshes its token: %w", err)
		}
		o.io.LogInfof("%s Installed %s, which refreshes the token every %s.\n", o.io.Color().GreenCheck(), timer, dnfRefreshInterval)
	}
	return nil
}

// checkDNFAttribution refuses, when build attribution is required, the runs
// that cannot keep it: a refresh, which has only the stored credential, and a
// login whose token an installed timer would replace.
func (o *options) checkDNFAttribution(strict bool) error {
	switch {
	case !strict:
		return nil
	case o.refresh:
		return fmt.Errorf("the --dnf refresh cannot give the token build attribution: it exchanges the stored credential, not a CI/CD job's ID token. To refresh, drop --require-build-attribution and unset %s", artifactcentral.RequireBuildAttributionEnv)
	case !o.noRefreshTimer && o.dnfTarget.timerInstalled():
		return fmt.Errorf("build attribution is required, but %s.timer would replace this token with one that has none. Pass --no-refresh-timer to remove it", o.dnfTarget.unitName())
	}
	return nil
}
