//go:build !integration

package login

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactregistry"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

// apiHost returns srv's host:port, since the api_host config key takes a bare
// host:port rather than a full URL.
func apiHost(t *testing.T, srv *httptest.Server) string {
	t.Helper()

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return u.Host
}

// mustURL parses raw the way validate does, so a writer test hands its writer
// the same *url.URL the command would.
func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()

	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

// storedToken is the credential newServerConfig puts in the configuration file,
// named so a test can tell it apart from one set in the environment.
const storedToken = "config-token"

// newServerConfig builds a config that routes each of hostnames' API traffic to
// srv and gives each a stored token.
//
// The token goes in the configuration file rather than GITLAB_TOKEN because the
// --docker path builds its client with api.WithoutTokenFromEnvironment, the same
// way the Docker credential helper builds its own, so an environment token would
// be ignored here exactly as it is at `docker pull` time.
func newServerConfig(t *testing.T, srv *httptest.Server, hostnames ...string) config.Config {
	t.Helper()

	var yaml strings.Builder
	yaml.WriteString("---\nhosts:\n")
	for _, hostname := range hostnames {
		yaml.WriteString("  " + hostname + ":\n" +
			"    token: " + storedToken + "\n" +
			"    api_host: " + apiHost(t, srv) + "\n" +
			"    api_protocol: http\n")
	}

	return config.NewFromString(yaml.String())
}

// clearAmbientTokens empties every environment variable the token and job_token
// config keys resolve through, so a developer's shell or a CI job cannot decide
// whether a test's host counts as having a credential. GLAB_ENABLE_CI_AUTOLOGIN
// is in the list because it is what maps job_token onto CI_JOB_TOKEN.
func clearAmbientTokens(t *testing.T) {
	t.Helper()

	for _, name := range []string{"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN", "JOB_TOKEN", "GLAB_ENABLE_CI_AUTOLOGIN"} {
		t.Setenv(name, "")
	}
}

// newTestExec wires NewCmd to cfg, which is where the --docker path finds
// everything it needs: the API endpoint and credential for the verification
// exchange, and the artifact_registry_domains it reads and writes.
func newTestExec(t *testing.T, cfg config.Config) cmdtest.CmdExecFunc {
	t.Helper()

	clearJobEnv(t)
	return cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithConfig(cfg))
}

// newWriterTestExec wires NewCmd to an api.Client pointed at srv. Every writer
// path (--maven, --gradle, --npm, --sbt, --yarn) exchanges through
// options.apiClient, which is f.ApiClient, so unlike newTestExec it needs no
// config: nothing on those paths reads one. Only --docker does.
func newWriterTestExec(t *testing.T, srv *httptest.Server) cmdtest.CmdExecFunc {
	t.Helper()

	clearJobEnv(t)
	return tokenexchangetest.NewTestExec(t, srv, NewCmd)
}

// wireRequest mirrors the JSON body `glab artifact-registry login` sends to
// POST /api/v4/token_exchange for the non-docker writers.
type wireRequest = tokenexchangetest.WireRequest

// tokenServer starts a fake token_exchange endpoint that always returns
// wantToken, decoding each request body into gotBody.
func tokenServer(t *testing.T, wantToken string, gotBody *wireRequest) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	return tokenexchangetest.NewTokenExchangeServer(t, wantToken, gotBody)
}

// supportedOS stands in for dockercredhelper.Supported in tests that build
// options directly, so they exercise validate on the supported-platform path
// whatever the test host is.
func supportedOS() error { return nil }

// dockerTokenServer starts a token_exchange endpoint that succeeds, for the
// --docker path's pre-write verification exchange.
func dockerTokenServer(t *testing.T) *httptest.Server {
	t.Helper()

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})

	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"` + token + `"}`))
	})
	return srv
}

func TestLogin_NoToolFlag(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--registry registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at least one of the flags")
}

// TestLogin_TwoToolFlags pins that every pair of tool flags is refused, not
// just the two the group started with. Each tool writes its own credential
// file, so a pair that slipped through the group would write two of them from
// one exchange.
func TestLogin_TwoToolFlags(t *testing.T) {
	tools := []string{"--docker", "--dnf", "--maven", "--gradle", "--npm", "--sbt", "--go", "--yarn", "--apt"}

	for i, first := range tools {
		for _, second := range tools[i+1:] {
			t.Run(first+" "+second, func(t *testing.T) {
				exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

				_, err := exec(first + " " + second + " --registry registry.example.com")
				require.Error(t, err)
				assert.Contains(t, err.Error(), "none of the others can be")
			})
		}
	}
}

func TestLogin_ToolFlagFalseLeavesNoneSelected(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	// MarkFlagsOneRequired only checks that a flag in the group was passed,
	// so --docker=false alone satisfies it and reaches validate() with no
	// tool actually selected.
	_, err := exec("--docker=false --registry registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --docker, --dnf, --maven, --gradle, --npm, --sbt, --go, --yarn, and --apt: all false leaves no tool selected")
}

func TestLogin_MissingRegistry(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--docker")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "required flag")
}

func TestLogin_RegistryMustBeBareHostname(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--docker --registry https://has-a-scheme.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bare hostname")
}

func TestLogin_RegistryMustNotContainComma(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--docker --registry registry.example.com,other.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "comma")
}

func TestLogin_RegistryMustNotBeEmpty(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	// cobra's MarkFlagRequired only checks that the flag was passed, so an
	// explicitly empty value reaches validate().
	_, err := exec(`--docker --registry ""`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --registry: must not be empty")
}

// TestLogin_RegistryMustNotContainControlCharacters exercises validate()
// directly: shlex-parsing a CLI string can't produce an embedded literal
// newline in --registry, so this goes through options.validate() rather
// than exec().
func TestLogin_RegistryMustNotContainControlCharacters(t *testing.T) {
	for name, o := range map[string]*options{
		"maven":  {registry: "https://ar.example.com/\nEvil=1", writer: writerForFlag("maven")},
		"gradle": {registry: "https://ar.example.com/\nEvil=1", writer: writerForFlag("gradle")},
		"npm":    {registry: "https://ar.example.com/\nEvil=1", writer: writerForFlag("npm")},
		"sbt":    {registry: "https://ar.example.com/\nEvil=1", writer: writerForFlag("sbt")},
		"yarn":   {registry: "https://ar.example.com/\nEvil=1", writer: writerForFlag("yarn")},
		"go":     {registry: "https://ar.example.com/\nEvil=1", writer: writerForFlag("go")},
		"apt":    {registry: "https://ar.example.com/acme/debian/x\nEvil=1", writer: writerForFlag("apt"), goos: "linux"},
		"docker": {registry: "ar.example.com\nEvil=1", docker: true, supportedOS: supportedOS},
	} {
		t.Run(name, func(t *testing.T) {
			err := o.validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "control characters")
		})
	}
}

func TestLogin_RegistryAliasMustBeSafeCharacters(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec(`--maven --registry https://ar.example.com --registry-alias "bad<id>"`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--registry-alias")
}

func TestLogin_RegistryAliasIgnoredOutsideMavenGradleWarning(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv := dockerTokenServer(t)
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	out, err := exec("--docker --registry registry.example.com --registry-alias my-alias")
	require.NoError(t, err)
	assert.Contains(t, out.ErrBuf.String(), "--registry-alias is ignored")
}

func TestLogin_ConfigFileIgnoredOutsideMavenSbtWarning(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv := dockerTokenServer(t)
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	out, err := exec("--docker --registry registry.example.com --config-file settings.xml")
	require.NoError(t, err)
	assert.Contains(t, out.ErrBuf.String(), "--config-file is ignored")
}

func TestLogin_ConfigFileMustNotBeDirectory(t *testing.T) {
	for _, tool := range []string{"--maven", "--sbt"} {
		t.Run(tool, func(t *testing.T) {
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

			_, err := exec(tool + " --registry https://ar.example.com --config-file " + t.TempDir())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid --config-file")
		})

		t.Run(tool+" trailing separator on a missing directory", func(t *testing.T) {
			setHome(t, t.TempDir())
			srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request to fake server: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			})
			exec := newWriterTestExec(t, srv)
			dir := filepath.Join(t.TempDir(), "newdir")

			_, err := exec(tool + " --registry https://ar.example.com --config-file " + dir + string(os.PathSeparator))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "is a directory")
			assert.EqualValues(t, 0, count.Load(), "a directory path must be rejected before the token exchange")
			assert.NoDirExists(t, dir)
		})
	}
}

// TestLogin_Sbt_ConfigFileMustBeSbtFile pins that --sbt refuses a file sbt
// would not load as Scala, such as the ~/.sbt/.credentials properties file,
// before the token exchange and without touching the file.
func TestLogin_Sbt_ConfigFileMustBeSbtFile(t *testing.T) {
	setHome(t, t.TempDir())
	srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to fake server: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	exec := newWriterTestExec(t, srv)
	path := filepath.Join(t.TempDir(), ".credentials")
	const fixture = "realm=Sonatype Nexus Repository Manager\nhost=example.com\n"
	require.NoError(t, os.WriteFile(path, []byte(fixture), 0o600))

	_, err := exec("--sbt --registry https://ar.example.com --config-file " + path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not a .sbt file")
	assert.EqualValues(t, 0, count.Load(), "a non-.sbt path must be rejected before the token exchange")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, fixture, string(got))
}

func TestLogin_Npm_RegistryMustHaveSchemeAndHost(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--npm --registry registry.example.com:8080")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "scheme and host")
}

// TestLogin_Gradle_RegistryMustHaveSchemeAndHost pins that --gradle is held to
// the same URL shape as --npm and --sbt. It writes the registry into
// {alias}Url, so a value that is not a URL only fails later, at build time.
// --maven is the exception and has its own test below.
func TestLogin_Gradle_RegistryMustHaveSchemeAndHost(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--gradle --registry registry.example.com:8080")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "scheme and host")
}

// TestLogin_Maven_RegistryNeedsNoURLShape pins the deliberate exception: a
// <server> block carries only the alias and the credentials, and the URL lives
// in the caller's pom.xml, so --maven accepts a bare host.
func TestLogin_Maven_RegistryNeedsNoURLShape(t *testing.T) {
	setHome(t, t.TempDir())

	wantToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, count := tokenServer(t, wantToken, &gotBody)
	exec := newWriterTestExec(t, srv)

	_, err := exec("--maven --registry registry.example.com")
	require.NoError(t, err)
	assert.EqualValues(t, 1, count.Load())
}

func TestLogin_Sbt_RegistryMustHaveSchemeAndHost(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--sbt --registry registry.example.com:8080")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "scheme and host")
}

func TestLogin_Yarn_RegistryMustHaveSchemeAndHost(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--yarn --registry registry.example.com:8080")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "scheme and host")
}

// TestLogin_Sbt_SuccessMessageNamesEachFileAndItsVersion pins that the message
// says which file each sbt version reads. sbt picks one from the sbt.version a
// project declares, so a message naming only one file leaves a user on the
// other version unable to tell where the token went.
func TestLogin_Sbt_SuccessMessageNamesEachFileAndItsVersion(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, _ := tokenServer(t, token, &gotBody)
	exec := newWriterTestExec(t, srv)

	out, err := exec("--sbt --registry https://ar.example.com")
	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "Configured sbt for https://ar.example.com. Wrote "+
		sbtCredentialsPath(home)+" for sbt 1.x and "+sbt2CredentialsPath(home)+" for sbt 2.x.")
	assert.Empty(t, out.ErrBuf.String())
}

// TestLogin_Sbt_SuccessMessageSaysARunningSbtKeepsItsCredentials pins the
// reload hint. sbt compiles credentials.sbt when it loads the build, and sbt 2.x
// keeps a server running for days by default, so without the hint a refreshed
// login looks done while the next build still sends the expired token.
func TestLogin_Sbt_SuccessMessageSaysARunningSbtKeepsItsCredentials(t *testing.T) {
	setHome(t, t.TempDir())

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, _ := tokenServer(t, token, &gotBody)
	exec := newWriterTestExec(t, srv)

	out, err := exec("--sbt --registry https://ar.example.com")
	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "An sbt shell or sbt 2.x server that is already running keeps the credentials it loaded: run `reload` in it, or `sbt shutdown`.")
}

// TestLogin_Sbt_WarnsAboutASkippedVariable pins the warning for a relative
// SBT_CONFIG_HOME. sbt 2.x resolves it against the build directory, so the
// sbt 2.x file the success line names is one that build never reads.
func TestLogin_Sbt_WarnsAboutASkippedVariable(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("SBT_CONFIG_HOME", "relative")

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, _ := tokenServer(t, token, &gotBody)
	exec := newWriterTestExec(t, srv)

	out, err := exec("--sbt --registry https://ar.example.com")
	require.NoError(t, err)
	assert.Contains(t, out.ErrBuf.String(), "SBT_CONFIG_HOME is blank or a relative path, so glab skipped it.")
}

// TestLogin_Yarn_SuccessMessageClaimsOnlyTheToken pins that the message says a
// token was written, not that Yarn was configured: Yarn keeps fetching from
// its default registry until npmRegistryServer names this one.
func TestLogin_Yarn_SuccessMessageClaimsOnlyTheToken(t *testing.T) {
	setHome(t, t.TempDir())

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, _ := tokenServer(t, token, &gotBody)
	exec := newWriterTestExec(t, srv)

	out, err := exec("--yarn --registry https://ar.example.com")
	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "Wrote a Yarn auth token for https://ar.example.com.")
	assert.Contains(t, out.OutBuf.String(), "npmRegistryServer")
	assert.NotContains(t, out.OutBuf.String(), "Configured")
	assert.Empty(t, out.ErrBuf.String())
}

// TestLogin_Yarn_WarnsAboutAScopeWithItsOwnToken pins the warning for a scope
// whose own npmAuthToken Yarn sends instead of the token this command wrote.
func TestLogin_Yarn_WarnsAboutAScopeWithItsOwnToken(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	fixture := "npmScopes:\n  acme:\n    npmRegistryServer: \"https://ar.example.com\"\n    npmAuthToken: old\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, ".yarnrc.yml"), []byte(fixture), 0o600))

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, _ := tokenServer(t, token, &gotBody)
	exec := newWriterTestExec(t, srv)

	out, err := exec("--yarn --registry https://ar.example.com")
	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "Wrote a Yarn auth token for https://ar.example.com.")
	assert.Contains(t, out.ErrBuf.String(), `The npmScopes entry "acme" in ~/.yarnrc.yml has its own npmAuthToken or npmAuthIdent, and Yarn sends that for @acme packages instead of this token.`)
}

// TestLogin_RegistryWithoutASchemeIsRejected pins the "scheme" half of the
// message the URL-shaped writers share. url.Parse gives a
// scheme-relative "//ar.example.com" a host and no scheme, so a host-only
// check would accept it, and --gradle would write it verbatim into {alias}Url
// for Gradle to reject at build time.
func TestLogin_RegistryWithoutASchemeIsRejected(t *testing.T) {
	for flag, registry := range map[string]string{
		"--gradle": "//ar.example.com",
		"--npm":    "//ar.example.com",
		"--sbt":    "//ar.example.com",
		"--go":     "//ar.example.com",
		"--yarn":   "//ar.example.com",
		"--apt":    "//ar.example.com/acme/debian/x",
	} {
		t.Run(flag, func(t *testing.T) {
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

			_, err := exec(flag + " --registry " + registry)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "scheme and host")
		})
	}
}

// TestLogin_RegistryHostMustLookLikeAHost pins that a host carrying anything
// but host-name characters is refused before a writer sees it. url.Parse
// accepts '"', '(' and ')' in a host, and credentials.sbt is compiled as
// Scala: one '"' closes the string literal, so the rest of the host would land
// in the file as code that sbt runs on every build.
// Exercised through options.validate() rather than exec(), since shlex cannot
// carry an unbalanced quote through a command line.
func TestLogin_RegistryHostMustLookLikeAHost(t *testing.T) {
	for name, registry := range map[string]string{
		"scala injection": `https://x")+sys.error("boom")+Credentials("z/`,
		"single quote":    `https://ar.example.com"/`,
		"unicode host":    `https://münchen.example.com/`,
	} {
		for _, o := range []*options{
			{registry: registry, writer: writerForFlag("gradle")},
			{registry: registry, writer: writerForFlag("npm")},
			{registry: registry, writer: writerForFlag("sbt")},
			{registry: registry, writer: writerForFlag("yarn")},
			{registry: registry, writer: writerForFlag("go")},
			{registry: registry + "acme/debian/x", writer: writerForFlag("apt"), goos: "linux"},
		} {
			t.Run(name, func(t *testing.T) {
				err := o.validate()

				require.Error(t, err)
				assert.Contains(t, err.Error(), "its host must be")
			})
		}
	}
}

// TestLogin_RegistryHostAcceptsAnIPAddress guards the other side of that
// check: an IP literal is a legitimate registry host, and an IPv6 one arrives
// from url.Parse without its brackets.
func TestLogin_RegistryHostAcceptsAnIPAddress(t *testing.T) {
	for _, registry := range []string{"https://192.0.2.10:8443/", "https://[2001:db8::1]:8443/"} {
		t.Run(registry, func(t *testing.T) {
			setHome(t, t.TempDir())

			token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
			})
			var gotBody wireRequest
			srv, count := tokenServer(t, token, &gotBody)
			exec := newWriterTestExec(t, srv)

			_, err := exec("--npm --registry " + registry)

			require.NoError(t, err)
			assert.EqualValues(t, 1, count.Load())
		})
	}
}

// TestLogin_UnresolvableHomeDirectoryIsReported pins the shared homeDir
// helper's contract: every writer roots its target path in the home
// directory, and each one reports the same failure, in the same words, when
// it cannot be resolved.
func TestLogin_UnresolvableHomeDirectoryIsReported(t *testing.T) {
	for _, flag := range []string{"--gradle", "--npm", "--sbt", "--go", "--yarn"} {
		t.Run(flag, func(t *testing.T) {
			setHome(t, "")

			token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
			})
			var gotBody wireRequest
			srv, _ := tokenServer(t, token, &gotBody)
			exec := newWriterTestExec(t, srv)

			_, err := exec(flag + " --registry https://ar.example.com")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "resolving home directory")
		})
	}
}

// writerPaths maps each token-writing tool flag to the file it writes, keyed by
// flag so a new writer that forgets to register here fails the "every tool flag
// is covered" check in TestLogin_DispatchesToTheSelectedWriter.
var writerPaths = map[string]func(home string) string{
	"--maven":  settingsPath,
	"--gradle": gradlePropertiesPath,
	"--npm":    npmrcPath,
	"--sbt":    sbtCredentialsPath,
	"--go":     netrcFilePath,
	"--yarn":   yarnrcPath,
}

// TestLogin_DispatchesToTheSelectedWriter pins which writer each tool flag
// reaches. Asserting the exchange happened is not enough on its own: every arm
// exchanges a token, so a flag wired to the wrong writer would satisfy a
// request-count assertion. Each case therefore also checks that the token
// landed in that tool's file and that no other tool's file was created.
func TestLogin_DispatchesToTheSelectedWriter(t *testing.T) {
	paths := writerPaths

	for flag, wantPath := range paths {
		t.Run(flag, func(t *testing.T) {
			home := t.TempDir()
			setHome(t, home)

			wantToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
			})
			var gotBody wireRequest
			srv, count := tokenServer(t, wantToken, &gotBody)
			exec := newWriterTestExec(t, srv)

			_, err := exec(flag + " --registry https://ar.example.com")
			require.NoError(t, err)
			assert.EqualValues(t, 1, count.Load())

			got, err := os.ReadFile(wantPath(home))
			require.NoError(t, err, "%s must write its own file", flag)
			assert.Contains(t, string(got), wantToken, "%s must write the exchanged token", flag)

			for otherFlag, otherPath := range paths {
				if otherFlag == flag {
					continue
				}
				_, err := os.Stat(otherPath(home))
				assert.ErrorIs(t, err, os.ErrNotExist, "%s must not write %s's file", flag, otherFlag)
			}
		})
	}

	// Guards the map above against drifting from the command's actual flag set,
	// in the direction that matters: a writer added without a writerPaths entry
	// is one this test and TestLogin_TokenWithALineBreakReachesNoWriter would
	// silently stop covering. Walking the map instead would only catch a flag
	// that was removed.
	//
	// --docker is the one tool flag with no writerPaths entry: it registers a
	// credential helper rather than writing a credential file of its own.
	// --apt writes under /etc and needs a Debian repository URL, so
	// apt_test.go covers it with its own dispatch and line-break tests.
	for _, w := range writers {
		if w.flag == "apt" {
			continue
		}
		_, ok := paths["--"+w.flag]
		assert.True(t, ok, "--%s writes a credential file but has no writerPaths entry", w.flag)
	}
	assert.Len(t, paths, len(writers)-1, "writers table and writerPaths must have the same number of entries, --apt aside")
}

// TestLogin_TokenWithALineBreakReachesNoWriter pins that a token carrying a line
// break is refused before any credential file is touched.
//
// Every writer interpolates the token into a file it does not re-parse, so a
// line break in it becomes a line of that file: a bare entry in .npmrc or
// gradle.properties, and in credentials.sbt a syntax error in a file sbt
// compiles as Scala, which breaks every later build.
//
// The break survives the claims decode, which is why the shape check in
// artifactregistry.exchange is load-bearing rather than belt-and-braces: Go's
// base64 decoder treats "\r" and "\n" as insignificant whitespace, so a token
// whose signature segment carries one decodes cleanly, claims and all. Bytes
// like "=", ":" and '"' cannot get this far, the base64 decode rejects those
// already; the line breaks were the gap.
func TestLogin_TokenWithALineBreakReachesNoWriter(t *testing.T) {
	for flag, path := range writerPaths {
		t.Run(flag, func(t *testing.T) {
			home := t.TempDir()
			setHome(t, home)

			valid := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
			})
			// Spliced into the signature segment, so what follows the break would
			// land on its own line in the written file.
			cut := strings.LastIndex(valid, ".") + 3
			require.Less(t, cut, len(valid), "the signature segment must be long enough to split")
			crafted := valid[:cut] + "\n" + valid[cut:]

			var gotBody wireRequest
			srv, count := tokenServer(t, crafted, &gotBody)
			exec := newWriterTestExec(t, srv)

			_, err := exec(flag + " --registry https://ar.example.com")

			require.Error(t, err, "%s must refuse a token carrying a line break", flag)
			assert.EqualValues(t, 1, count.Load(), "the refusal must come after the exchange, not instead of it")

			_, statErr := os.Stat(path(home))
			assert.ErrorIs(t, statErr, os.ErrNotExist, "%s must write nothing when the token is refused", flag)
		})
	}
}

func TestLogin_Maven_DurationOutOfRange(t *testing.T) {
	srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to fake server: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	exec := newWriterTestExec(t, srv)

	_, err := exec("--maven --registry https://ar.example.com --duration 13h")
	require.Error(t, err)
	assert.EqualValues(t, 0, count.Load(), "an out-of-range duration must be rejected before making an HTTP call")
}

func TestLogin_Maven_DispatchesToWriterAfterExchangingToken(t *testing.T) {
	setHome(t, t.TempDir())

	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	wantToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(exp),
	})

	var gotBody wireRequest
	srv, count := tokenServer(t, wantToken, &gotBody)
	exec := newWriterTestExec(t, srv)

	_, err := exec("--maven --registry https://ar.example.com")
	require.NoError(t, err)
	assert.EqualValues(t, 1, count.Load())
}

func TestLogin_ConfigFile_WritesNamedFileOnly(t *testing.T) {
	for _, tc := range []struct {
		tool, file, wantMessage string
	}{
		{tool: "--maven", file: "ci-settings.xml", wantMessage: "Configured Maven server"},
		{tool: "--sbt", file: "credentials.sbt", wantMessage: "Configured sbt"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			home := t.TempDir()
			setHome(t, home)
			configFile := filepath.Join(t.TempDir(), tc.file)

			wantToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			})
			srv, _ := tokenServer(t, wantToken, &wireRequest{})
			exec := newWriterTestExec(t, srv)

			out, err := exec(tc.tool + " --registry https://ar.example.com --config-file " + configFile)
			require.NoError(t, err)

			content, err := os.ReadFile(configFile)
			require.NoError(t, err)
			assert.Contains(t, string(content), wantToken)
			assert.Contains(t, out.OutBuf.String(), tc.wantMessage)
			assert.Contains(t, out.OutBuf.String(), configFile, "the success message must name --config-file so a mistyped path is visible")

			entries, err := os.ReadDir(home)
			require.NoError(t, err)
			assert.Empty(t, entries, "nothing may be written under HOME when --config-file is set")
		})
	}
}

// TestLogin_Maven_ForwardsDurationToExchange pins the --duration value the
// --maven path puts on the wire, in both directions: an explicit value must
// reach token_exchange instead of the flag's default, and an omitted flag must
// send DefaultDuration rather than whatever a previous run asked for.
func TestLogin_Maven_ForwardsDurationToExchange(t *testing.T) {
	tests := []struct {
		name          string
		args          string
		wantExpiresIn time.Duration
	}{
		{
			name:          "explicit duration is forwarded",
			args:          "--maven --registry https://ar.example.com --duration 42m",
			wantExpiresIn: 42 * time.Minute,
		},
		{
			name:          "omitted duration sends the default",
			args:          "--maven --registry https://ar.example.com",
			wantExpiresIn: artifactregistry.DefaultDuration,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setHome(t, t.TempDir())

			wantToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(tc.wantExpiresIn).Truncate(time.Second)),
			})

			var gotBody wireRequest
			srv, count := tokenServer(t, wantToken, &gotBody)
			exec := newWriterTestExec(t, srv)

			_, err := exec(tc.args)
			require.NoError(t, err)

			assert.EqualValues(t, 1, count.Load())
			assert.Equal(t, wireRequest{
				Audience:  "gitlab-artifact-registry",
				ExpiresIn: int(tc.wantExpiresIn.Seconds()),
			}, gotBody)
		})
	}
}

// TestLogin_Maven_DefaultRegistryAliasIsDerivedFromRegistry pins that a
// --maven login with no --registry-alias writes a <server> block keyed by an
// alias derived from --registry, not a literal or empty id.
func TestLogin_Maven_DefaultRegistryAliasIsDerivedFromRegistry(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	wantToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, _ := tokenServer(t, wantToken, &gotBody)
	exec := newWriterTestExec(t, srv)

	_, err := exec("--maven --registry https://ar.example.com")
	require.NoError(t, err)

	content, readErr := os.ReadFile(settingsPath(home))
	require.NoError(t, readErr)
	assert.Contains(t, string(content), "<id>artifact-registry-ar-example-com</id>")
}

// TestLogin_RegistryMustNotContainWhitespace covers the value that would
// otherwise be written verbatim into artifact_registry_domains and read back
// trimmed by config.ParseDomains: the credHelpers key Docker looks up would
// never match, and each login would append another entry to the domain list.
func TestLogin_RegistryMustNotContainWhitespace(t *testing.T) {
	tests := []struct {
		name     string
		registry string
	}{
		{name: "leading space", registry: " registry.example.com"},
		{name: "trailing space", registry: "registry.example.com "},
		{name: "inner tab", registry: "registry.example.com\tother.example.com"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

			_, err := exec(`--docker --registry "` + tc.registry + `"`)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid --registry: must not contain whitespace or control characters")
		})
	}
}

func TestLogin_InvalidHostname(t *testing.T) {
	tests := []struct {
		name     string
		hostname string
	}{
		{name: "URL rather than hostname", hostname: "https://gitlab.example.com"},
		{name: "hostname with a port", hostname: "gitlab.example.com:8080"},
		{name: "hostname with a path", hostname: "gitlab.example.com/foo"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

			_, err := exec("--docker --registry registry.example.com --hostname " + tc.hostname)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "error parsing --hostname")
		})
	}
}

// TestLogin_HostnameMustNotContainWhitespace covers what
// glinstance.HostnameValidator lets through: it rejects only "/" and ":", so
// without this check a hostname with a space reaches glinstance.APIEndpoint and
// fails with a net/url parse error instead of a FlagError naming the flag.
func TestLogin_HostnameMustNotContainWhitespace(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec(`--docker --registry registry.example.com --hostname "gitlab example.com"`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --hostname: must not contain whitespace or control characters")
}

func TestLogin_Docker_ExchangeFailureWritesNothing(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	// glab is on PATH here on purpose: with it missing, the shim assertion
	// below would pass because Install could never have run, rather than
	// because the failed exchange stopped it.
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"artifact registry is disabled for this project"}`))
	})
	cfg := newServerConfig(t, srv, glinstance.DefaultHostname)
	exec := newTestExec(t, cfg)

	_, err := exec("--docker --registry registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "artifact registry is disabled for this project")

	domains, getErr := cfg.Get(glinstance.DefaultHostname, "artifact_registry_domains")
	require.NoError(t, getErr)
	assert.Empty(t, domains, "a failed exchange must leave no config behind")

	_, statErr := os.Stat(filepath.Join(binDir, "docker-credential-glab"))
	assert.True(t, os.IsNotExist(statErr), "a failed exchange must leave no shim behind")

	_, statErr = os.Stat(filepath.Join(home, ".docker", "config.json"))
	assert.True(t, os.IsNotExist(statErr), "a failed exchange must leave no credHelpers entry behind")
}

// TestLogin_Docker_UnsupportedOSFailsBeforeTheExchange pins that an
// unsupported platform is rejected in validate, not by
// dockercredhelper.Install after run has already exchanged a token. A user on
// Windows must not mint a live credential to be told Docker can never use it.
func TestLogin_Docker_UnsupportedOSFailsBeforeTheExchange(t *testing.T) {
	o := &options{
		supportedOS: func() error { return errors.New(`operating system "windows" is not supported`) },
		registry:    "registry.example.com",
		docker:      true,
	}

	err := o.validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not supported")
}

func TestLogin_RegistryMustNotContainPath(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--docker --registry registry.example.com/some/path")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain a path")
}

// TestLogin_Docker_VerificationTokenUsesMinDuration pins the lifetime of the
// token this command exchanges and throws away. Nothing sends it, so it asks
// for the shortest lifetime the server issues rather than the server default.
func TestLogin_Docker_VerificationTokenUsesMinDuration(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})

	var gotBody struct {
		ExpiresIn *int `json:"expires_in"`
	}
	var decodeErr error
	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Recorded rather than asserted: a failed assertion inside a handler
		// runs on the server's goroutine, where it cannot fail the test.
		decodeErr = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"` + token + `"}`))
	})
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	_, err := exec("--docker --registry registry.example.com")
	require.NoError(t, err)

	require.NoError(t, decodeErr)
	require.NotNil(t, gotBody.ExpiresIn, "expires_in must be sent, so the server does not apply its own default")
	assert.Equal(t, int(artifactregistry.MinDuration.Seconds()), *gotBody.ExpiresIn)
}

// TestLogin_Docker_VerificationUsesTheStoredCredential pins that the
// verification exchange authenticates as the identity the Docker credential
// helper will use. The helper ignores GITLAB_TOKEN, so verifying with it would
// check an identity Docker never uses: a valid GITLAB_TOKEN over a dead stored
// token would report a successful login whose every `docker pull` then 401s.
func TestLogin_Docker_VerificationUsesTheStoredCredential(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())
	clearAmbientTokens(t)
	t.Setenv("GITLAB_TOKEN", "environment-token")

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})

	// Recorded rather than asserted: a failed assertion inside a handler runs on
	// the server's goroutine, where it cannot fail the test.
	var gotToken string
	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get(gitlab.AccessTokenHeaderName)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"` + token + `"}`))
	})
	var debug bytes.Buffer
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false,
		cmdtest.WithConfig(newServerConfig(t, srv, glinstance.DefaultHostname)), cmdtest.WithHTTPDebugWriter(&debug))

	_, err := exec("--docker --registry registry.example.com")
	require.NoError(t, err)

	assert.Equal(t, storedToken, gotToken)
	assert.Contains(t, debug.String(), "/api/v4/token_exchange")
	assert.Contains(t, debug.String(), "[REDACTED]")
	assert.NotContains(t, debug.String(), storedToken)
}

// TestLogin_Docker_VerificationFailsWhenOnlyTheEnvironmentHasAToken is the
// other half: with nothing stored for the host, the exchange goes out
// unauthenticated and the login fails, even though GITLAB_TOKEN would have made
// it succeed. That is the point, since `docker pull` has the same nothing to
// authenticate with, so the error has to name the environment token the user is
// about to blame for working everywhere else.
func TestLogin_Docker_VerificationFailsWhenOnlyTheEnvironmentHasAToken(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)
	clearAmbientTokens(t)
	t.Setenv("GITLAB_TOKEN", "environment-token")

	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(gitlab.AccessTokenHeaderName) == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"401 Unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"should not be reached"}`))
	})

	cfg := config.NewFromString("---\nhosts:\n  " + glinstance.DefaultHostname + ":\n" +
		"    user: someone\n" +
		"    api_host: " + apiHost(t, srv) + "\n" +
		"    api_protocol: http\n")
	exec := newTestExec(t, cfg)

	_, err := exec("--docker --registry registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	assert.Contains(t, err.Error(), "GITLAB_TOKEN is set, but nothing is stored for "+glinstance.DefaultHostname)
	assert.Contains(t, err.Error(), "glab auth login --hostname "+glinstance.DefaultHostname)

	_, statErr := os.Stat(filepath.Join(home, ".docker", "config.json"))
	assert.True(t, os.IsNotExist(statErr), "a failed verification must leave no credHelpers entry behind")
}

// TestLogin_Docker_ExchangeFailureHintsAtTheMissingToken covers the same
// unauthenticated exchange with no environment token either. "401 Unauthorized"
// alone would not tell the user that `glab auth login` is what writes the file
// the Docker credential helper reads.
func TestLogin_Docker_ExchangeFailureHintsAtTheMissingToken(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())
	clearAmbientTokens(t)

	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"401 Unauthorized"}`))
	})

	cfg := config.NewFromString("---\nhosts:\n  " + glinstance.DefaultHostname + ":\n" +
		"    user: someone\n" +
		"    api_host: " + apiHost(t, srv) + "\n" +
		"    api_protocol: http\n")
	exec := newTestExec(t, cfg)

	_, err := exec("--docker --registry registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "No token is stored for "+glinstance.DefaultHostname)
	assert.Contains(t, err.Error(), "glab auth login --hostname "+glinstance.DefaultHostname)
}

// TestLogin_Docker_ExchangeFailureWithAJobTokenAddsNoHint covers the CI case: a
// host whose only credential is a job token is configured, since that is what
// the Docker credential helper authenticates with inside a CI job, so telling
// the user to run `glab auth login` would be wrong.
func TestLogin_Docker_ExchangeFailureWithAJobTokenAddsNoHint(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())
	clearAmbientTokens(t)

	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"403 Forbidden"}`))
	})

	cfg := config.NewFromString("---\nhosts:\n  " + glinstance.DefaultHostname + ":\n" +
		"    job_token: ci-job-token\n" +
		"    api_host: " + apiHost(t, srv) + "\n" +
		"    api_protocol: http\n")
	exec := newTestExec(t, cfg)

	_, err := exec("--docker --registry registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403 Forbidden")
	assert.NotContains(t, err.Error(), "glab auth login")
	assert.NotContains(t, err.Error(), "No token is stored")
}

// TestLogin_Docker_ExchangeFailureWithAStoredTokenAddsNoHint keeps the hint
// honest: a host that does have a stored token failed the exchange for some
// other reason, and telling the user to log in again would send them the wrong
// way.
func TestLogin_Docker_ExchangeFailureWithAStoredTokenAddsNoHint(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"artifact registry is disabled for this project"}`))
	})
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	_, err := exec("--docker --registry registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "artifact registry is disabled for this project")
	assert.NotContains(t, err.Error(), "glab auth login")
}

func TestLogin_Docker_DefaultsHostnameWhenNotProvided(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv := dockerTokenServer(t)
	cfg := newServerConfig(t, srv, glinstance.DefaultHostname)
	exec := newTestExec(t, cfg)

	_, err := exec("--docker --registry registry.example.com")
	require.NoError(t, err)

	domains, err := cfg.Get(glinstance.DefaultHostname, "artifact_registry_domains")
	require.NoError(t, err)
	assert.Contains(t, domains, "registry.example.com")
}

func TestLogin_Docker_UsesExplicitHostnameWhenProvided(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv := dockerTokenServer(t)
	cfg := newServerConfig(t, srv, glinstance.DefaultHostname, "gitlab.other-instance.example.com")
	exec := newTestExec(t, cfg)

	_, err := exec("--docker --registry registry.example.com --hostname gitlab.other-instance.example.com")
	require.NoError(t, err)

	// The explicit hostname must be used as-is, not overridden by the
	// default-hostname fallback.
	domains, err := cfg.Get("gitlab.other-instance.example.com", "artifact_registry_domains")
	require.NoError(t, err)
	assert.Contains(t, domains, "registry.example.com")

	defaultDomains, err := cfg.Get(glinstance.DefaultHostname, "artifact_registry_domains")
	require.NoError(t, err)
	assert.NotContains(t, defaultDomains, "registry.example.com")
}

// TestLogin_Docker_ExchangeUsesResolvedHostname pins that the API client is
// built from the same hostname the domain is recorded under. The two are
// resolved from one variable, so an exchange can never verify access against a
// different host than the one being configured.
func TestLogin_Docker_ExchangeUsesResolvedHostname(t *testing.T) {
	tests := []struct {
		name     string
		hostname string
		want     string
	}{
		{name: "empty hostname resolves to the default", hostname: "", want: "gitlab.default.example.com"},
		{name: "explicit hostname is used as given", hostname: "gitlab.other.example.com", want: "gitlab.other.example.com"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			o := &options{
				credHelperApiClient: func(repoHost string) (*api.Client, error) {
					got = repoHost
					// Stop before the exchange: the host the client is built
					// for is all this test is about.
					return nil, errors.New("no API client in this test")
				},
				defaultHostname: "gitlab.default.example.com",
				hostname:        tc.hostname,
				registry:        "registry.example.com",
				docker:          true,
			}

			require.Error(t, o.run(t.Context()))
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestLogin_Docker_DurationIgnoredWarning(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv := dockerTokenServer(t)
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	out, err := exec("--docker --registry registry.example.com --duration 30m")
	require.NoError(t, err)
	assert.Contains(t, out.ErrBuf.String(), "--duration is ignored")
}

func TestLogin_Docker_NoDurationWarningWhenFlagNotPassed(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv := dockerTokenServer(t)
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	out, err := exec("--docker --registry registry.example.com")
	require.NoError(t, err)

	// The warning keys off cmd.Flags().Changed("duration"), not off the value,
	// so `--duration 0` still warns even though it matches the flag's default.
	assert.NotContains(t, out.ErrBuf.String(), "--duration is ignored")
}

// TestLogin_Docker_ExplicitZeroDurationStillWarns pins that the warning
// follows Changed, not the value. The flag defaults to zero because nothing
// reads it yet, so a value test would have gone quiet on `--duration 0`.
func TestLogin_Docker_ExplicitZeroDurationStillWarns(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv := dockerTokenServer(t)
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	out, err := exec("--docker --registry registry.example.com --duration 0")
	require.NoError(t, err)
	assert.Contains(t, out.ErrBuf.String(), "--duration is ignored")
}

// TestLogin_Docker_DurationOutOfRangeIsStillIgnored pins that the value is not
// range-checked on this path. --duration is never sent anywhere here, so
// rejecting a value the command has already said it ignores would contradict
// the warning. Step 5 adds the check with the first path that spends the value.
func TestLogin_Docker_DurationOutOfRangeIsStillIgnored(t *testing.T) {
	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, t.TempDir())

	srv := dockerTokenServer(t)
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	out, err := exec("--docker --registry registry.example.com --duration 100h")
	require.NoError(t, err)
	assert.Contains(t, out.ErrBuf.String(), "--duration is ignored")
}

// TestLogin_Docker_GlabNotOnPathFailsBeforeTheExchange pins that a glab PATH
// cannot resolve is rejected in validate, not by dockercredhelper.Install
// after run has already exchanged a token. The shim is written next to glab
// and shells out to it, so this login can never work, and it must not mint a
// live credential to find that out.
//
// The request counter is the assertion that matters: the error alone would
// also pass if Install were still the one raising it. loginDocker's own PATH
// failure, for callers that reach it without validate, is exercised in
// docker_test.go's TestLoginDocker_GlabNotOnPath.
func TestLogin_Docker_GlabNotOnPathFailsBeforeTheExchange(t *testing.T) {
	setPath(t, t.TempDir())
	setHome(t, t.TempDir())

	srv, requests := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	exec := newTestExec(t, newServerConfig(t, srv, glinstance.DefaultHostname))

	_, err := exec("--docker --registry registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "glab")
	assert.Zero(t, requests.Load(), "a login that can never work must not exchange a token")
}

// TestLogin_Docker_BadRegistryIsReportedAheadOfThePlatform pins the order
// inside validate: the environment checks run last, so a user who typed a
// registry they can fix hears about the flag rather than about their platform.
func TestLogin_Docker_BadRegistryIsReportedAheadOfThePlatform(t *testing.T) {
	o := &options{
		supportedOS: func() error { return errors.New(`operating system "windows" is not supported`) },
		registry:    "registry.example.com/some/path",
		docker:      true,
	}

	err := o.validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not contain a path")
}

func TestLogin_NoRefreshTimerIgnoredOutsideDNFWarning(t *testing.T) {
	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	})
	srv, _ := tokenServer(t, token, &wireRequest{})
	setHome(t, t.TempDir())
	exec := newWriterTestExec(t, srv)

	out, err := exec("--npm --no-refresh-timer --registry https://ar.example.com")
	require.NoError(t, err)

	assert.Contains(t, out.Stderr(), "--no-refresh-timer is ignored outside --dnf logins.")
}

func TestLogin_RefreshNeedsDNF(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)

	_, err := exec("--npm --refresh --registry https://ar.example.com")

	var flagErr *cmdutils.FlagError
	require.ErrorAs(t, err, &flagErr)
	assert.ErrorContains(t, err, "invalid --refresh: it applies to --dnf only")
}
