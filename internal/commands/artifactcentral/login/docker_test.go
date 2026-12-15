//go:build !integration

package login

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

const testHostname = "gitlab.example.com"

// writeFakeGlab drops an executable file named "glab" (or "glab.exe" on
// Windows) into dir, so exec.LookPath("glab") succeeds against a PATH
// containing dir, without depending on a real glab build.
func writeFakeGlab(t *testing.T, dir string) {
	t.Helper()

	name := "glab"
	if runtime.GOOS == "windows" {
		name = "glab.exe"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755))
}

// setPath points PATH (and only PATH) at dirs, so exec.LookPath("glab")
// resolves exclusively against the fake binaries the test controls.
func setPath(t *testing.T, dirs ...string) {
	t.Helper()
	t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
}

// setHome points HOME (and USERPROFILE, for Windows parity) at dir.
func setHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	// dockercredhelper.ConfigDir prefers $DOCKER_CONFIG over HOME, so clear
	// it: an ambient value in the developer's shell would otherwise send
	// loginDocker's writes outside the sandbox this helper sets up.
	t.Setenv("DOCKER_CONFIG", "")
	// The same hazard for the other writers: each prefers its own variable
	// over the home directory, so a developer who has one set would have this
	// package's tests write into their real gradle.properties or .npmrc, and
	// fail. make test clears VISUAL, EDITOR, PAGER and GITLAB_TOKEN, not
	// these. The two tests that exercise an override set it after this helper
	// has run.
	t.Setenv("GRADLE_USER_HOME", "")
	t.Setenv("npm_config_userconfig", "")
	t.Setenv("NPM_CONFIG_USERCONFIG", "")
	t.Setenv("SBT_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("LOCALAPPDATA", "")
	t.Setenv("NETRC", "")
}

// failingConfig wraps a config.Config and makes reads of failKey return err,
// standing in for the failures a config read surfaces in production: a
// structurally broken host entry, or a keyring that is locked or denies
// access.
type failingConfig struct {
	config.Config
	failKey string
	err     error
}

func (c failingConfig) GetWithSource(hostname, key string, searchENVVars bool) (string, string, error) {
	if key == c.failKey {
		return "", "", c.err
	}
	return c.Config.GetWithSource(hostname, key, searchENVVars)
}

func (c failingConfig) Get(hostname, key string) (string, error) {
	if key == c.failKey {
		return "", c.err
	}
	return c.Config.Get(hostname, key)
}

// writeFailingConfig wraps a config.Config whose Write fails, standing in for
// an unwritable configuration file: a read-only directory, or a full disk.
type writeFailingConfig struct {
	config.Config
	err error
}

func (c writeFailingConfig) Write() error { return c.err }

func newFixtureConfig(t *testing.T) config.Config {
	t.Helper()
	return config.NewFromString(`
---
hosts:
  ` + testHostname + `:
    token: token1
`)
}

func readDockerConfig(t *testing.T, home string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".docker", "config.json"))
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(data, &parsed))
	return parsed
}

func TestLoginDocker_InstallsShim(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)

	shimPath := filepath.Join(binDir, "docker-credential-glab")
	info, statErr := os.Stat(shimPath)
	require.NoError(t, statErr)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	content, readErr := os.ReadFile(shimPath)
	require.NoError(t, readErr)
	assert.Equal(t, "#!/bin/sh -eu\nexec glab auth docker-helper \"$@\"\n", string(content))
}

// TestLoginDocker_WarnsWhenTheShimIsNotOnPath is the last-resort install:
// nothing on PATH is writable, so the shim lands where Docker cannot resolve
// it and the command has to say so.
func TestLoginDocker_WarnsWhenTheShimIsNotOnPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory modes not enforced on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses the directory mode this test relies on")
	}

	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	require.NoError(t, os.Chmod(binDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(binDir, 0o755) })

	home := t.TempDir()
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, errOut := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	require.NoError(t, loginDocker(ios, cfg, testHostname, "registry.example.com"))

	localBin := filepath.Join(home, ".local", "bin")
	assert.FileExists(t, filepath.Join(localBin, "docker-credential-glab"))
	assert.Contains(t, errOut.String(), localBin)
	assert.Contains(t, errOut.String(), "not on your PATH")
}

func TestLoginDocker_WritesCredHelpers(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)

	dockerCfg := readDockerConfig(t, home)
	credHelpers, ok := dockerCfg["credHelpers"].(map[string]any)
	require.True(t, ok, "credHelpers should be present in ~/.docker/config.json")
	assert.Equal(t, "glab", credHelpers["registry.example.com"])
}

func TestLoginDocker_WritesCredHelpersToDockerConfigEnv(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	dockerDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)
	t.Setenv("DOCKER_CONFIG", dockerDir)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)

	data, readErr := os.ReadFile(filepath.Join(dockerDir, "config.json"))
	require.NoError(t, readErr)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(data, &parsed))

	credHelpers, ok := parsed["credHelpers"].(map[string]any)
	require.True(t, ok, "credHelpers should be present in $DOCKER_CONFIG/config.json")
	assert.Equal(t, "glab", credHelpers["registry.example.com"])

	// $DOCKER_CONFIG wins outright: the HOME-derived path is where Docker
	// would not look, so writing there instead would fail silently.
	_, statErr := os.Stat(filepath.Join(home, ".docker", "config.json"))
	assert.True(t, os.IsNotExist(statErr), "~/.docker/config.json should not have been created")
}

func TestLoginDocker_RegistersArtifactRegistryDomain(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)

	domains, getErr := cfg.Get(testHostname, "artifact_central_domains")
	require.NoError(t, getErr)
	assert.Contains(t, domains, "registry.example.com")
}

func TestLoginDocker_GlabNotOnPath(t *testing.T) {
	emptyBinDir := t.TempDir()
	home := t.TempDir()
	setPath(t, emptyBinDir)
	setHome(t, home)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	preDomains, err := cfg.Get(testHostname, "artifact_central_domains")
	require.NoError(t, err)

	err = loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.Error(t, err)

	// Partial-failure guard: nothing should have been written.
	_, statErr := os.Stat(filepath.Join(home, ".docker", "config.json"))
	assert.True(t, os.IsNotExist(statErr), "docker config.json should not have been created")

	postDomains, err := cfg.Get(testHostname, "artifact_central_domains")
	require.NoError(t, err)
	assert.Equal(t, preDomains, postDomains)
}

func TestLoginDocker_RunningTwiceDoesNotDuplicateDomain(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	require.NoError(t, loginDocker(ios, cfg, testHostname, "registry.example.com"))
	require.NoError(t, loginDocker(ios, cfg, testHostname, "registry.example.com"))

	domains, err := cfg.Get(testHostname, "artifact_central_domains")
	require.NoError(t, err)

	count := 0
	for _, d := range config.ParseDomains(domains) {
		if d == "registry.example.com" {
			count++
		}
	}
	assert.Equal(t, 1, count, "registry.example.com should appear exactly once in %q", domains)
}

// TestLoginDocker_AlreadyRecordedDomainSkipsTheWrite pins that a re-login
// whose domain is already recorded writes nothing: the config write is skipped,
// not just the append. Rewriting the file from a snapshot taken before a
// concurrent login would drop the entry that login had added.
//
// The config's Write fails, so the test passes only if it was never called.
func TestLoginDocker_AlreadyRecordedDomainSkipsTheWrite(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := writeFailingConfig{
		Config: config.NewFromString(`
---
hosts:
  ` + testHostname + `:
    token: token1
    artifact_central_domains: registry.example.com
`),
		err: errors.New("disk is full"),
	}

	require.NoError(t, loginDocker(ios, cfg, testHostname, "registry.example.com"))
}

// TestLoginDocker_WarnsOnShadowedDockerLogin covers the credential `docker
// login` left in config.json. Docker consults credHelpers ahead of it, so it is
// now dead weight the user has to be told about, or they will keep believing
// that stored credential is what authenticates their pulls.
func TestLoginDocker_WarnsOnShadowedDockerLogin(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	dockerDir := filepath.Join(home, ".docker")
	require.NoError(t, os.MkdirAll(dockerDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dockerDir, "config.json"),
		[]byte(`{"auths":{"registry.example.com":{"auth":"dXNlcjpwYXNzd29yZA=="}}}`), 0o600))

	ios, _, _, errOut := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)
	assert.Contains(t, errOut.String(), "registry.example.com already had credentials from `docker login`")
	assert.Contains(t, errOut.String(), "docker logout registry.example.com")
}

func TestLoginDocker_NoShadowedLoginWarningWithoutStoredCredentials(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, errOut := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)
	assert.NotContains(t, errOut.String(), "already had credentials from `docker login`")
}

// TestLoginDocker_WarnsWhenAnotherHostResolvesTheRegistry covers a domain
// already recorded under an earlier host. artifact_central_domains is per-host,
// but the credential helper takes the first host that lists the domain, so this
// login would otherwise report success while `docker pull` keeps authenticating
// against the other host.
func TestLoginDocker_WarnsWhenAnotherHostResolvesTheRegistry(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, errOut := cmdtest.TestIOStreams()
	// cfg.Hosts() hoists gitlab.com to the front whatever the file's order, so
	// it is the host the credential helper resolves the domain through.
	cfg := config.NewFromString(`
---
hosts:
  ` + testHostname + `:
    token: token1
  ` + glinstance.DefaultHostname + `:
    token: token0
    artifact_central_domains: registry.example.com
`)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)
	assert.Contains(t, errOut.String(), "also listed in artifact_central_domains for "+glinstance.DefaultHostname)
	assert.Contains(t, errOut.String(), "docker pull authenticates against "+glinstance.DefaultHostname+", not "+testHostname)
}

// TestLoginDocker_NoCrossHostWarningWhenThisHostResolvesFirst is the case that
// must stay quiet: another host lists the domain too, but the host being
// configured comes first, so it is the one Docker resolves.
func TestLoginDocker_NoCrossHostWarningWhenThisHostResolvesFirst(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, errOut := cmdtest.TestIOStreams()
	cfg := config.NewFromString(`
---
hosts:
  ` + glinstance.DefaultHostname + `:
    token: token0
  ` + testHostname + `:
    token: token1
    artifact_central_domains: registry.example.com
`)

	err := loginDocker(ios, cfg, glinstance.DefaultHostname, "registry.example.com")
	require.NoError(t, err)
	assert.NotContains(t, errOut.String(), "also listed in artifact_central_domains")
}

func TestLoginDocker_RefusesToReplaceAnotherHelper(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	dockerDir := filepath.Join(home, ".docker")
	require.NoError(t, os.MkdirAll(dockerDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dockerDir, "config.json"),
		[]byte(`{"credHelpers":{"registry.example.com":"ecr-login"}}`), 0o600))

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ecr-login")

	dockerCfg := readDockerConfig(t, home)
	credHelpers, ok := dockerCfg["credHelpers"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "ecr-login", credHelpers["registry.example.com"], "the existing helper must survive the refusal")

	domains, getErr := cfg.Get(testHostname, "artifact_central_domains")
	require.NoError(t, getErr)
	assert.Empty(t, domains, "artifact_central_domains must not be written when the Docker write is refused")
}

// TestLoginDocker_DomainReadFailureNamesTheUnrecordedRegistry covers the read
// that sits between Register and the config write. It leaves exactly the state
// a failed write leaves, so it has to report it the same way.
func TestLoginDocker_DomainReadFailureNamesTheUnrecordedRegistry(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := failingConfig{
		Config:  newFixtureConfig(t),
		failKey: "artifact_central_domains",
		err:     errors.New("keyring is locked"),
	}

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "keyring is locked")
	assert.Contains(t, err.Error(), "docker pull fails against it until this command is rerun")
}

// TestLoginDocker_ConfigWriteFailureNamesTheUnrecordedRegistry covers the state
// left when the config write fails after credHelpers already points at glab:
// Docker calls the helper, which cannot resolve the registry. The error has to
// say so, since a bare write failure reads as if nothing had changed.
func TestLoginDocker_ConfigWriteFailureNamesTheUnrecordedRegistry(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, _ := cmdtest.TestIOStreams()
	cfg := writeFailingConfig{Config: newFixtureConfig(t), err: errors.New("disk is full")}

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disk is full")
	assert.Contains(t, err.Error(), "docker pull fails against it until this command is rerun")

	credHelpers, ok := readDockerConfig(t, home)["credHelpers"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "glab", credHelpers["registry.example.com"], "the error describes a credHelpers entry that is really there")
}

// TestLoginDocker_WarnsOnDualListedDomain covers the dual-listing the default
// `glab auth login` config creates: registry.gitlab.com in
// container_registry_domains, then registered here as an artifact registry.
// The warning has to say the container-registry fallback will not fire, since
// run only reaches loginDocker once the exchange has succeeded, and it has to
// lead with undoing this login rather than with dropping the
// container_registry_domains entry.
func TestLoginDocker_WarnsOnDualListedDomain(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, errOut := cmdtest.TestIOStreams()
	cfg := config.NewFromString(`
---
hosts:
  ` + testHostname + `:
    token: token1
    container_registry_domains: registry.example.com
`)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)

	warning := errOut.String()
	assert.Contains(t, warning, "also listed in container_registry_domains")
	assert.Contains(t, warning, "the fallback will not fire")

	undo := strings.Index(warning, "glab config set artifact_central_domains <remaining domains> --host "+testHostname)
	drop := strings.Index(warning, "glab config set container_registry_domains <remaining domains> --host "+testHostname)
	require.NotEqual(t, -1, undo, "the warning must offer undoing this login")
	require.NotEqual(t, -1, drop, "the warning must keep the container_registry_domains remedy")
	assert.Less(t, undo, drop, "the remedy for a container registry comes first: that is the case where docker pull just broke")
}

// TestLoginDocker_DualListedWarningNamesEachHost pins that the two remedies
// name the host each key is set on. container_registry_domains is read across
// every host, so the domain can be listed under one host while this login
// records it under another, and a single --host would send one of the two
// `glab config set` commands to the wrong file.
func TestLoginDocker_DualListedWarningNamesEachHost(t *testing.T) {
	const otherHostname = "gitlab.other.example.com"

	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, errOut := cmdtest.TestIOStreams()
	cfg := config.NewFromString(`
---
hosts:
  ` + testHostname + `:
    token: token1
  ` + otherHostname + `:
    token: token2
    container_registry_domains: registry.example.com
`)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)

	warning := errOut.String()
	assert.Contains(t, warning, "glab config set artifact_central_domains <remaining domains> --host "+testHostname)
	assert.Contains(t, warning, "glab config set container_registry_domains <remaining domains> --host "+otherHostname)
}

func TestLoginDocker_NoDualListedWarningWhenNotShared(t *testing.T) {
	binDir := t.TempDir()
	home := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	setHome(t, home)

	ios, _, _, errOut := cmdtest.TestIOStreams()
	cfg := newFixtureConfig(t)

	err := loginDocker(ios, cfg, testHostname, "registry.example.com")
	require.NoError(t, err)
	assert.NotContains(t, errOut.String(), "also listed in container_registry_domains")
}

// dockerEnv puts a fake glab on PATH and an empty home, and returns the
// directory the shim is installed into together with the configuration the
// command runs against.
func dockerEnv(t *testing.T, s *tokenexchangetest.JobServer) (string, config.Config) {
	t.Helper()

	binDir := t.TempDir()
	writeFakeGlab(t, binDir)
	setPath(t, binDir)
	home := t.TempDir()
	setHome(t, home)
	return binDir, newServerConfig(t, s.Server, s.Host, glinstance.DefaultHostname)
}

// dockerExec runs the command against cfg without newTestExec, which would
// blank the job variables the test has just set.
func dockerExec(t *testing.T, cfg config.Config) cmdtest.CmdExecFunc {
	t.Helper()

	return cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithConfig(cfg))
}

func jobTokenCacheDir(t *testing.T) string {
	t.Helper()

	dir, err := artifactcentral.DefaultTokenCacheDir()
	require.NoError(t, err)
	return dir
}

func cachedJobToken(t *testing.T, jobID string) (string, bool) {
	t.Helper()

	result, ok := artifactcentral.NewTokenCache(jobTokenCacheDir(t)).GetAttributed("registry.example.com", jobID, time.Now())
	if !ok {
		return "", false
	}
	return result.Token, true
}

func TestLogin_Docker_WithoutTheIDTokenDropsAnEarlierCachedToken(t *testing.T) {
	s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
	_, cfg := dockerEnv(t, s)
	t.Setenv("CI_JOB_ID", "42")
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)

	_, err := dockerExec(t, cfg)("--docker --registry registry.example.com")
	require.NoError(t, err)
	_, ok := cachedJobToken(t, "42")
	require.True(t, ok)

	t.Setenv(artifactcentral.IDTokenEnv, "")
	_, err = dockerExec(t, cfg)("--docker --registry registry.example.com")
	require.NoError(t, err)

	_, ok = cachedJobToken(t, "42")
	assert.False(t, ok)
}

func TestLogin_Docker_WithoutTheIDTokenKeepsAnotherJobsCachedToken(t *testing.T) {
	s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
	_, cfg := dockerEnv(t, s)
	t.Setenv("CI_JOB_ID", "42")
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	_, err := dockerExec(t, cfg)("--docker --registry registry.example.com")
	require.NoError(t, err)

	t.Setenv("CI_JOB_ID", "43")
	t.Setenv(artifactcentral.IDTokenEnv, "")
	_, err = dockerExec(t, cfg)("--docker --registry registry.example.com")
	require.NoError(t, err)

	_, ok := cachedJobToken(t, "42")
	assert.True(t, ok)
}

func TestLogin_Docker_PresentsIDTokenAndCachesTheToken(t *testing.T) {
	tests := []struct {
		name          string
		args          string
		jobTimeout    string
		wantExpiresIn int
	}{
		{name: "the job timeout is the default", jobTimeout: "3600", wantExpiresIn: 3600},
		{name: "no job timeout means the maximum", wantExpiresIn: int(artifactcentral.MaxDuration.Seconds())},
		{name: "an explicit duration wins", args: "--duration 30m", jobTimeout: "3600", wantExpiresIn: 1800},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			binDir, cfg := dockerEnv(t, s)
			t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_ID", "42")
			t.Setenv("CI_JOB_TIMEOUT", tc.jobTimeout)

			out, err := dockerExec(t, cfg)(strings.TrimSpace("--docker --registry registry.example.com " + tc.args))
			require.NoError(t, err)

			require.Len(t, s.Recorded(), 1)
			got := s.Recorded()[0]
			assert.Equal(t, "Bearer "+testIDToken, got.Header.Get("Authorization"))
			assert.Empty(t, got.Header.Get("Private-Token"))
			assert.Equal(t, tc.wantExpiresIn, got.Body.ExpiresIn)

			token, ok := cachedJobToken(t, "42")
			require.True(t, ok)
			assert.Equal(t, s.IDJWT, token)
			_, otherJob := cachedJobToken(t, "43")
			assert.False(t, otherJob)

			assert.FileExists(t, filepath.Join(binDir, "docker-credential-glab"))
			domains, err := cfg.Get(s.Host, "artifact_central_domains")
			require.NoError(t, err)
			assert.Contains(t, domains, "registry.example.com")
			assert.NotContains(t, out.ErrBuf.String(), "ignored")
			assert.NotContains(t, out.OutBuf.String(), s.IDJWT)
		})
	}
}

func TestLogin_Docker_WarnsWhenTheCachedTokenExpiresBeforeTheJobTimeout(t *testing.T) {
	tests := []struct {
		name       string
		args       string
		jobTimeout string
		wantWarn   bool
	}{
		{name: "an explicit duration shorter than the job timeout warns", args: "--duration 30m", jobTimeout: "3600", wantWarn: true},
		{name: "an explicit duration shorter than the maximum warns without a job timeout", args: "--duration 30m", wantWarn: true},
		{name: "no duration does not warn", jobTimeout: "3600"},
		{name: "a duration equal to the job timeout does not warn", args: "--duration 1h", jobTimeout: "3600"},
		{name: "a duration longer than the job timeout does not warn", args: "--duration 2h", jobTimeout: "3600"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			_, cfg := dockerEnv(t, s)
			t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_ID", "42")
			t.Setenv("CI_JOB_TIMEOUT", tc.jobTimeout)

			out, err := dockerExec(t, cfg)(strings.TrimSpace("--docker --registry registry.example.com " + tc.args))
			require.NoError(t, err)

			_, cached := cachedJobToken(t, "42")
			assert.True(t, cached)
			if !tc.wantWarn {
				assert.Empty(t, out.ErrBuf.String())
				return
			}
			assert.Contains(t, out.ErrBuf.String(), "expires after 30m0s, before this job's timeout")
			assert.Contains(t, out.ErrBuf.String(), "omit it so the token lasts as long as the job")
			assert.Equal(t, 1, strings.Count(out.ErrBuf.String(), "\n"))
		})
	}

	t.Run("a token that is not cached does not warn", func(t *testing.T) {
		s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
		s.IDJWT = tokenexchangetest.MakeJWTWithJob(t, jwt.RegisteredClaims{
			Issuer:    "https://gitlab.example.com",
			Subject:   "gid://gitlab/User/1",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(30 * time.Second)),
		})
		_, cfg := dockerEnv(t, s)
		t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
		t.Setenv("CI_JOB_ID", "42")
		t.Setenv("CI_JOB_TIMEOUT", "3600")

		out, err := dockerExec(t, cfg)("--docker --registry registry.example.com --duration 30m")
		require.NoError(t, err)

		_, cached := cachedJobToken(t, "42")
		assert.False(t, cached)
		assert.NotContains(t, out.ErrBuf.String(), "before this job's timeout")
	})
}

func TestLogin_Docker_DurationIsStillIgnoredWithoutTheIDTokenPath(t *testing.T) {
	s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
	_, cfg := dockerEnv(t, s)
	t.Setenv("CI_JOB_ID", "42")

	out, err := dockerExec(t, cfg)("--docker --registry registry.example.com --duration 30m")
	require.NoError(t, err)

	assert.Contains(t, out.ErrBuf.String(), "--duration is ignored")
	require.Len(t, s.Recorded(), 1)
	assert.Empty(t, s.Recorded()[0].Header.Get("Authorization"))
	assert.Equal(t, int(artifactcentral.MinDuration.Seconds()), s.Recorded()[0].Body.ExpiresIn)
	assert.NoDirExists(t, jobTokenCacheDir(t))
}

func TestLogin_Docker_DurationRange(t *testing.T) {
	t.Run("an out-of-range duration is rejected with an ID token", func(t *testing.T) {
		s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
		binDir, cfg := dockerEnv(t, s)
		t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
		t.Setenv("CI_JOB_ID", "42")

		out, err := dockerExec(t, cfg)("--docker --registry registry.example.com --duration 13h")

		var flagErr *cmdutils.FlagError
		require.ErrorAs(t, err, &flagErr)
		require.ErrorContains(t, err, "duration must be between")
		assert.Empty(t, s.Recorded())
		assert.NoFileExists(t, filepath.Join(binDir, "docker-credential-glab"))
		assert.Empty(t, out.OutBuf.String())
	})

	t.Run("a duration the cache would refuse is rejected with an ID token", func(t *testing.T) {
		for _, duration := range []string{"30s", artifactcentral.CacheReuseMargin.String(), (artifactcentral.CacheReuseMargin + 400*time.Millisecond).String()} {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			binDir, cfg := dockerEnv(t, s)
			t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_ID", "42")

			_, err := dockerExec(t, cfg)("--docker --registry registry.example.com --duration " + duration)

			var flagErr *cmdutils.FlagError
			require.ErrorAs(t, err, &flagErr, duration)
			require.ErrorContains(t, err, "for the token to be cached", duration)
			assert.Empty(t, s.Recorded(), duration)
			assert.NoFileExists(t, filepath.Join(binDir, "docker-credential-glab"), duration)
		}
	})

	t.Run("a duration that rounds above the cache margin is accepted with an ID token", func(t *testing.T) {
		s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
		_, cfg := dockerEnv(t, s)
		t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
		t.Setenv("CI_JOB_ID", "42")

		_, err := dockerExec(t, cfg)("--docker --registry registry.example.com --duration " + (artifactcentral.CacheReuseMargin + 600*time.Millisecond).String())
		require.NoError(t, err)

		require.Len(t, s.Recorded(), 1)
		assert.Equal(t, int(artifactcentral.CacheReuseMargin.Seconds())+1, s.Recorded()[0].Body.ExpiresIn)
	})

	t.Run("an in-range duration is accepted with an ID token", func(t *testing.T) {
		s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
		_, cfg := dockerEnv(t, s)
		t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
		t.Setenv("CI_JOB_ID", "42")

		_, err := dockerExec(t, cfg)("--docker --registry registry.example.com --duration 12h")
		require.NoError(t, err)

		require.Len(t, s.Recorded(), 1)
		assert.Equal(t, int(artifactcentral.MaxDuration.Seconds()), s.Recorded()[0].Body.ExpiresIn)
	})

	t.Run("the duration is still ignored without an ID token", func(t *testing.T) {
		s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
		_, cfg := dockerEnv(t, s)

		out, err := dockerExec(t, cfg)("--docker --registry registry.example.com --duration 13h")
		require.NoError(t, err)

		assert.Contains(t, out.ErrBuf.String(), "--duration is ignored")
		require.Len(t, s.Recorded(), 1)
		assert.Equal(t, int(artifactcentral.MinDuration.Seconds()), s.Recorded()[0].Body.ExpiresIn)
	})
}

func TestLogin_Docker_DurationIsReportedBeforeThePlatformCheck(t *testing.T) {
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	o := &options{
		supportedOS:     func() error { return errors.New(`operating system "windows" is not supported`) },
		registry:        "registry.example.com",
		docker:          true,
		duration:        13 * time.Hour,
		durationChanged: true,
	}

	err := o.validate()

	var flagErr *cmdutils.FlagError
	require.ErrorAs(t, err, &flagErr)
	require.ErrorContains(t, err, "duration must be between")
	assert.NotContains(t, err.Error(), "is not supported")
}

func TestLogin_Docker_FallsBackToJobToken(t *testing.T) {
	s := tokenexchangetest.NewJobServer(t, http.StatusUnauthorized, http.StatusCreated)
	binDir, cfg := dockerEnv(t, s)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	t.Setenv("CI_JOB_TOKEN", testJobToken)
	t.Setenv("CI_JOB_ID", "42")

	out, err := dockerExec(t, cfg)("--docker --registry registry.example.com")
	require.NoError(t, err)

	require.Len(t, s.Recorded(), 2)
	assert.Equal(t, testJobToken, s.Recorded()[1].Header.Get("Job-Token"))
	assert.FileExists(t, filepath.Join(binDir, "docker-credential-glab"))
	assert.Equal(t, 1, strings.Count(out.ErrBuf.String(), "ID token exchange failed"))
	assert.NotContains(t, out.ErrBuf.String(), testIDToken)
	assert.NotContains(t, out.ErrBuf.String(), testJobToken)

	token, ok := cachedJobToken(t, "42")
	require.True(t, ok)
	assert.Equal(t, s.PlainJWT, token, "the fallback token is cached too")
}

func TestLogin_Docker_EnvironmentTokenNeedsNoExchange(t *testing.T) {
	tests := []struct {
		name string
		args string
	}{
		{name: "without the flag"},
		{name: "with the flag", args: "--require-build-attribution"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			binDir, cfg := dockerEnv(t, s)
			t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_ID", "42")
			t.Setenv(artifactcentral.TokenEnv, tokenexchangetest.MakeJWTWithJob(t, jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}))

			out, err := dockerExec(t, cfg)(strings.TrimSpace("--docker --registry registry.example.com " + tc.args))
			require.NoError(t, err)

			assert.Empty(t, s.Recorded())
			assert.FileExists(t, filepath.Join(binDir, "docker-credential-glab"))
			assert.Empty(t, out.ErrBuf.String())
			assert.NoDirExists(t, jobTokenCacheDir(t), "the environment already carries the token")
		})
	}
}

func TestLogin_Docker_StrictSkipsAnUnattributedEnvironmentToken(t *testing.T) {
	s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
	binDir, cfg := dockerEnv(t, s)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	t.Setenv("CI_JOB_ID", "42")
	envToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))})
	t.Setenv(artifactcentral.TokenEnv, envToken)

	out, err := dockerExec(t, cfg)("--docker --registry registry.example.com --require-build-attribution")
	require.NoError(t, err)

	require.Len(t, s.Recorded(), 1)
	assert.Equal(t, "Bearer "+testIDToken, s.Recorded()[0].Header.Get("Authorization"))
	assert.Contains(t, out.ErrBuf.String(), artifactcentral.TokenEnv+" carries no build attribution")
	assert.FileExists(t, filepath.Join(binDir, "docker-credential-glab"))

	token, ok := cachedJobToken(t, "42")
	require.True(t, ok)
	assert.Equal(t, s.IDJWT, token)
	assert.NotEqual(t, envToken, token)
}

func TestLogin_Docker_TokenThatCannotBeCached(t *testing.T) {
	tests := []struct {
		name          string
		args          string
		env           map[string]string
		wantStrict    bool
		jobID         string
		blockCacheDir bool
		wantErr       string
	}{
		{name: "no CI_JOB_ID warns", wantErr: "CI_JOB_ID is not set"},
		{name: "no CI_JOB_ID fails when attribution is required by flag", args: "--require-build-attribution", wantStrict: true, wantErr: "CI_JOB_ID is not set"},
		{name: "no CI_JOB_ID fails when attribution is required by environment", env: map[string]string{artifactcentral.RequireBuildAttributionEnv: "true"}, wantStrict: true, wantErr: "CI_JOB_ID is not set"},
		{name: "an unwritable cache directory warns", jobID: "42", blockCacheDir: true},
		{name: "an unwritable cache directory fails when attribution is required by flag", args: "--require-build-attribution", wantStrict: true, jobID: "42", blockCacheDir: true, wantErr: "failed to cache the Artifact Central token"},
		{name: "an unwritable cache directory fails when attribution is required by environment", env: map[string]string{artifactcentral.RequireBuildAttributionEnv: "true"}, wantStrict: true, jobID: "42", blockCacheDir: true, wantErr: "failed to cache the Artifact Central token"},
		{name: "an explicit false in the environment warns", env: map[string]string{artifactcentral.RequireBuildAttributionEnv: "false"}, jobID: "42", blockCacheDir: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			binDir, cfg := dockerEnv(t, s)
			t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_ID", tc.jobID)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if tc.blockCacheDir {
				dir := jobTokenCacheDir(t)
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Dir(dir)), 0o700))
				require.NoError(t, os.WriteFile(filepath.Dir(dir), []byte("not a directory"), 0o600))
			}

			out, err := dockerExec(t, cfg)(strings.TrimSpace("--docker --registry registry.example.com " + tc.args))

			if tc.wantStrict {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.NoFileExists(t, filepath.Join(binDir, "docker-credential-glab"))
				domains, getErr := cfg.Get(s.Host, "artifact_central_domains")
				require.NoError(t, getErr)
				assert.Empty(t, domains)
				return
			}
			require.NoError(t, err)
			assert.Contains(t, out.ErrBuf.String(), "Not caching the token for the Docker credential helper")
			if tc.wantErr != "" {
				assert.Contains(t, out.ErrBuf.String(), tc.wantErr)
			}
			assert.Contains(t, out.ErrBuf.String(), "no build attribution")
			assert.NotContains(t, out.ErrBuf.String(), s.IDJWT)
			assert.FileExists(t, filepath.Join(binDir, "docker-credential-glab"))
		})
	}
}

func TestLogin_Docker_FailedInstallDeletesTheCachedToken(t *testing.T) {
	s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
	_, cfg := dockerEnv(t, s)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	t.Setenv("CI_JOB_ID", "42")
	blocker := filepath.Join(t.TempDir(), "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o600))
	t.Setenv("DOCKER_CONFIG", filepath.Join(blocker, "docker"))

	_, err := dockerExec(t, cfg)("--docker --registry registry.example.com")
	require.Error(t, err)

	require.Len(t, s.Recorded(), 1, "the token was minted before the install failed")
	_, ok := cachedJobToken(t, "42")
	assert.False(t, ok)
	entries, readErr := os.ReadDir(jobTokenCacheDir(t))
	require.NoError(t, readErr)
	assert.Empty(t, entries)
}

func TestLogin_Docker_Failures(t *testing.T) {
	idAndJob := map[string]string{artifactcentral.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken}

	tests := []struct {
		name         string
		args         string
		env          map[string]string
		idStatus     int
		jobStatus    int
		wantErr      string
		wantRequests int
	}{
		{name: "conflict on the ID token", env: idAndJob, idStatus: http.StatusConflict, jobStatus: http.StatusCreated, wantErr: "more than one Artifact Central organization", wantRequests: 1},
		{name: "conflict on the fallback", env: idAndJob, idStatus: http.StatusUnauthorized, jobStatus: http.StatusConflict, wantErr: "more than one Artifact Central organization", wantRequests: 2},
		{name: "strict by flag", args: "--require-build-attribution", env: idAndJob, idStatus: http.StatusUnauthorized, jobStatus: http.StatusCreated, wantErr: "build attribution is required", wantRequests: 1},
		{name: "strict by environment", env: map[string]string{artifactcentral.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken, artifactcentral.RequireBuildAttributionEnv: "true"}, idStatus: http.StatusUnauthorized, jobStatus: http.StatusCreated, wantErr: "build attribution is required", wantRequests: 1},
		{name: "invalid environment value", env: map[string]string{artifactcentral.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken, artifactcentral.RequireBuildAttributionEnv: "yes"}, idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: invalidRequireBuildAttribution("yes")},
		{name: "invalid environment value without an ID token", env: map[string]string{artifactcentral.RequireBuildAttributionEnv: "1"}, idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: invalidRequireBuildAttribution("1")},
		{name: "strict without an ID token", args: "--require-build-attribution", idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: artifactcentral.IDTokenEnv + " is not set"},
		{name: "fallback without CI_JOB_TOKEN", env: map[string]string{artifactcentral.IDTokenEnv: testIDToken}, idStatus: http.StatusUnauthorized, jobStatus: http.StatusCreated, wantErr: "CI_JOB_TOKEN is not set", wantRequests: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, tc.idStatus, tc.jobStatus)
			binDir, cfg := dockerEnv(t, s)
			t.Setenv("CI_JOB_ID", "42")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			out, err := dockerExec(t, cfg)(strings.TrimSpace("--docker --registry registry.example.com " + tc.args))
			require.Error(t, err)

			assert.Contains(t, err.Error(), "failed to get Artifact Central token")
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.NotContains(t, err.Error(), "docker pull would hit the same failure")
			assert.Len(t, s.Recorded(), tc.wantRequests)

			domains, getErr := cfg.Get(s.Host, "artifact_central_domains")
			require.NoError(t, getErr)
			assert.Empty(t, domains)
			assert.NoFileExists(t, filepath.Join(binDir, "docker-credential-glab"))
			assert.NoDirExists(t, jobTokenCacheDir(t))
			assert.NotContains(t, err.Error(), testIDToken)
			assert.NotContains(t, err.Error(), testJobToken)
			assert.NotContains(t, out.ErrBuf.String(), testIDToken)
			assert.NotContains(t, out.ErrBuf.String(), testJobToken)
		})
	}
}
