// Package login implements `glab artifact-central login`, which
// authenticates a package manager against GitLab Artifact Central.
package login

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dockercredhelper"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

// aliasInvalidCharsRe matches runs of characters that cannot appear in a
// registry alias, so they can be collapsed into a single "-".
var aliasInvalidCharsRe = regexp.MustCompile(`[^a-z0-9]+`)

// registryAliasRe restricts an explicit --registry-alias to characters that
// are always safe as Maven <id> XML text content and as a Gradle property
// key prefix. Unlike defaultRegistryAlias's derived value, a user-supplied
// alias is never sanitized before being written, so it must be validated
// instead.
var registryAliasRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// registryHostRe restricts a --registry host to what a host name can hold.
// url.Parse is far looser: it accepts '"', '(' and ')' there, and every writer
// interpolates the host into a file its tool parses. credentials.sbt is the
// sharpest case, since sbt compiles it as Scala: one '"' closes the string
// literal and the rest of the host lands in the file as code, so a registry
// like `https://x")+sys.error("boom")+Credentials("z/` becomes something sbt
// runs. The others fail more quietly, on a key their tool never looks up.
//
// An internationalized host has to be given in punycode. That is what the
// tools look for anyway: npm builds its .npmrc key with the WHATWG URL parser,
// which converts the host to punycode, so a UTF-8 host here would write a key
// npm never reads.
var registryHostRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

type writer struct {
	flag       string
	usage      string
	needsAlias bool
	needsURL   bool
	// acceptsConfigFile is set for writers whose target file --config-file
	// can replace.
	acceptsConfigFile bool
	// validate, when set, runs the writer's own checks after the shared ones.
	validate func(o *options) error
	login    func(ctx context.Context, o *options, alias string, result *artifactcentral.ExchangeResult) error
}

var writers = []writer{
	{
		flag:              "maven",
		usage:             "Configure Maven to authenticate against the registry. Writes to ~/.m2/settings.xml.",
		needsAlias:        true,
		needsURL:          false,
		acceptsConfigFile: true,
		login: func(_ context.Context, o *options, alias string, result *artifactcentral.ExchangeResult) error {
			if err := loginMaven(o.configFile, alias, result.Token); err != nil {
				return err
			}
			o.io.LogInfof("%s Configured Maven server %q for %s%s.%s\n", o.io.Color().GreenCheck(), alias, o.registry, o.configFileSuffix(), expiryNote(result))
			return nil
		},
	},
	{
		flag:       "gradle",
		usage:      "Configure Gradle to authenticate against the registry. Writes to ~/.gradle/gradle.properties.",
		needsAlias: true,
		needsURL:   true,
		login: func(_ context.Context, o *options, alias string, result *artifactcentral.ExchangeResult) error {
			if err := loginGradle(o.registry, alias, result.Token); err != nil {
				return err
			}
			// Names the three property keys, not just the file: the alias is what the
			// user has to type into build.gradle, and it is the one writer whose
			// output is unusable without knowing it.
			o.io.LogInfof("%s Configured Gradle properties %sUrl, %sUsername and %sPassword for %s.%s\n",
				o.io.Color().GreenCheck(), alias, alias, alias, o.registry, expiryNote(result))
			return nil
		},
	},
	{
		flag:       "npm",
		usage:      "Configure npm to authenticate against the registry. Writes to ~/.npmrc.",
		needsAlias: false,
		needsURL:   true,
		login: func(_ context.Context, o *options, alias string, result *artifactcentral.ExchangeResult) error {
			if err := loginNpm(o.registryURL, result.Token); err != nil {
				return err
			}
			// Says "auth token", not "configured npm": all this writes is the
			// credential. npm still resolves packages from its default registry
			// until the user points it at this one, so a message claiming npm was
			// configured would be describing a step the user still has to take.
			o.io.LogInfof("%s Wrote an npm auth token for %s. Point npm at that registry with a `registry=` or `@scope:registry=` line if you have not already.%s\n",
				o.io.Color().GreenCheck(), o.registry, expiryNote(result))
			return nil
		},
	},
	{
		flag:              "sbt",
		usage:             "Configure sbt to authenticate against the registry. Writes credentials.sbt to the sbt 1.x and 2.x global bases.",
		needsAlias:        false,
		needsURL:          true,
		acceptsConfigFile: true,
		login: func(_ context.Context, o *options, alias string, result *artifactcentral.ExchangeResult) error {
			written, skipped, err := loginSbt(o.configFile, o.registryURL, result.Token)
			if err != nil {
				return err
			}
			// sbt compiles credentials.sbt once, when it loads the build, and does
			// not watch the global base, so a refreshed token never reaches an sbt
			// that is already running. sbt 2.x keeps a server running by default.
			o.io.LogInfof("%s Configured sbt for %s. Wrote %s.%s An sbt shell or sbt 2.x server that is already running keeps the credentials it loaded: run `reload` in it, or `sbt shutdown`.\n",
				o.io.Color().GreenCheck(), o.registry, describeSbtCredentialsFiles(written), expiryNote(result))
			if skipped != "" {
				o.io.LogErrorf("%s %s is blank or a relative path, so glab skipped it. sbt 2.x resolves it against the directory the build runs in, and does not read the sbt 2.x file above. Set it to an absolute path, or unset it.\n",
					o.io.Color().WarnIcon(), skipped)
			}
			return nil
		},
	},
	{
		flag:       "go",
		usage:      "Configure Go to authenticate against the registry. Writes to $NETRC, or ~/.netrc when it is unset (an existing ~/_netrc on Windows).",
		needsAlias: false,
		needsURL:   true,
		login: func(_ context.Context, o *options, alias string, result *artifactcentral.ExchangeResult) error {
			path, err := loginGo(o.registryURL, result.Token, o.goos)
			if err != nil {
				return err
			}
			o.io.LogInfof("%s Wrote a Go credential for %s to %s.%s Set GOPROXY=%s,direct and GONOPROXY=none, and list your private module path prefixes in GONOSUMDB.\n",
				o.io.Color().GreenCheck(), o.registryURL.Host, path, expiryNote(result), strings.TrimSuffix(o.registry, "/"))
			return nil
		},
	},
	{
		flag:       "yarn",
		usage:      "Configure Yarn 2 or later to authenticate against the registry. Writes to ~/.yarnrc.yml. For Yarn 1, use --npm.",
		needsAlias: false,
		needsURL:   true,
		login: func(_ context.Context, o *options, alias string, result *artifactcentral.ExchangeResult) error {
			shadowed, err := loginYarn(o.registryURL, result.Token)
			if err != nil {
				return err
			}
			// Like --npm, says only what was written: Yarn keeps fetching from its
			// default registry until npmRegistryServer names this one.
			o.io.LogInfof("%s Wrote a Yarn auth token for %s. Point Yarn at that registry with `npmRegistryServer`, at the top level or under `npmScopes`, if you have not already.%s\n",
				o.io.Color().GreenCheck(), o.registry, expiryNote(result))
			for _, scope := range shadowed {
				o.io.LogErrorf("%s The npmScopes entry %q in ~/.yarnrc.yml has its own npmAuthToken or npmAuthIdent, and Yarn sends that for @%s packages instead of this token. Remove it from the scope to use this login.\n",
					o.io.Color().WarnIcon(), scope, scope)
			}
			return nil
		},
	},
	{
		flag:       "apt",
		usage:      "Configure apt to authenticate against a Debian repository. Linux only. Writes /etc/apt/auth.conf.d/{repository}.conf and /etc/apt/keyrings/{repository}.asc, so run it as root.",
		needsAlias: false,
		needsURL:   true,
		validate:   (*options).validateApt,
		login: func(ctx context.Context, o *options, alias string, result *artifactcentral.ExchangeResult) error {
			return o.loginApt(ctx, result)
		},
	},
}

func writerForFlag(flag string) *writer {
	for i := range writers {
		if writers[i].flag == flag {
			return &writers[i]
		}
	}
	return nil
}

type options struct {
	io *iostreams.IOStreams
	// apiClient builds the client for an exchange whose token this command
	// writes into a package manager's own configuration, so far only --maven.
	// f.ApiClient, unlike credHelperApiClient: nothing re-resolves the
	// credential afterwards, so every credential glab accepts, GITLAB_TOKEN
	// included, works here.
	apiClient func(repoHost string) (*api.Client, error)
	// credHelperApiClient builds the client for the --docker verification
	// exchange and the --dnf exchange, resolving the identity the Docker
	// credential helper and a dnf refresh timer will. Deliberately not
	// f.ApiClient: see its wiring in newCmd. A field rather
	// than an inline call so a test can assert which host it is built for.
	credHelperApiClient func(repoHost string) (*api.Client, error)
	registryAPIClient   func(repoHost string) (*api.Client, error)
	// bareClient builds the client that presents the CI/CD ID token, which
	// carries no credential of its own.
	bareClient      func(repoHost string) (*api.Client, error)
	cfg             config.Config
	defaultHostname string
	// resolvedHostname is the host run exchanged the token with: --hostname,
	// or defaultHostname when it is unset.
	resolvedHostname string
	// supportedOS reports whether this platform can run the Docker credential
	// helper shim. A field rather than a direct call so a test can exercise the
	// unsupported path on a supported platform.
	supportedOS func() error

	hostname string
	duration time.Duration
	// durationChanged is set from cmd.Flags().Changed("duration") before
	// validate/run are called, since a duration flag's zero value can't
	// distinguish "not passed" from "passed as 0s".
	durationChanged    bool
	requireAttribution bool

	registry string
	// registryURL is registry parsed, set by validate on the --gradle/--npm/
	// --sbt/--go/--yarn/--apt paths and nil elsewhere. It travels from the check that
	// rejects a bad URL to the writers that key their entries on one, so no
	// writer has to parse the same string again and handle a failure that
	// cannot happen.
	registryURL   *url.URL
	registryAlias string
	configFile    string

	docker bool
	dnf    bool
	writer *writer

	// dnfTarget holds where --dnf writes from the start, and the repository
	// once validate has parsed --registry.
	dnfTarget dnfRepo

	// goos is runtime.GOOS outside tests. --apt, --dnf and --go share it, so
	// a test that moves one to another platform moves the others too.
	goos string

	aptHost
	// aptWritable is dirWritable outside tests, so a test running as root can
	// still reach the --apt permission check.
	aptWritable func(dir string) error
	// apt is the parsed --registry, set by validate on the --apt path.
	apt *aptRepository
	// keyFingerprints is --key-fingerprint, normalized by validate.
	keyFingerprints []string
	// fromJob is Obtain's Outcome.FromJob, set by run for the writers. Only
	// --apt reads it, so writer.login does not take it.
	fromJob bool

	// refresh is the mode the --dnf refresh timer runs in.
	refresh        bool
	noRefreshTimer bool
	executor       cmdutils.Executor
	// timerGlab and timerConfigDir are what the timer runs, checked by
	// validate, or by loginDNF when the job's credentials might have produced
	// the token.
	timerGlab      string
	timerConfigDir string
}

// aptHost is what --apt reads from the machine it runs on, so a test can
// reach the Linux-only path on any platform without writing to /etc or
// calling a real registry.
type aptHost struct {
	// aptRoot is the directory --apt writes etc/apt under.
	aptRoot          string
	executable       func() (string, error)
	rootOnlyWritable func(path string, parent bool) (string, error)
	// registryHTTPClient sends --apt's requests to Artifact Central.
	// When it is nil, run builds it with newRegistryAPIClient.
	registryHTTPClient *http.Client
}

// newRegistryAPIClient builds the client for --apt's Artifact Central
// requests from the GitLab host's settings: its proxy, CA and client
// certificate, but never its skip_tls_verify. The registry is another host,
// and these requests decide which keys apt trusts as root, so an unverified
// connection would let anyone on the path pick them.
func newRegistryAPIClient(cfg config.Config, userAgent string, debug io.Writer) func(repoHost string) (*api.Client, error) {
	return func(repoHost string) (*api.Client, error) {
		return api.NewClientFromConfig(repoHost, cfg, false, userAgent, api.WithoutAuthentication(), api.WithVerifiedTLS(), api.WithHTTPDebugWriter(debug))
	}
}

// NewCmd returns the `glab artifact-central login` command.
func NewCmd(f cmdutils.Factory) *cobra.Command {
	return newCmd(f, runtime.GOOS, defaultDNFHost(), defaultAptHost())
}

func defaultAptHost() aptHost {
	return aptHost{aptRoot: "/", executable: glabExecutable, rootOnlyWritable: rootOnlyWritable}
}

func newCmd(f cmdutils.Factory, goos string, dnf dnfHost, apt aptHost) *cobra.Command {
	opts := &options{
		goos:        goos,
		aptHost:     apt,
		aptWritable: dirWritable,
		io:          f.IO(),
		apiClient:   f.ApiClient,
		// WithoutTokenFromEnvironment, so this client resolves the same identity
		// the Docker credential helper, and a dnf refresh timer, will
		// (internal/commands/auth/docker.Helper.getArtifactRegistryToken builds
		// its client the same way). f.ApiClient reads GITLAB_TOKEN, which the
		// helper ignores, so verifying with it would check an identity Docker
		// never uses: a valid GITLAB_TOKEN over a dead stored token reports
		// success and then 401s on every pull, and the reverse fails a login
		// that would have worked.
		credHelperApiClient: func(repoHost string) (*api.Client, error) {
			return api.NewClientFromConfig(repoHost, f.Config(), false, f.BuildInfo().UserAgent(), api.WithoutTokenFromEnvironment(), api.WithHTTPDebugWriter(f.HTTPDebugWriter()))
		},
		registryAPIClient: newRegistryAPIClient(f.Config(), f.BuildInfo().UserAgent(), f.HTTPDebugWriter()),
		bareClient: func(repoHost string) (*api.Client, error) {
			return artifactcentral.NewBareClient(repoHost, f.Config(), f.BuildInfo().UserAgent(), api.WithHTTPDebugWriter(f.HTTPDebugWriter()))
		},
		cfg:             f.Config(),
		defaultHostname: f.DefaultHostname(),
		supportedOS:     dockercredhelper.Supported,
		dnfTarget:       dnfRepo{host: dnf},
		executor:        f.Executor(),
	}

	toolFlags := make([]bool, len(writers))
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Authenticate a package manager against GitLab Artifact Central. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			Configure a package manager to authenticate against GitLab Artifact Central, using a short-lived access token exchanged from your GitLab session.

			Use the flag for your package manager:

			- %[1]s--docker%[1]s: registers %[1]sglab%[1]s as a Docker credential
			  helper for the registry.
			- %[1]s--dnf%[1]s: configures dnf for an RPM repository. Pass the
			  repository URL, %[1]shttps://{host}/{handle}/rpm/{repository}%[1]s, as
			  %[1]s--registry%[1]s. It writes %[1]s/etc/yum.repos.d/{repository}.repo%[1]s,
			  the token in %[1]s/etc/dnf/vars/artoken_{host}_{handle}%[1]s, readable by
			  root only, and the repository's public keys in
			  %[1]s/etc/pki/rpm-gpg/RPM-GPG-KEY-glab-{repository}%[1]s, so it must run
			  as root. It trusts only keys whose fingerprints match the ones the
			  repository selects in the Artifact Central API, and writes nothing
			  if they differ. It refuses to replace a %[1]s.repo%[1]s file that it did
			  not write. A %[1]sdnf%[1]s run without root cannot read the token and
			  skips the repository. %[1]smicrodnf%[1]s on RHEL 8 does not read the
			  token file.
			- %[1]s--maven%[1]s: writes a %[1]s<server>%[1]s block in
			  %[1]s~/.m2/settings.xml%[1]s, or %[1]s--config-file%[1]s, keyed by
			  %[1]s--registry-alias%[1]s.
			  Reference it from a %[1]s<repository>%[1]s carrying the same
			  %[1]s<id>%[1]s. The token is written in plain text, so keep a
			  %[1]s--config-file%[1]s out of version control.
			- %[1]s--gradle%[1]s: writes %[1]s{alias}Url%[1]s,
			  %[1]s{alias}Username%[1]s, and %[1]s{alias}Password%[1]s in
			  %[1]s~/.gradle/gradle.properties%[1]s, where %[1]s{alias}%[1]s is
			  %[1]s--registry-alias%[1]s.
			- %[1]s--npm%[1]s: writes a %[1]s//{host}{path}/:_authToken%[1]s entry
			  in %[1]s~/.npmrc%[1]s. You still need to point npm at the registry, with a
			  %[1]sregistry=%[1]s or %[1]s@scope:registry=%[1]s line.
			- %[1]s--yarn%[1]s: writes an %[1]snpmRegistries%[1]s entry with %[1]snpmAuthToken%[1]s
			  and %[1]snpmAlwaysAuth%[1]s in %[1]s~/.yarnrc.yml%[1]s, for Yarn 2 and later. Set
			  an %[1]snpmRegistryServer%[1]s that matches %[1]s--registry%[1]s. Rewriting the
			  file can change its formatting, like indentation, blank lines, and line endings.
			- %[1]s--go%[1]s: writes a %[1]smachine%[1]s entry for the registry's host
			  and port in %[1]s~/.netrc%[1]s, or %[1]sNETRC%[1]s, replacing any earlier
			  entry for it. The registry must use %[1]shttps%[1]s, because the go
			  command sends credentials only over HTTPS. You still need to set
			  %[1]sGOPROXY%[1]s to the registry, %[1]sGONOPROXY=none%[1]s, and
			  %[1]sGONOSUMDB%[1]s to your private module path prefixes.
			- %[1]s--sbt%[1]s: writes a %[1]scredentials +=%[1]s line in
			  %[1]s~/.sbt/1.0/credentials.sbt%[1]s, which sbt 1.x reads, and the
			  same line in %[1]s2/credentials.sbt%[1]s in the sbt 2.x global base,
			  which sbt 2.x reads. That base is %[1]s~/.config/sbt%[1]s, or
			  %[1]s%%LOCALAPPDATA%%\sbt%[1]s on Windows, unless
			  %[1]sSBT_CONFIG_HOME%[1]s or %[1]sXDG_CONFIG_HOME%[1]s moves it.
			  On Windows it also writes
			  %[1]s%%LOCALAPPDATA%%\sbt\credentials.sbt%[1]s. The %[1]ssbt.bat%[1]s
			  of sbt 2.x points every build it starts, on either version, at
			  that file only, even when %[1]sSBT_CONFIG_HOME%[1]s is set.
			  The %[1]ssbt.version%[1]s in a project's
			  %[1]sproject/build.properties%[1]s decides which file its build
			  reads. An sbt started with any other %[1]s-Dsbt.global.base%[1]s
			  reads none of them. An sbt shell or sbt 2.x server that is
			  already running keeps the credentials it loaded, so run
			  %[1]sreload%[1]s in it, or %[1]ssbt shutdown%[1]s, after you log in.
			  To write a different file, pass it with %[1]s--config-file%[1]s. It
			  must be a %[1]s.sbt%[1]s file that sbt loads, not a properties file
			  such as %[1]s~/.sbt/.credentials%[1]s.
			- %[1]s--apt%[1]s: on Linux, writes
			  %[1]s/etc/apt/auth.conf.d/{repository}.conf%[1]s with mode %[1]s0600%[1]s,
			  so run it as root. Root needs its own GitLab credential, because
			  %[1]ssudo%[1]s resets %[1]sHOME%[1]s and drops %[1]sGITLAB_TOKEN%[1]s. Run
			  %[1]ssudo glab auth login%[1]s first, or pass
			  %[1]ssudo --preserve-env=GITLAB_TOKEN,GITLAB_HOST%[1]s. %[1]sglab%[1]s
			  sends %[1]sGITLAB_TOKEN%[1]s only to the default host, so set
			  %[1]sGITLAB_HOST%[1]s to your GitLab host unless it is GitLab.com.
			  %[1]s--registry%[1]s is the
			  https URL of the Debian repository,
			  which ends in %[1]s/{namespace}/debian/{repository}%[1]s. The command
			  also downloads the repository's public keys from %[1]skey.asc%[1]s into
			  %[1]s/etc/apt/keyrings/{repository}.asc%[1]s. Before it writes them, it
			  checks every key against the fingerprints of the repository's
			  selected signing keys. It reads those fingerprints from the
			  Artifact Central API, which needs the %[1]sread_repository%[1]s permission. To
			  skip the read, pass each fingerprint the Artifact Central UI shows
			  with %[1]s--key-fingerprint%[1]s. Each run downloads the keys again.
			  With fingerprints from the API, a key rotation needs no extra step.
			  With %[1]s--key-fingerprint%[1]s, the flags must name exactly the keys
			  %[1]skey.asc%[1]s serves, so every run fails the key check during a
			  rotation until you change them: add the new key's fingerprint when
			  %[1]skey.asc%[1]s starts to serve it, and remove the old one when it
			  stops. The same goes for the flags in the timer or cron line. When
			  the keyring already exists, a failed key check is a warning: the
			  command keeps the old keyring and still succeeds. On a terminal, the
			  command prints the %[1]s.sources%[1]s entry to add. You choose its suite and
			  component. The files are named after the repository only, so one
			  machine can use one repository of each name: logging in to a second
			  repository with the same name, in another namespace or on another
			  host, replaces the first one's files. It also prints
			  a systemd service and timer that re-run the command every third of
			  %[1]s--duration%[1]s and after a resume from suspend, and retry a
			  failed run after 30 seconds, at most five starts in each interval.
			  The retry needs systemd 244 or later.
			  The timer cannot see
			  this login's %[1]sGITLAB_TOKEN%[1]s or a token in the keyring. It
			  reads a token from glab's configuration file, which
			  %[1]ssudo glab auth login --insecure-storage%[1]s writes, or from an
			  %[1]sEnvironmentFile=%[1]s. The printed text says which one this
			  login needs. The service sets
			  %[1]sGLAB_CONFIG_DIR%[1]s and %[1]sGITLAB_HOST%[1]s to what this login
			  used, because a system service starts from %[1]s/%[1]s with no
			  %[1]sHOME%[1]s and none of your environment.
			  %[1]sglab%[1]s does not install them. On a machine without
			  systemd, a cron line does the same, for example
			  %[1]s0 * * * * root /usr/bin/glab artifact-central login --apt --registry <url> --duration 2h%[1]s
			  in %[1]s/etc/cron.d/glab-apt%[1]s. A CI job that logs in once needs
			  neither, and when the token comes from the job's credentials, as
			  described below, the command prints no timer.

			Token lifetime:

			- %[1]s--docker%[1]s exchanges a fresh token on every pull or push,
			  so %[1]s--duration%[1]s does not apply. In a CI/CD job with an ID
			  token, the command exchanges one token for the whole job instead,
			  and %[1]s--duration%[1]s sets its lifetime. The default is the job's
			  timeout, and the maximum is 12 hours. In a CI/CD job, the
			  credential helper reuses a token the job already has for the
			  %[1]sCI_SERVER_URL%[1]s host and exchanges nothing:
			  %[1]sARTIFACT_CENTRAL_TOKEN%[1]s, or the token a login in the job
			  cached. When it has both, it uses the one with build attribution,
			  or %[1]sARTIFACT_CENTRAL_TOKEN%[1]s when both or neither carry it.
			  When build attribution is required, it never uses a token without
			  it. It reuses a token until 1 minute before it expires. Without
			  one to reuse, it exchanges a fresh token, or fails when build
			  attribution is required. A pull or push still
			  running when its token expires fails partway, so the login warns
			  when a %[1]s--duration%[1]s you set ends before the job's timeout.
			- %[1]s--dnf%[1]s requests a 12-hour token for the stored credential,
			  so %[1]s--duration%[1]s does not apply. In a CI/CD job whose token
			  comes from the job's credentials, as described below, a token it
			  exchanges lasts until the job's timeout, at most 12 hours, and
			  %[1]sARTIFACT_CENTRAL_TOKEN%[1]s keeps its own expiry. The command
			  then installs no timer, because a timer runs outside the job,
			  without those credentials. A timer an earlier login installed stays, with a
			  warning, or fails the login when build attribution is required,
			  unless you pass %[1]s--no-refresh-timer%[1]s to remove it.
			  Otherwise, on a host running systemd, it
			  installs %[1]sglab-dnf-{repository}.timer%[1]s, which
			  refreshes the token every 4 hours, and updates the key file when
			  the repository's keys change, as in a key rotation. The timer
			  runs this %[1]sglab%[1]s as root with the same configuration
			  directory, so keep both where they are. It refuses either one if a
			  user other than root could change it, because that user would get
			  root. It does not see proxy or CA variables, such as
			  %[1]sHTTPS_PROXY%[1]s, from the shell you log in from: set the
			  %[1]sproxy%[1]s and %[1]sca_cert%[1]s keys in glab's configuration
			  instead. Login runs the timer's service once and fails if that
			  refresh fails. Pass %[1]s--no-refresh-timer%[1]s to skip the timer,
			  for example in a container, or to remove one an earlier login
			  installed, and run the command again before the token expires.
			- Every other flag writes one token, and nothing refreshes it. Run
			  the command again before %[1]s--duration%[1]s elapses, or, for
			  %[1]s--apt%[1]s, install the systemd timer it prints. The default
			  is 15 minutes, or the job's timeout in a CI/CD job with an ID token,
			  and the maximum is 12 hours.

			In a CI/CD job, every login picks the first of these that applies:

			1. The token in %[1]sARTIFACT_CENTRAL_TOKEN%[1]s, which the GitLab Artifact Central CI/CD template exports. The command writes it as is and sends no request, so %[1]s--duration%[1]s has no effect. With %[1]s--docker%[1]s, the command exchanges nothing and installs the credential helper, which uses this token for the %[1]sCI_SERVER_URL%[1]s host as described under Token lifetime.
			2. A token exchanged for the job's CI/CD ID token in %[1]sARTIFACT_CENTRAL_ID_TOKEN%[1]s. The token is recorded as built by the job (build attribution). The ID token is a credential: treat it like %[1]sCI_JOB_TOKEN%[1]s and never print or log it. It is presented only to the instance in %[1]sCI_SERVER_URL%[1]s, which is also the default host. The exchange refuses an ID token older than 15 minutes, so run the command early in the job. With %[1]s--docker%[1]s, the command caches this token under %[1]sCI_JOB_ID%[1]s in %[1]s~/.cache/glab-cli/artifact-registry-tokens%[1]s, and the credential helper reuses it as described under Token lifetime, so every pull and push until then carries the attribution. If the command can't cache the token, it prints a warning on stderr, and the helper exchanges a token with no build attribution.
			3. A token exchanged for %[1]sCI_JOB_TOKEN%[1]s, when the ID token exchange fails. The command prints a warning on stderr, and the token has no build attribution. With %[1]s--docker%[1]s, the command caches it the same way.

			To fail instead of falling back or using a token without build attribution, pass %[1]s--require-build-attribution%[1]s or set %[1]sARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION%[1]s to %[1]strue%[1]s. The command then writes nothing and exits with an error, and with %[1]s--docker%[1]s it also fails when it can't cache the token. The variable accepts only %[1]strue%[1]s or %[1]sfalse%[1]s, and any other value is an error. With %[1]s--docker%[1]s, the flag applies to the login only. The credential helper is a separate process that reads only the variable, so to make it require build attribution for every pull and push, including after a token cached with a shorter %[1]s--duration%[1]s expires, set the variable for the whole job. The %[1]s--dnf%[1]s refresh timer has only the stored credential, so a refresh fails when build attribution is required.

			When build attribution is required, the command skips an %[1]sARTIFACT_CENTRAL_TOKEN%[1]s that carries none and exchanges the ID token instead. Without an ID token, it fails.

			If the job's user belongs to more than one Artifact Central organization, the exchange fails with a conflict. CI/CD jobs don't support that yet, and the command doesn't fall back.

			Tokens left on a shared runner:

			Every login except %[1]s--docker%[1]s writes the Artifact Central token to a file, whichever credential it started from, and never removes it. %[1]s--docker%[1]s writes one only when it presents the job's ID token, even if the exchange then falls back to %[1]sCI_JOB_TOKEN%[1]s, to the cache described above. The token acts as the owner of the credential behind it: the user who ran the job for the job's ID token, %[1]sCI_JOB_TOKEN%[1]s, or %[1]sARTIFACT_CENTRAL_TOKEN%[1]s (which glab writes as is, normally exchanged for the job's user), and otherwise the owner of %[1]sGITLAB_TOKEN%[1]s or of the stored glab login, which can be another user or a service account. It stays valid after the job ends, until it expires, and it can't be revoked.

			In a job with an ID token, a token exchanged for the ID token, or for %[1]sCI_JOB_TOKEN%[1]s when that exchange fails, lasts until the job's timeout, at most 12 hours. %[1]s--duration%[1]s can only shorten it. Without an ID token, a token lasts for %[1]s--duration%[1]s, 15 minutes by default, and never past the job's timeout when it came from %[1]sCI_JOB_TOKEN%[1]s. %[1]sARTIFACT_CENTRAL_TOKEN%[1]s keeps its own expiry. %[1]s--dnf%[1]s ignores %[1]s--duration%[1]s: a token from the job's credentials lasts until the job's timeout, and one from root's stored glab login lasts 12 hours, which the refresh timer keeps renewing after the job ends.

			The token is at risk only when a job that is not yours can read the file:

			- The runner runs every job as the same operating system user and keeps that user's home directory between jobs, as the shell executor does. A later job, from any project the runner serves, can read the token and use it. Executors that start each job in a new container, such as Docker and Kubernetes, discard the home directory with the container, unless a volume keeps it.
			- %[1]sHOME%[1]s, or a variable that moves one of the files, such as %[1]sGRADLE_USER_HOME%[1]s, %[1]snpm_config_userconfig%[1]s, %[1]sNETRC%[1]s, or %[1]sSBT_CONFIG_HOME%[1]s, points into the project directory, or %[1]s--config-file%[1]s with %[1]s--maven%[1]s or %[1]s--sbt%[1]s does. On any executor, the job's cache or artifacts can then upload the file. Pipelines often set %[1]sGRADLE_USER_HOME%[1]s there to cache dependencies.

			%[1]s--apt%[1]s and %[1]s--dnf%[1]s write files only root can read, so they are at risk only when jobs can run commands as root.

			On a shell executor, removing the files does not protect the token from a job that runs at the same time as yours. That job runs as the same user, so it can read the files and your job's environment while your job runs. To keep the token from outliving your job:

			- Give the job files of its own, outside the project directory, and delete them in %[1]safter_script%[1]s. In %[1]sscript%[1]s, before this command, export %[1]snpm_config_userconfig%[1]s, %[1]sNETRC%[1]s, or %[1]sGRADLE_USER_HOME%[1]s with a path in a directory named for the job, so this command and the tool both use it. For example, %[1]sexport NETRC="$HOME/.ac-$CI_JOB_ID/netrc"%[1]s, and in %[1]safter_script%[1]s, %[1]srm -rf "$HOME/.ac-$CI_JOB_ID"%[1]s. The command creates the directory. For %[1]s--maven%[1]s, pass %[1]s--config-file%[1]s and point the tool at the same file. npm reads the job's file instead of %[1]s~/.npmrc%[1]s and does not merge them, so put any %[1]sregistry=%[1]s or %[1]s@scope:registry=%[1]s line in the project's %[1]s.npmrc%[1]s. A job's own %[1]sGRADLE_USER_HOME%[1]s also starts with an empty Gradle cache. %[1]s--yarn%[1]s has no such option: it always writes %[1]s~/.yarnrc.yml%[1]s.
			- For %[1]s--sbt%[1]s, pass %[1]s--config-file%[1]s and start sbt with %[1]s-Dsbt.global.base=<directory of the file>%[1]s. The option takes the directory, not the file.
			- Each tool reads the job's file instead of the one in the home directory, so copy any mirror, proxy, or other credential the job needs.
			- If the job can't have files of its own, in %[1]safter_script%[1]s, remove only what the job wrote. These files can hold other credentials, so don't delete them. Remove the token's entry from each file: the %[1]s:_authToken%[1]s line for the registry in %[1]s.npmrc%[1]s, its %[1]snpmRegistries%[1]s entry in %[1]s.yarnrc.yml%[1]s, its %[1]s<server>%[1]s block in %[1]ssettings.xml%[1]s, the %[1]s{alias}Password%[1]s line in %[1]sgradle.properties%[1]s, its %[1]smachine%[1]s line in %[1]s.netrc%[1]s, and its %[1]scredentials +=%[1]s line in each %[1]scredentials.sbt%[1]s. Each entry belongs to a registry or host, not to a job: in a shared home directory, a concurrent job's login replaces yours, and removing the entry can sign out a job that still uses it. %[1]safter_script%[1]s runs when the job fails or is canceled, but not when the runner stops or its machine restarts during the job.
			- For %[1]s--sbt%[1]s, also delete %[1]starget/config-classes%[1]s beside each %[1]scredentials.sbt%[1]s, such as %[1]s~/.sbt/1.0/target/config-classes/%[1]s, or %[1]s~/.config/sbt/2/target/config-classes/%[1]s for sbt 2. sbt compiles the file there, and the token stays in the class as plain text.
			- For %[1]s--docker%[1]s, remove the cache files that name your job, and keep the others, which belong to other jobs: %[1]sgrep -ls "\"job_id\":\"$CI_JOB_ID\"" ~/.cache/glab-cli/artifact-registry-tokens/*.json | xargs rm -f || true%[1]s. The runner runs %[1]safter_script%[1]s with %[1]spipefail%[1]s, so without %[1]s|| true%[1]s, a job with no cache file stops its %[1]safter_script%[1]s there.
			- For %[1]s--apt%[1]s, remove %[1]s/etc/apt/auth.conf.d/<repository>.conf%[1]s as root. For %[1]s--dnf%[1]s, remove the %[1]sartoken_<host>_<handle>%[1]s file for the registry in %[1]s/etc/dnf/vars%[1]s as root. The name is in lowercase, and each dot, hyphen, and colon becomes an underscore. For example, host %[1]sar.example.com%[1]s and handle %[1]smy-org%[1]s give %[1]sartoken_ar_example_com_my_org%[1]s. Pass %[1]s--no-refresh-timer%[1]s at login, so no timer renews the token after the job ends. These files belong to the machine, not to the job. If anything else on the machine uses the repository, or another dnf repository with the same handle, don't remove them and don't pass %[1]s--no-refresh-timer%[1]s.
			- Prefer logins that write no token. In a job that extends %[1]s.artifact_central_login%[1]s from the GitLab Artifact Central CI/CD template, %[1]s--docker%[1]s writes nothing, because the credential helper reads %[1]sARTIFACT_CENTRAL_TOKEN%[1]s. For Go, set %[1]sGOAUTH%[1]s to %[1]sglab artifact-central go-auth --registry <url>%[1]s instead of passing %[1]s--go%[1]s. %[1]sgo-auth%[1]s does not read the template's variables, so it needs its own glab credential. For example, set %[1]sGLAB_ENABLE_CI_AUTOLOGIN: "true"%[1]s in the job.
			- In a job that extends %[1]s.artifact_central_login%[1]s, reference the variable instead of running this command for npm, Yarn, or Maven. Each one reads %[1]sARTIFACT_CENTRAL_TOKEN%[1]s from the environment when it runs: %[1]s//{host}{path}/:_authToken=${ARTIFACT_CENTRAL_TOKEN}%[1]s in %[1]s.npmrc%[1]s, %[1]snpmRegistries: {"//{host}{path}": {npmAlwaysAuth: true, npmAuthToken: "${ARTIFACT_CENTRAL_TOKEN}"}}%[1]s in %[1]s.yarnrc.yml%[1]s, or %[1]s<username>__token__</username>%[1]s and %[1]s<password>${env.ARTIFACT_CENTRAL_TOKEN}</password>%[1]s in the %[1]s<server>%[1]s block of %[1]ssettings.xml%[1]s.

			Credential resolution:

			- Docker runs the credential helper as its own subprocess, which
			  reads your credentials from the configuration file and ignores
			  %[1]sGITLAB_TOKEN%[1]s. This command verifies the login the same
			  way, so run %[1]sglab auth login%[1]s first if no token is stored
			  for the host.
			- %[1]s--dnf%[1]s also reads only the configuration file, and runs as
			  root, so it reads root's: run %[1]ssudo glab auth login%[1]s first,
			  unless the token comes from a CI/CD job's credentials.
			- Every other flag does read %[1]sGITLAB_TOKEN%[1]s. %[1]sglab%[1]s
			  writes the token into each file itself, so the tool can read it
			  without fetching credentials itself.

			Registry and alias selection:

			- Use %[1]s--registry%[1]s only for a registry that Artifact Central
			  actually backs. If you name a container registry here, it receives the
			  wrong token and the error only surfaces on the next pull.
			- %[1]s--registry-alias%[1]s applies to %[1]s--maven%[1]s and
			  %[1]s--gradle%[1]s only, because %[1]s--npm%[1]s, %[1]s--sbt%[1]s,
			  %[1]s--go%[1]s, and %[1]s--yarn%[1]s key their entries on %[1]s--registry%[1]s
			  itself.
			  For %[1]s--gradle%[1]s, use an alias that is a valid identifier
			  in your build script: the default is derived from the registry
			  host and contains hyphens, which Groovy cannot interpolate as
			  %[1]s${...}%[1]s.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Configure Docker to authenticate against a registry
			glab artifact-central login --docker --registry registry.example.com

			# Configure dnf for an RPM repository
			sudo glab artifact-central login --dnf --registry https://ar.example.com/my-handle/rpm/my-repository

			# Configure Maven to authenticate against a registry for two hours
			glab artifact-central login --maven --registry https://ar.example.com --duration 2h

			# Configure Gradle to authenticate against a registry for two hours
			glab artifact-central login --gradle --registry https://ar.example.com --duration 2h

			# Configure npm to authenticate against a registry for two hours
			glab artifact-central login --npm --registry https://ar.example.com --duration 2h

			# Configure Yarn 2 or later to authenticate against a registry for two hours
			glab artifact-central login --yarn --registry https://ar.example.com --duration 2h

			# Configure sbt to authenticate against a registry for two hours
			glab artifact-central login --sbt --registry https://ar.example.com --duration 2h

			# Configure Go to authenticate against a Go repository for two hours
			glab artifact-central login --go --registry https://ar.example.com/acme/go/modules --duration 2h

			# Configure apt to authenticate against a Debian repository for two hours
			sudo --preserve-env=GITLAB_TOKEN,GITLAB_HOST glab artifact-central login --apt --registry https://ar.example.com/acme/debian/apt-internal --duration 2h

			# Configure Maven through a settings.xml passed to mvn with -s
			glab artifact-central login --maven --registry https://ar.example.com --config-file ~/.m2/ci-settings.xml

			# Configure npm in a CI/CD job that declares an ID token, and fail if the token can't carry build attribution
			glab artifact-central login --npm --registry https://ar.example.com --require-build-attribution

			# Configure Docker in a CI/CD job that declares an ID token, and fail if the token can't carry build attribution
			glab artifact-central login --docker --registry registry.example.com --require-build-attribution

			# Declare the ID token in a job's .gitlab-ci.yml
			#   id_tokens:
			#     ARTIFACT_CENTRAL_ID_TOKEN:
			#       aud: $CI_SERVER_URL/api/v4/token_exchange
			#       target_audience: gitlab-artifact-registry
		`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Destructive: "true",
			"help:environment": heredoc.Doc(`
				DOCKER_CONFIG: the directory holding Docker's config.json, written by --docker. Defaults to ~/.docker.
				GRADLE_USER_HOME: the directory holding gradle.properties, written by --gradle. Defaults to ~/.gradle.
				npm_config_userconfig: the .npmrc written by --npm. Defaults to ~/.npmrc.
				SBT_CONFIG_HOME: the sbt 2.x global base; --sbt writes 2/credentials.sbt in it. Defaults to $XDG_CONFIG_HOME/sbt, else ~/.config/sbt. On Windows, the sbt.bat of sbt 2.x overrides it with %LOCALAPPDATA%\sbt. --sbt skips a blank or relative value of this variable and the next two.
				XDG_CONFIG_HOME: used by --sbt for the sbt 2.x base when SBT_CONFIG_HOME is unset. Not read on Windows.
				LOCALAPPDATA: on Windows, used by --sbt in place of XDG_CONFIG_HOME, and for the base the sbt.bat of sbt 2.x passes.
				NETRC: the file written by --go. Defaults to ~/.netrc, or on Windows an existing ~/_netrc.
				GLAB_CONFIG_DIR: the configuration directory the --dnf refresh timer reads. --dnf writes the one in effect at login into the timer's service.
				ARTIFACT_CENTRAL_TOKEN: the token the GitLab Artifact Central CI/CD template exports. When it is valid, every login writes it as is and sends no request.
				ARTIFACT_CENTRAL_ID_TOKEN: the job's CI/CD ID token, presented to the CI_SERVER_URL instance, by every login, to exchange for a token with build attribution.
				ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION: when set to "true", has the same effect as --require-build-attribution, and also makes the Docker credential helper require it. Any value other than "true" or "false" is an error.
				CI_SERVER_URL: the job's GitLab instance. The only instance that receives the ID token, and the default host when ARTIFACT_CENTRAL_ID_TOKEN or ARTIFACT_CENTRAL_TOKEN is set.
				CI_SERVER_TLS_CA_FILE: a CA bundle trusted for the ID token exchange, in addition to the system certificates, when the host has no ca_cert configured.
				CI_JOB_TOKEN: exchanged for a token, by every login, when the ID token exchange fails and build attribution isn't required.
				CI_JOB_TIMEOUT: the lifetime in seconds of a token exchanged for ARTIFACT_CENTRAL_ID_TOKEN, or for CI_JOB_TOKEN when that exchange fails, when --duration isn't set. At most 12 hours.
				CI_JOB_ID: with --docker and an ID token, the job the cached token belongs to. The token isn't cached when it is unset. The cache is ~/.cache/glab-cli/artifact-registry-tokens on every platform, whatever XDG_CACHE_HOME is.
			`),
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.complete(cmd, toolFlags)

			if err := opts.validate(); err != nil {
				return err
			}
			return opts.run(cmd.Context())
		},
	}

	fl := cmd.Flags()
	flagNames := make([]string, 0, len(writers)+2)
	flagNames = append(flagNames, "docker", "dnf")
	fl.BoolVar(&opts.docker, "docker", false, "Configure Docker to authenticate against the registry. Writes to $DOCKER_CONFIG, or ~/.docker when it is unset.")
	fl.BoolVar(&opts.dnf, "dnf", false, "Configure dnf for an RPM repository. Writes under /etc/yum.repos.d, /etc/dnf/vars, /etc/pki/rpm-gpg, and, for its refresh timer, /etc/systemd/system, so it needs root.")
	for i := range writers {
		flagNames = append(flagNames, writers[i].flag)
		fl.BoolVar(&toolFlags[i], writers[i].flag, false, writers[i].usage)
	}
	cmd.MarkFlagsMutuallyExclusive(flagNames...)
	cmd.MarkFlagsOneRequired(flagNames...)

	fl.BoolVar(&opts.noRefreshTimer, "no-refresh-timer", false, "With --dnf, do not install the systemd timer that refreshes the token, and remove one an earlier login installed.")
	fl.BoolVar(&opts.refresh, "refresh", false, "With --dnf, refresh the token and keys of a repository that is already configured.")
	cobra.CheckErr(fl.MarkHidden("refresh"))

	fl.StringVar(&opts.registry, "registry", "", "Registry to authenticate against. For --docker, a bare hostname; for --dnf, the repository URL; for others, typically a URL.")
	cobra.CheckErr(cmd.MarkFlagRequired("registry"))
	fl.StringVar(&opts.registryAlias, "registry-alias", "", "Alias/ID to register the registry under (Maven/Gradle only). Defaults to a name derived from --registry.")
	fl.StringVar(&opts.configFile, "config-file", "", "File to write (Maven/sbt only). Defaults to ~/.m2/settings.xml for --maven and the sbt 1.x and 2.x global bases for --sbt, where it replaces every file --sbt writes.")
	// --duration is accepted and ignored on the --docker path, deliberately:
	// that credential helper reuses ARTIFACT_CENTRAL_TOKEN or the token cached
	// for the job, and otherwise exchanges its own token for every request, with
	// its own lifetime (artifactcentral.DockerHelperDuration), so there is no
	// token there whose validity a user could choose. Rejecting the flag instead would
	// break the uniform flag set the other tools use, and silently accepting it
	// would let a user believe they had shortened a token's life. So it is
	// accepted, and run() says it did nothing. The exception is the job token
	// the ID token path caches for the helper, which has a lifetime to choose.
	fl.DurationVar(&opts.duration, "duration", artifactcentral.DefaultDuration, "How long the exchanged token should remain valid. Ignored for --dnf, and for --docker except in a CI/CD job with an ID token, where it sets the lifetime of the token cached for the job. In a CI/CD job with an ID token, defaults to the job's timeout, at most 12h. Has no effect on ARTIFACT_CENTRAL_TOKEN.")
	fl.BoolVar(&opts.requireAttribution, "require-build-attribution", false, "Fail instead of using a token without build attribution. Also enabled by ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION=true.")
	fl.StringVar(&opts.hostname, "hostname", "", "GitLab hostname to request the token from. Defaults to the configured GitLab instance, or to the host of CI_SERVER_URL in a CI/CD job with ARTIFACT_CENTRAL_ID_TOKEN or ARTIFACT_CENTRAL_TOKEN set.")
	fl.StringArrayVar(&opts.keyFingerprints, "key-fingerprint", nil, "Fingerprint of a repository signing key to trust (apt only). Repeat for each selected key. Skips reading the fingerprints from the Artifact Central API, which needs read_repository.")

	return cmd
}

// complete reads the state that lives on the parsed command rather than in a
// flag variable.
func (o *options) complete(cmd *cobra.Command, toolFlags []bool) {
	o.durationChanged = cmd.Flags().Changed("duration")
	for i := range writers {
		if i < len(toolFlags) && toolFlags[i] {
			o.writer = &writers[i]
			break
		}
	}
}

// validate rejects everything that makes the login impossible, before any
// network call or write. The --registry rules split by tool: --docker needs a
// bare hostname because that is what a credential helper is handed, --dnf a
// repository URL because dnf's baseurl is one, while --gradle, --npm, --sbt,
// --go, --yarn and --apt need a URL with a host because they write it, or a key
// derived from it, into their own files.
//
// Two kinds of error come out of it. A bad flag value is a
// *cmdutils.FlagError, naming the flag whose value the user has to change. The
// environment checks, --docker's (platform, glab on PATH) and --dnf's
// (platform, root, dnf installed, the .repo file), are deliberately not
// FlagErrors: no flag the user could retype fixes them, so pointing at a flag
// would misdirect.
//
// No FlagError starts with the flag name, also deliberately. fang's error
// handler title-cases the first word of whatever it renders, which turns a
// leading "--docker=false" into "--Docker=False": a flag spelling that does not
// exist. Leading with "invalid" keeps the flag as the user typed it.
func (o *options) validate() error {
	// MarkFlagsOneRequired only checks that one of the tool flags was passed, so
	// --docker=false alone (all others left at their false default) reaches here
	// with no tool actually selected.
	if !o.docker && !o.dnf && o.writer == nil {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --docker, --dnf, --maven, --gradle, --npm, --sbt, --go, --yarn, and --apt: all false leaves no tool selected; pass one of them as true")}
	}

	if o.refresh && !o.dnf {
		return &cmdutils.FlagError{Err: errors.New("invalid --refresh: it applies to --dnf only")}
	}

	if o.registryAlias != "" && o.writer != nil && o.writer.needsAlias && !registryAliasRe.MatchString(o.registryAlias) {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry-alias: must contain only letters, digits, '.', '_', and '-' (got %q)", o.registryAlias)}
	}

	if o.configFile != "" && o.writer != nil && o.writer.acceptsConfigFile {
		// A trailing separator names a directory even when it does not exist
		// yet; the writer would create it and then fail to rename onto it.
		info, err := os.Stat(o.configFile)
		if os.IsPathSeparator(o.configFile[len(o.configFile)-1]) || (err == nil && info.IsDir()) {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --config-file: %q is a directory; pass the path of the file to write", o.configFile)}
		}
		// sbt loads only .sbt files from its global base, and the Scala line
		// this writes would corrupt a properties file like ~/.sbt/.credentials.
		if o.writer.flag == "sbt" && !strings.HasSuffix(o.configFile, ".sbt") {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --config-file: %q is not a .sbt file; --sbt writes a Scala credentials line, which sbt loads only from a .sbt file", o.configFile)}
		}
	}

	if o.hostname != "" {
		// Checked before HostnameValidator, which only rejects "/" and ":": a
		// hostname with a space otherwise reaches glinstance.APIEndpoint and dies
		// with a net/url parse error rather than a FlagError naming the flag.
		if hasWhitespaceOrControl(o.hostname) {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --hostname: must not contain whitespace or control characters (got %q)", o.hostname)}
		}
		if err := glinstance.HostnameValidator(o.hostname); err != nil {
			return &cmdutils.FlagError{Err: fmt.Errorf("error parsing --hostname: %w", err)}
		}
	}

	if o.registry == "" {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must not be empty")}
	}
	// Rejected rather than trimmed: loginDocker writes the value verbatim into
	// artifact_central_domains but config.ParseDomains reads it back trimmed,
	// so " registry.example.com" would never match the credHelpers key Docker
	// looks up, and every login would append another entry to the domain list.
	if hasWhitespaceOrControl(o.registry) {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must not contain whitespace or control characters (got %q)", o.registry)}
	}

	if o.dnf {
		repo, err := artifactcentral.ParseRPMRepository(o.registry)
		if err != nil {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: %w; --dnf takes a repository URL, for example https://registry.example.com/my-handle/rpm/my-repository (got %q)", err, o.registry)}
		}
		o.dnfTarget.repo = repo
		strict, err := artifactcentral.RequireAttribution(o.requireAttribution)
		if err != nil {
			return fmt.Errorf("failed to get Artifact Central token: %w", err)
		}
		if err := o.checkDNFAttribution(strict); err != nil {
			return err
		}
		// After the flag rules and before any exchange, for the reason the
		// --docker checks below give.
		if err := o.dnfTarget.preflight(o.goos, o.refresh); err != nil {
			return err
		}
		// A strict login's token always comes from the job. Job credentials
		// may still fall back to the stored one, so loginDNF checks again once
		// Obtain has said which it used.
		return o.checkTimerPaths(strict || artifactcentral.HasJobCredentials())
	}

	if o.docker {
		if strings.Contains(o.registry, "://") {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must be a bare hostname when using --docker (got %q); Docker credential helpers receive bare hostnames, not URLs", o.registry)}
		}
		if strings.Contains(o.registry, "/") {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must not contain a path (got %q); Docker matches credHelpers entries on the host, optionally with a port, so a path would never match", o.registry)}
		}
		if strings.Contains(o.registry, ",") {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must not contain a comma (got %q); artifact_central_domains stores registries as a comma-separated list", o.registry)}
		}

		if err := o.validateDockerDuration(); err != nil {
			return err
		}

		// Last, after the flag rules: a user who typed a bad --registry should
		// hear about the flag they can fix, not about their platform.
		//
		// Both are checked here rather than left to dockercredhelper.Install,
		// because run exchanges a token before it writes anything: without them, a
		// login that can never work mints a live credential on the server and only
		// then reports that Docker can never use it.
		//
		// They are not everything Install can reject: it can still find no
		// writable directory for the shim. That is not preflighted here because
		// the only honest check is attempting the write, which would leave a shim
		// behind on a login whose token exchange then fails. Install tries every
		// directory on PATH and then ~/.local/bin, so reaching that failure takes
		// a filesystem where none of them will accept a file.
		if err := o.supportedOS(); err != nil {
			return err
		}
		// The shim shells out to glab, so a glab that PATH cannot resolve is as
		// fatal as an unsupported platform. Install repeats the lookup, which is
		// cheap and keeps it safe for callers that skip this check.
		if _, err := dockercredhelper.Locate(); err != nil {
			return err
		}
		return nil
	}

	// --gradle joins --npm, --sbt, --go, --yarn and --apt: all six put the registry URL, or
	// a key derived from it, into the file they write, so a value that is not a
	// URL only fails later at build time. --maven is the exception, and
	// deliberately so: its <server> block carries just the alias and the
	// credentials, and the URL itself lives in the caller's pom.xml keyed by
	// that alias.
	//
	// The scheme is required as well as the host, and not just because the
	// message says so: url.Parse gives "//ar.example.com" a host and no scheme,
	// and --gradle writes that value verbatim into {alias}Url, where Gradle
	// rejects it as a repository URL at build time.
	if o.writer != nil && o.writer.needsURL {
		u, err := url.Parse(o.registry)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must be a URL with a scheme and host, for example https://registry.example.com (got %q)", o.registry)}
		}
		if o.writer.flag == "go" && u.Scheme != "https" {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must be an https URL when using --go (got %q); the go command sends credentials only over HTTPS", o.registry)}
		}
		// Hostname(), so an IPv6 literal arrives without its brackets and the
		// port stays out of the check: url.Parse has already refused a port
		// that is not numeric.
		host := u.Hostname()
		if net.ParseIP(host) == nil && !registryHostRe.MatchString(host) {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: its host must be an IP address, or contain only letters, digits, '.', '_' and '-' (got %q); an internationalized host must be given in punycode", host)}
		}

		// Kept, not thrown away: loginNpm, loginSbt, loginGo, loginYarn and --apt
		// need the parsed URL, and parsing it a second time there would give them an
		// error branch that this check has already ruled out.
		o.registryURL = u
	}

	if err := artifactcentral.ValidateDuration(o.duration); err != nil {
		return err
	}
	if o.writer != nil && o.writer.validate != nil {
		return o.writer.validate(o)
	}
	return nil
}

// hasWhitespaceOrControl reports whether s holds whitespace or a control
// character. Neither belongs in a hostname, and both survive a write only to
// break the read that follows it.
func hasWhitespaceOrControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func (o *options) run(ctx context.Context) error {
	if o.registryAlias != "" && (o.writer == nil || !o.writer.needsAlias) {
		o.io.LogErrorf("%s --registry-alias is ignored outside --maven/--gradle logins.\n", o.io.Color().WarnIcon())
	}
	if o.configFile != "" && (o.writer == nil || !o.writer.acceptsConfigFile) {
		o.io.LogErrorf("%s --config-file is ignored outside --maven/--sbt logins.\n", o.io.Color().WarnIcon())
	}
	if len(o.keyFingerprints) > 0 && o.apt == nil {
		o.io.LogErrorf("%s --key-fingerprint is ignored outside --apt logins.\n", o.io.Color().WarnIcon())
	}
	if o.noRefreshTimer && !o.dnf {
		o.io.LogErrorf("%s --no-refresh-timer is ignored outside --dnf logins.\n", o.io.Color().WarnIcon())
	}

	// Resolved once, then used everywhere: the token exchange must run against
	// the same host the domain is recorded under. Load-bearing rather than
	// belt-and-braces on the --docker path, since credHelperApiClient comes
	// from api.NewClientFromConfig, which builds a client for whatever host it
	// is handed and does not substitute the default for an empty one the way
	// f.ApiClient does.
	hostname := o.hostname
	if hostname == "" {
		hostname = artifactcentral.DefaultHostname(o.defaultHostname)
	}
	o.resolvedHostname = hostname

	if o.docker {
		return o.runDocker(ctx, hostname)
	}

	if o.dnf {
		return o.runDNF(ctx, hostname)
	}

	alias := o.registryAlias
	if alias == "" {
		alias = defaultRegistryAlias(o.registry)
	}

	if o.apt != nil && o.registryHTTPClient == nil {
		registryClient, err := o.registryAPIClient(hostname)
		if err != nil {
			return err
		}
		o.registryHTTPClient = registryClient.HTTPClient()
	}

	out, err := artifactcentral.Obtain(ctx, o.obtainOptions(hostname, o.duration, func() (*api.Client, error) {
		return o.apiClient(hostname)
	}))
	if err != nil {
		return fmt.Errorf("failed to get Artifact Central token: %w", err)
	}

	o.fromJob = out.FromJob
	return o.writer.login(ctx, o, alias, out.Result)
}

func (o *options) obtainOptions(hostname string, legacyDuration time.Duration, legacy func() (*api.Client, error)) artifactcentral.Options {
	return artifactcentral.Options{
		BareClient:         func() (*api.Client, error) { return o.bareClient(hostname) },
		Legacy:             legacy,
		LegacyDuration:     legacyDuration,
		Duration:           o.duration,
		DurationSet:        o.durationChanged,
		RequireAttribution: o.requireAttribution,
		Warn: func(msg string) {
			o.io.LogErrorf("%s %s\n", o.io.Color().WarnIcon(), msg)
		},
	}
}

// expiryNote returns the sentence that says when result stops working, led by
// a space, and nothing when the token carries no expiry.
func expiryNote(result *artifactcentral.ExchangeResult) string {
	if result.ExpiresAt.IsZero() {
		return ""
	}
	return " Token expires at " + result.ExpiresAt.Format(time.RFC3339) + "."
}

// configFileSuffix names --config-file in a success message, so a mistyped
// path shows up at login rather than as a build with no credentials.
func (o *options) configFileSuffix() string {
	if o.configFile == "" {
		return ""
	}
	return fmt.Sprintf(" in %q", o.configFile)
}

// defaultRegistryAlias derives a default alias/ID from registry, which may
// be a bare hostname or a full URL. The result is always prefixed with
// "artifact-central-" and contains only lowercase alphanumerics and single
// hyphens between runs of other characters.
func defaultRegistryAlias(registry string) string {
	host := registry
	if u, err := url.Parse(registry); err == nil && u.Host != "" {
		host = u.Host
	}

	host = strings.ToLower(host)
	host = aliasInvalidCharsRe.ReplaceAllString(host, "-")
	host = strings.Trim(host, "-")

	return "artifact-central-" + host
}

// exchangeConsumer names, for exchangeError, what else fails the way the
// exchange did, and how to store the credential it needs.
type exchangeConsumer struct {
	// failure follows the hostname in the error, after a semicolon.
	failure string
	// readers is the subject of "... the environment" in the hint.
	readers string
	// loginCommand stores a token for %s, the hostname.
	loginCommand string
}

var (
	dockerExchange = exchangeConsumer{
		failure:      "docker pull would hit the same failure",
		readers:      "neither this command nor the Docker credential helper reads",
		loginCommand: "glab auth login --hostname %s",
	}
	// The --dnf consumers run as root, so the stored credential they read is
	// root's. A refresh never reads TokenEnv or the ID token, and a login
	// falls back to the stored credential inside a job as well as outside
	// one. Under CI auto-login the stored-credential client can also send
	// CI_JOB_TOKEN, which WithoutTokenFromEnvironment leaves alone, and such
	// a token does not count as the job's.
	dnfRefreshExchange = exchangeConsumer{
		failure:      "--dnf reads only the token stored in glab's configuration",
		readers:      "--dnf does not read",
		loginCommand: "sudo glab auth login --hostname %s",
	}
	dnfLoginExchange = exchangeConsumer{
		failure:      "--dnf reads only the token stored in glab's configuration, unless the token comes from a CI/CD job's credentials",
		readers:      "--dnf does not read it from",
		loginCommand: "sudo glab auth login --hostname %s",
	}
)

// obtainError reports a failed Obtain whose Legacy client reads credentials
// from the configuration file only. Only a failed exchange of that stored
// credential gets exchangeError's hint, since only it fails the way consumer
// would.
func (o *options) obtainError(hostname string, consumer exchangeConsumer, err error) error {
	if _, ok := errors.AsType[*artifactcentral.LegacyExchangeError](err); ok {
		return o.exchangeError(hostname, consumer, err)
	}
	return fmt.Errorf("failed to get Artifact Central token: %w", err)
}

// exchangeError reports a failed exchange whose client reads credentials from
// the configuration file only, naming an absent stored credential as the
// cause when that is what it is.
//
// Worth two config reads on a path that is already failing: the exchange
// resolves credentials from the configuration file only (see
// credHelperApiClient's wiring in newCmd), so a bare "401 Unauthorized" is
// baffling to a user holding a GITLAB_TOKEN every other glab command accepts.
// The remedy is also not guessable from the status code, since
// `glab auth login` is what writes the file the Docker credential helper reads.
//
// Read failures add no hint: api.NewClientFromConfig would have failed on the
// same unreadable token before the exchange ran, so it cannot be the cause here.
func (o *options) exchangeError(hostname string, consumer exchangeConsumer, err error) error {
	wrapped := fmt.Errorf("failed to exchange an Artifact Central token from %s; %s: %w", hostname, consumer.failure, err)

	// The environment is excluded, matching how the exchange's own client
	// resolved its credential: a token only the environment holds is not one
	// `docker pull` can ever use, so it must not silence the hint.
	stored, _, storedErr := o.cfg.GetWithSource(hostname, "token", false)
	if storedErr != nil || stored != "" {
		return wrapped
	}

	// job_token is read with the environment included, on purpose: CI_JOB_TOKEN
	// is how the Docker credential helper authenticates inside a CI job, so a
	// host holding only that one is configured, not unconfigured.
	jobToken, jobTokenErr := o.cfg.Get(hostname, "job_token")
	if jobTokenErr != nil || jobToken != "" {
		return wrapped
	}

	loginCommand := fmt.Sprintf(consumer.loginCommand, hostname)
	// No trailing period on either message: the CLI's error renderer appends one.
	if environment, source := config.GetFromEnvWithSource("token"); environment != "" {
		return fmt.Errorf("%w. %s is set, but nothing is stored for %s and %s the environment; run `%s` to store a token", wrapped, source, hostname, consumer.readers, loginCommand)
	}
	return fmt.Errorf("%w. No token is stored for %s; run `%s` to store one", wrapped, hostname, loginCommand)
}
