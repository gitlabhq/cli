package login

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
)

// aptPathSegmentRe restricts each --registry path segment for --apt. auth.conf
// separates its fields with whitespace and has no quoting, and the repository
// name becomes a file name that apt only reads when it holds these characters.
var aptPathSegmentRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// aptRepository is a hosted Debian repository's client URL, split into the
// parts the --apt files are named and keyed by. S36 serves every client route
// under /{slug}/debian/{name}/.
type aptRepository struct {
	url *url.URL
	// baseURL is the registry the repository lives on: the scheme, the host,
	// and any path in front of the slug.
	baseURL *url.URL
	slug    string
	name    string
	// machine is the auth.conf machine value: the host, any port, and the
	// path, with no scheme. apt matches it as a raw string prefix of each
	// request URL, so it ends in "/": without it, the entry for .../foo also
	// matches .../foobar.
	machine string
}

func parseAptRepository(u *url.URL) (*aptRepository, error) {
	// apt also sends a schemeless entry to tor+https, but glab cannot
	// download key.asc over tor+https.
	if u.Scheme != "https" {
		return nil, fmt.Errorf("must use https, because glab writes the auth.conf entry without a scheme, and apt sends such an entry only to an https repository")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("must not have a query or a fragment")
	}

	segments := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(segments) < 3 || segments[len(segments)-2] != "debian" {
		return nil, fmt.Errorf("must be a Debian repository URL that ends in /{namespace}/debian/{repository}")
	}
	for _, segment := range segments {
		if !aptPathSegmentRe.MatchString(segment) {
			return nil, fmt.Errorf("path segment %q must start with a letter or digit and contain only letters, digits, '.', '_' and '-'", segment)
		}
	}

	path := strings.Join(segments, "/")
	base := &url.URL{Scheme: u.Scheme, Host: u.Host}
	return &aptRepository{
		url:     &url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/" + path},
		baseURL: base.JoinPath(segments[:len(segments)-3]...),
		slug:    segments[len(segments)-3],
		name:    segments[len(segments)-1],
		machine: u.Host + "/" + path + "/",
	}, nil
}

func (r *aptRepository) authConfPath(root string) string {
	return filepath.Join(root, "etc", "apt", "auth.conf.d", r.name+".conf")
}

func (r *aptRepository) keyringPath(root string) string {
	return filepath.Join(root, "etc", "apt", "keyrings", r.name+".asc")
}

// validateApt checks the flags first, then the platform, then the host, so a
// user hears about what they typed before what they run on. None of the checks
// needs a token, so all run before the exchange: a login that cannot write
// would otherwise mint a live token and then fail.
func (o *options) validateApt() error {
	repo, err := parseAptRepository(o.registryURL)
	if err != nil {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: %w (got %q)", err, o.registry)}
	}

	normalized := make([]string, 0, len(o.keyFingerprints))
	for _, fingerprint := range o.keyFingerprints {
		n, err := normalizeFingerprint(fingerprint)
		if err != nil {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --key-fingerprint: %w", err)}
		}
		if !slices.Contains(normalized, n) {
			normalized = append(normalized, n)
		}
	}
	o.keyFingerprints = normalized

	if o.goos != "linux" {
		return fmt.Errorf("--apt is supported on Linux only, because apt is the Debian and Ubuntu package manager. To publish from %s, upload with `curl --upload-file` and a token from `glab artifact-central get-token`", o.goos)
	}

	etcApt := filepath.Join(o.aptRoot, "etc", "apt")
	if info, err := os.Stat(etcApt); err != nil || !info.IsDir() {
		return fmt.Errorf("--apt needs apt, and this host has no %s directory. apt is the Debian and Ubuntu package manager", etcApt)
	}
	// writeCredentialFile creates auth.conf.d when it is missing, so the
	// directory that must be writable is then /etc/apt.
	dir := filepath.Dir(repo.authConfPath(o.aptRoot))
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		dir = etcApt
	}
	if err := o.aptWritable(dir); err != nil {
		return aptWriteError(fmt.Errorf("cannot write to %s: %w", dir, err))
	}

	o.apt = repo
	return nil
}

// loginApt writes the credential before it installs the keys. A timer run
// whose key check fails then still refreshes the credential, and apt keeps
// trusting the keyring it already has. With a keyring in place, a failed key
// check is a warning, not an error.
func (o *options) loginApt(ctx context.Context, result *artifactcentral.ExchangeResult) error {
	path := o.apt.authConfPath(o.aptRoot)
	content := fmt.Sprintf("machine %s\nlogin token\npassword %s\n", o.apt.machine, result.Token)
	if err := writeCredentialFile(path, []byte(content)); err != nil {
		return aptWriteError(err)
	}

	o.io.LogInfof("%s Wrote the apt credential for %s to %s.%s\n",
		o.io.Color().GreenCheck(), o.apt.url, path, expiryNote(result))

	if err := o.installAptKeys(ctx, result.Token); err != nil {
		keyring := o.apt.keyringPath(o.aptRoot)
		// Some key failures repeat on every run, such as a missing
		// read_repository or a stale --key-fingerprint. Failing the timer's
		// service for them would restart it, and mint a token, every 30 seconds.
		if _, statErr := os.Stat(keyring); statErr != nil {
			return fmt.Errorf("glab wrote the apt credential but did not change %s: %w", keyring, err)
		}
		o.io.LogErrorf("%s glab wrote the apt credential but did not change %s, so apt keeps trusting the keys already in it: %v\n",
			o.io.Color().WarnIcon(), keyring, err)
	}

	if o.aptPrintsSetup() {
		o.printAptSources()
		if o.fromJob {
			o.io.LogInfof("\nNo refresh timer is suggested: the token came from %s.\n", jobCredentials)
		} else {
			o.printAptUnits()
		}
	}
	return nil
}

// aptPrintsSetup reports whether a person is likely reading this login. The
// printed timer re-runs this command, and systemd sets INVOCATION_ID for every
// service run, so without this check each refresh writes the setup text to the
// journal.
func (o *options) aptPrintsSetup() bool {
	return o.io.IsaTTY && os.Getenv("INVOCATION_ID") == ""
}

// aptWriteError names the usual cause of a failed write under /etc: apt's
// directories belong to root.
func aptWriteError(err error) error {
	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w. apt's configuration belongs to root, so run this command as root, for example with sudo", err)
	}
	return err
}

// printAptSources prints the step that glab leaves to the user. The suite and
// component are the user's choice, so glab does not write the .sources file.
func (o *options) printAptSources() {
	o.io.LogInfof(`
Add the repository to apt in /etc/apt/sources.list.d/%s.sources. Replace the suite and the component:

Types: deb
URIs: %s
Suites: <suite>
Components: <component>
Signed-By: %s
`, o.apt.name, o.apt.url, o.apt.keyringPath("/"))
}
