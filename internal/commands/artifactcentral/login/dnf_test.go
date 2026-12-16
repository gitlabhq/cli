//go:build !integration

package login

import (
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/rpmregistrytest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

// testDNFHost is a Linux host run as root whose dnf directories are under a
// temporary directory. Only the repos directory exists, as on a host with
// dnf installed and nothing configured.
func testDNFHost(t *testing.T) dnfHost {
	t.Helper()

	root := t.TempDir()
	host := dnfHost{
		geteuid:  func() int { return 0 },
		reposDir: filepath.Join(root, "yum.repos.d"),
		varsDir:  filepath.Join(root, "dnf", "vars"),
		keysDir:  filepath.Join(root, "pki", "rpm-gpg"),
		unitDir:  filepath.Join(root, "systemd", "system"),
		// Absent, as in a container: tests that install a timer create it.
		systemdRuntimeDir: filepath.Join(root, "run", "systemd", "system"),
		executable: func() (string, error) {
			return "", errors.New("this test installs no timer")
		},
		// The test's own files stand in for root's.
		trustedUID: os.Getuid(),
	}
	// The walk stops above the test's temporary directories, which may sit
	// in a sticky /tmp the timer refuses.
	trustedDir, err := filepath.EvalSymlinks(filepath.Dir(root))
	require.NoError(t, err)
	host.trustedDir = trustedDir
	require.NoError(t, os.Mkdir(host.reposDir, 0o755))
	return host
}

type dnfTest struct {
	goos     string
	host     dnfHost
	registry *rpmregistrytest.Registry
	repoURL  string
	token    string
	// expiresAt is in the local time zone, as the success message prints it.
	expiresAt time.Time
	cfg       config.Config
	exec      cmdtest.CmdExecFunc
	gitlab    *httptest.Server

	mu sync.Mutex
	// exchanged receives each token_exchange request body, and
	// exchangedHeaders its headers.
	exchanged        []wireRequest
	exchangedHeaders []http.Header
	// onExchange, when set, runs during each token exchange.
	onExchange func()
	// rejectIDToken answers an exchange that presents the ID token with 401.
	rejectIDToken bool
}

func (d *dnfTest) exchanges() []wireRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]wireRequest(nil), d.exchanged...)
}

func (d *dnfTest) exchangeHeaders() []http.Header {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]http.Header(nil), d.exchangedHeaders...)
}

// asJob runs d as a CI/CD job on its GitLab host, with a one-hour timeout.
// The host gets the default host's stored token and CA, so a fallback to the
// stored credential still works and shows in the headers.
func (d *dnfTest) asJob(t *testing.T) {
	t.Helper()
	host := apiHost(t, d.gitlab)
	for _, key := range []string{"token", "api_protocol", "ca_cert"} {
		value, err := d.cfg.Get(glinstance.DefaultHostname, key)
		require.NoError(t, err)
		require.NoError(t, d.cfg.Set(host, key, value))
	}
	t.Setenv("CI_SERVER_URL", d.gitlab.URL)
	t.Setenv("CI_JOB_TIMEOUT", "3600")
}

// withBuildAttribution makes the exchange and the registry use a token that
// carries build attribution.
func (d *dnfTest) withBuildAttribution(t *testing.T) {
	t.Helper()
	d.token = tokenexchangetest.MakeJWTWithJob(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(d.expiresAt),
	})
	d.registry.Token = d.token
}

// newDNFTest serves a registry whose repository selects key A, and a GitLab
// host that exchanges its stored token for a 12-hour one. The GitLab host's
// ca_cert trusts the registry's test certificate, as a self-managed host's
// would trust its own CA.
func newDNFTest(t *testing.T) *dnfTest {
	t.Helper()
	clearAmbientTokens(t)
	clearJobEnv(t)

	d := &dnfTest{goos: "linux", host: testDNFHost(t), expiresAt: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC).Local()}
	d.token = tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(d.expiresAt),
	})
	d.registry = &rpmregistrytest.Registry{
		Token:    d.token,
		Settings: []map[string]any{rpmregistrytest.Selects(rpmregistrytest.KeyAFingerprint, nil)},
		KeyFile:  rpmregistrytest.KeyA(),
	}
	registry, repoURL := d.registry.Start(t)
	d.repoURL = repoURL

	gitlabSrv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body wireRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		d.mu.Lock()
		d.exchanged = append(d.exchanged, body)
		d.exchangedHeaders = append(d.exchangedHeaders, r.Header.Clone())
		onExchange := d.onExchange
		reject := d.rejectIDToken && r.Header.Get("Authorization") != ""
		d.mu.Unlock()
		if onExchange != nil {
			onExchange()
		}
		if reject {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"` + d.token + `"}`))
	})

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: registry.Certificate().Raw}), 0o600))
	d.cfg = config.NewFromString("---\nhosts:\n  " + glinstance.DefaultHostname + ":\n" +
		"    token: " + storedToken + "\n" +
		"    api_host: " + apiHost(t, gitlabSrv) + "\n" +
		"    api_protocol: http\n" +
		"    ca_cert: " + caFile + "\n")
	d.gitlab = gitlabSrv

	d.exec = d.rebuild(t)
	return d
}

// rebuild returns an exec that sees d.host as it is now, with opts.
func (d *dnfTest) rebuild(t *testing.T, opts ...cmdtest.FactoryOption) cmdtest.CmdExecFunc {
	t.Helper()
	return newDNFExec(t, d.goos, d.host, append([]cmdtest.FactoryOption{cmdtest.WithConfig(d.cfg)}, opts...)...)
}

func newDNFExec(t *testing.T, goos string, host dnfHost, opts ...cmdtest.FactoryOption) cmdtest.CmdExecFunc {
	t.Helper()
	return cmdtest.SetupCmdForTest(t, func(f cmdutils.Factory) *cobra.Command {
		return newCmd(f, goos, host, defaultAptHost())
	}, false, opts...)
}

func (d *dnfTest) repo(t *testing.T) dnfRepo {
	t.Helper()
	repo, err := artifactcentral.ParseRPMRepository(d.repoURL)
	require.NoError(t, err)
	return dnfRepo{repo: repo, host: d.host}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	return info.Mode().Perm()
}

func TestLogin_DNF_WritesKeyTokenAndRepoFiles(t *testing.T) {
	d := newDNFTest(t)
	repo := d.repo(t)

	out, err := d.exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	varName := repo.varName()

	assert.Equal(t, dnfManagedMarker+`
[rpm-internal]
name=rpm-internal
baseurl=`+d.repoURL+`
username=token
password=$`+varName+`
repo_gpgcheck=1
gpgcheck=0
gpgkey=file://`+filepath.Join(d.host.keysDir, "RPM-GPG-KEY-glab-rpm-internal")+`
metadata_expire=5m
skip_if_unavailable=1
enabled=1
`, readFile(t, filepath.Join(d.host.reposDir, "rpm-internal.repo")))
	assert.Equal(t, os.FileMode(0o644), fileMode(t, filepath.Join(d.host.reposDir, "rpm-internal.repo")))

	assert.Equal(t, d.token, readFile(t, filepath.Join(d.host.varsDir, varName)), "the variable file holds the bare token, with no newline")
	assert.Equal(t, os.FileMode(0o600), fileMode(t, filepath.Join(d.host.varsDir, varName)))

	assertKeyFile(t, filepath.Join(d.host.keysDir, "RPM-GPG-KEY-glab-rpm-internal"), rpmregistrytest.KeyAFingerprint)
	assert.Equal(t, os.FileMode(0o644), fileMode(t, filepath.Join(d.host.keysDir, "RPM-GPG-KEY-glab-rpm-internal")))

	exchanges := d.exchanges()
	require.Len(t, exchanges, 1)
	assert.Equal(t, int(artifactcentral.MaxDuration.Seconds()), exchanges[0].ExpiresIn)
	assert.Contains(t, out.OutBuf.String(), "Configured dnf repository rpm-internal in "+filepath.Join(d.host.reposDir, "rpm-internal.repo")+", trusting keys "+rpmregistrytest.KeyAFingerprint+". Token expires at "+d.expiresAt.Format(time.RFC3339)+".")
	assert.Contains(t, out.Stderr(), "This host is not running systemd, so no timer refreshes the token")
}

// assertKeyFile checks that the key file at path holds exactly the keys with
// fingerprints, in that order.
func assertKeyFile(t *testing.T, path string, fingerprints ...string) {
	t.Helper()
	keys, err := artifactcentral.CheckPublicKeys([]byte(readFile(t, path)), fingerprints)
	require.NoError(t, err)
	assert.Equal(t, fingerprints, keys.Fingerprints)
}

func TestLogin_DNF_VarNameMatchesTheUISnippet(t *testing.T) {
	t.Parallel()

	tests := []struct {
		registry string
		want     string
	}{
		{"https://ar.example.com/acme/rpm/r", "artoken_ar_example_com_acme"},
		{"https://AR.Example.com:8443/my-org/rpm/r", "artoken_ar_example_com_8443_my_org"},
		// The name is not one-to-one: both pairs share one token file.
		{"https://x.y/z/rpm/r", "artoken_x_y_z"},
		{"https://x/y-z/rpm/r", "artoken_x_y_z"},
	}
	for _, tc := range tests {
		repo, err := artifactcentral.ParseRPMRepository(tc.registry)
		require.NoError(t, err)
		assert.Equal(t, tc.want, dnfRepo{repo: repo}.varName(), tc.registry)
	}
}

func TestLogin_DNF_RotationTrustsBothKeys(t *testing.T) {
	d := newDNFTest(t)
	d.registry.Settings = []map[string]any{rpmregistrytest.Selects(rpmregistrytest.KeyBFingerprint, rpmregistrytest.KeyAFingerprint)}
	d.registry.KeyFile = append(rpmregistrytest.KeyB(), rpmregistrytest.KeyA()...)

	out, err := d.exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	assertKeyFile(t, filepath.Join(d.host.keysDir, "RPM-GPG-KEY-glab-rpm-internal"), rpmregistrytest.KeyBFingerprint, rpmregistrytest.KeyAFingerprint)
	assert.Contains(t, out.OutBuf.String(), "trusting keys "+rpmregistrytest.KeyBFingerprint+", "+rpmregistrytest.KeyAFingerprint+".")
}

func TestLogin_DNF_KeyMismatchWritesNothing(t *testing.T) {
	d := newDNFTest(t)
	d.registry.KeyFile = append(rpmregistrytest.KeyA(), rpmregistrytest.KeyB()...)

	_, err := d.exec("--dnf --registry " + d.repoURL)
	require.ErrorContains(t, err, "repomd.xml.key: the key file serves keys "+rpmregistrytest.KeyAFingerprint+", "+rpmregistrytest.KeyBFingerprint+", but the repository selects "+rpmregistrytest.KeyAFingerprint)

	entries, err := os.ReadDir(d.host.reposDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
	assert.NoDirExists(t, d.host.varsDir)
	assert.NoDirExists(t, d.host.keysDir)
}

func TestLogin_DNF_RewritesItsOwnRepoFile(t *testing.T) {
	d := newDNFTest(t)
	_, err := d.exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	_, err = d.exec("--dnf --registry " + d.repoURL + "/")

	require.NoError(t, err, "a trailing slash names the same repository")
	assert.Len(t, d.exchanges(), 2)
}

func TestLogin_DNF_RefusesARepoFileItDidNotWrite(t *testing.T) {
	d := newDNFTest(t)
	foreign := "[rpm-internal]\nbaseurl=https://mirror.example.com/rpm-internal\n"
	require.NoError(t, os.WriteFile(filepath.Join(d.host.reposDir, "rpm-internal.repo"), []byte(foreign), 0o644))

	_, err := d.exec("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "rpm-internal.repo already exists and glab did not write it")
	assert.Equal(t, foreign, readFile(t, filepath.Join(d.host.reposDir, "rpm-internal.repo")))
	assert.Empty(t, d.exchanges(), "refused before a token is minted")
}

func TestLogin_DNF_RefusesItsRepoFileForAnotherRegistry(t *testing.T) {
	d := newDNFTest(t)
	other, err := artifactcentral.ParseRPMRepository("https://other.example.com/acme/rpm/rpm-internal")
	require.NoError(t, err)
	theirs := dnfRepo{repo: other, host: d.host}.render()
	require.NoError(t, os.WriteFile(filepath.Join(d.host.reposDir, "rpm-internal.repo"), theirs, 0o644))

	_, err = d.exec("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "rpm-internal.repo configures a repository at another URL")
	assert.Equal(t, string(theirs), readFile(t, filepath.Join(d.host.reposDir, "rpm-internal.repo")))
	assert.Empty(t, d.exchanges())
}

func TestLogin_DNF_PreflightFailsBeforeTheExchange(t *testing.T) {
	tests := []struct {
		name  string
		alter func(*dnfTest)
		want  string
	}{
		{"not Linux", func(d *dnfTest) { d.goos = "darwin" }, "--dnf configures dnf on Linux only (this is darwin)"},
		{"not root", func(d *dnfTest) { d.host.geteuid = func() int { return 1000 } }, "must run as root"},
		{"no dnf", func(d *dnfTest) { d.host.reposDir = filepath.Join(d.host.reposDir, "missing") }, "is not a directory; is dnf installed?"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newDNFTest(t)
			tc.alter(d)
			exec := d.rebuild(t)

			_, err := exec("--dnf --registry " + d.repoURL)

			require.ErrorContains(t, err, tc.want)
			assert.Empty(t, d.exchanges())
		})
	}
}

// TestLogin_DNF_RefusesSkipTLSVerify pins that --dnf refuses before the
// exchange when the host skips TLS verification: the registry requests reuse
// that host's client, so a man-in-the-middle could supply the key and read the
// token.
func TestLogin_DNF_RefusesSkipTLSVerify(t *testing.T) {
	d := newDNFTest(t)
	require.NoError(t, d.cfg.Set(glinstance.DefaultHostname, "skip_tls_verify", "true"))
	exec := d.rebuild(t)

	_, err := exec("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "--dnf does not run with skip_tls_verify set for "+glinstance.DefaultHostname)
	assert.Empty(t, d.exchanges())
	assert.NoFileExists(t, d.repo(t).varFile())
}

func TestLogin_DNF_RegistryMustBeARepositoryURL(t *testing.T) {
	exec := newDNFExec(t, "linux", testDNFHost(t))

	_, err := exec("--dnf --registry https://ar.example.com/acme/npm/repo")

	require.ErrorContains(t, err, "invalid --registry: the path must be /<registry handle>/rpm/<repository>")
	assert.ErrorContains(t, err, "--dnf takes a repository URL, for example https://registry.example.com/my-handle/rpm/my-repository")
}

func TestLogin_DNF_WarnsThatDurationIsIgnored(t *testing.T) {
	d := newDNFTest(t)

	out, err := d.exec("--dnf --registry " + d.repoURL + " --duration 1h")
	require.NoError(t, err)

	assert.Contains(t, out.Stderr(), "--duration is ignored for --dnf logins: a token exchanged for the stored credential lasts 12h0m0s, and one exchanged in a CI/CD job lasts until the job's timeout, at most 12h0m0s.")
	exchanges := d.exchanges()
	require.Len(t, exchanges, 1)
	assert.Equal(t, int(artifactcentral.MaxDuration.Seconds()), exchanges[0].ExpiresIn)
}

// TestLogin_DNF_IgnoresTheEnvironmentToken pins that --dnf exchanges with the
// stored credential only, which is the one a refresh timer would have.
func TestLogin_DNF_IgnoresTheEnvironmentToken(t *testing.T) {
	host := testDNFHost(t)
	clearAmbientTokens(t)
	t.Setenv("GITLAB_TOKEN", "env-token")
	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	cfg := config.NewFromString("---\nhosts:\n  " + glinstance.DefaultHostname + ":\n    api_host: " + apiHost(t, srv) + "\n    api_protocol: http\n")
	exec := newDNFExec(t, "linux", host, cmdtest.WithConfig(cfg))

	_, err := exec("--dnf --registry https://ar.example.com/acme/rpm/rpm-internal")

	require.ErrorContains(t, err, "--dnf reads only the token stored in glab's configuration, unless the token comes from a CI/CD job's credentials")
	assert.ErrorContains(t, err, "GITLAB_TOKEN is set, but nothing is stored for "+glinstance.DefaultHostname+" and --dnf does not read it from the environment; run `sudo glab auth login --hostname "+glinstance.DefaultHostname+"` to store a token")
}

// TestLogin_DNF_FailedFallbackInAJobNamesTheJobCredentials pins that the error
// of a failed fallback to the stored credential does not claim --dnf reads
// nothing but the configuration file, which the help text says it does.
func TestLogin_DNF_FailedFallbackInAJobNamesTheJobCredentials(t *testing.T) {
	host := testDNFHost(t)
	clearAmbientTokens(t)
	clearJobEnv(t)
	t.Setenv("GITLAB_TOKEN", "env-token")
	t.Setenv("CI_SERVER_URL", "https://"+glinstance.DefaultHostname)
	t.Setenv(artifactcentral.TokenEnv, unusableEnvToken)
	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	cfg := config.NewFromString("---\nhosts:\n  " + glinstance.DefaultHostname + ":\n    api_host: " + apiHost(t, srv) + "\n    api_protocol: http\n")
	exec := newDNFExec(t, "linux", host, cmdtest.WithConfig(cfg))

	_, err := exec("--dnf --registry https://ar.example.com/acme/rpm/rpm-internal")

	require.ErrorContains(t, err, "unless the token comes from a CI/CD job's credentials")
	assert.ErrorContains(t, err, "and --dnf does not read it from the environment")
}

// TestLogin_DNF_FailedRefreshReadsOnlyTheStoredCredential pins that the
// refresh never reads a job's credentials, so its error says only the stored
// token is read.
func TestLogin_DNF_FailedRefreshReadsOnlyTheStoredCredential(t *testing.T) {
	d := newDNFTest(t)
	loginOnce(t, d)
	rejecting, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	require.NoError(t, d.cfg.Set(glinstance.DefaultHostname, "api_host", apiHost(t, rejecting)))
	require.NoError(t, d.cfg.Set(glinstance.DefaultHostname, "token", ""))
	t.Setenv("GITLAB_TOKEN", "env-token")

	_, err := d.exec("--dnf --refresh --registry " + d.repoURL)

	require.ErrorContains(t, err, "; --dnf reads only the token stored in glab's configuration: ")
	assert.ErrorContains(t, err, "and --dnf does not read the environment; run `sudo glab auth login")
}

func TestLogin_DNF_RegistryAPIFailureWritesNothing(t *testing.T) {
	d := newDNFTest(t)
	d.registry.Token = "a-token-the-registry-expects-instead"

	_, err := d.exec("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "401 Unauthorized")
	assert.NotContains(t, err.Error(), d.token)
	assert.NoDirExists(t, d.host.varsDir)
}

// TestLogin_DNF_RepoFileIsWrittenLast pins the write order: a .repo file that
// dnf reads before its token exists sends the literal "$artoken_..." as the
// password, and every dnf run fails until the next login.
func TestLogin_DNF_RepoFileIsWrittenLast(t *testing.T) {
	d := newDNFTest(t)
	repo := d.repo(t)
	require.NoError(t, os.MkdirAll(repo.varFile(), 0o755), "a directory where the token file goes makes its write fail")

	_, err := d.exec("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "writing "+repo.varFile())
	assert.FileExists(t, repo.keyFile())
	assert.NoFileExists(t, repo.repoFile())
}

func TestLogin_DNF_UnreadableRepoFileIsReportedAsItIs(t *testing.T) {
	d := newDNFTest(t)
	require.NoError(t, os.Mkdir(d.repo(t).repoFile(), 0o755))

	_, err := d.exec("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "is a directory")
	assert.Empty(t, d.exchanges())
}

// TestLogin_DNF_RepoFileWrittenMeanwhileIsKept pins the check repeated just
// before the .repo write: a file another tool writes after preflight, while
// the token is exchanged and the keys fetched, is not replaced.
func TestLogin_DNF_RepoFileWrittenMeanwhileIsKept(t *testing.T) {
	d := newDNFTest(t)
	repoFile := d.repo(t).repoFile()
	foreign := "[rpm-internal]\nbaseurl=https://mirror.example.com/rpm-internal\n"
	d.onExchange = func() { _ = os.WriteFile(repoFile, []byte(foreign), 0o644) }

	_, err := d.exec("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "rpm-internal.repo already exists and glab did not write it")
	assert.Equal(t, foreign, readFile(t, repoFile))
}
