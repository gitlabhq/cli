//go:build !integration

package start

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/session"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// Not parallel: it sets the state-directory variable.
func TestStartPrintsFalseWhenItCannotStart(t *testing.T) {
	// A file where the state directory should be makes start fail before it
	// spawns the daemon.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	t.Setenv(session.StateDirEnv, filepath.Join(blocker, "state"))

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	require.Error(t, err)
	// The output is eval'd, so it must make the eval fail rather than be empty.
	assert.Equal(t, "false\n", out.OutBuf.String())
}

// Not parallel: it sets the scope variable.
func TestStartPrintsFalseForAnUnknownScope(t *testing.T) {
	t.Setenv(scopeEnv, "everything")

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	require.ErrorContains(t, err, scopeEnv)
	assert.Equal(t, "false\n", out.OutBuf.String())
}

func TestStartPrintsFalseForABadFlag(t *testing.T) {
	t.Parallel()
	for _, args := range []string{"--scope=jobs", "--no-such-flag"} {
		t.Run(args, func(t *testing.T) {
			t.Parallel()
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
			out, err := exec(args)

			require.Error(t, err)
			assert.Equal(t, "false\n", out.OutBuf.String())
		})
	}
}

// Not parallel: it sets the scope variable.
func TestStartScope(t *testing.T) {
	tests := []struct {
		name string
		env  string
		args []string
		want string
	}{
		{name: "default", want: scopePackageManagers},
		{name: "variable", env: scopeJob, want: scopeJob},
		{name: "flag", args: []string{"--scope=job"}, want: scopeJob},
		{name: "flag over variable", env: scopeJob, args: []string{"--scope", scopePackageManagers}, want: scopePackageManagers},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(scopeEnv, tt.env)
			o := &options{}
			cmd := &cobra.Command{}
			o.bindFlags(cmd)
			require.NoError(t, cmd.ParseFlags(tt.args))

			o.complete(cmd)
			assert.Equal(t, tt.want, o.scope)
		})
	}
}

func TestJobScopeGivesTheShellEveryVariableAndWritesNoWrappers(t *testing.T) {
	t.Parallel()
	ios, _, _, stderr := cmdtest.TestIOStreams()
	o := &options{io: ios, scope: scopeJob}
	stateDir := t.TempDir()
	env := []string{"HTTPS_PROXY=http://127.0.0.1:1", "SSL_CERT_FILE=/s/ca.pem", "PIP_PROXY=http://127.0.0.1:2"}

	got, err := o.applyScope(stateDir, env)

	require.NoError(t, err)
	assert.Equal(t, env, got)
	assert.NoDirExists(t, filepath.Join(stateDir, session.WrappersDir))
	assert.Empty(t, stderr.String())
}

func TestWrapManagersMovesTheGenericVariablesIntoWrappers(t *testing.T) {
	t.Parallel()
	ios, _, _, stderr := cmdtest.TestIOStreams()
	o := &options{io: ios, scope: scopePackageManagers}
	stateDir := t.TempDir()

	got, err := o.applyScope(stateDir, []string{
		"HTTPS_PROXY=http://127.0.0.1:1", "https_proxy=http://127.0.0.1:1", "SSL_CERT_FILE=/s/ca.pem",
		"REQUESTS_CA_BUNDLE=/s/ca.pem", "PIP_PROXY=http://127.0.0.1:2", "NO_PROXY=localhost",
	})

	require.NoError(t, err)
	dir := filepath.Join(stateDir, session.WrappersDir)
	assert.Equal(t, []string{"PIP_PROXY=http://127.0.0.1:2", "NO_PROXY=localhost", "PATH=" + dir + ":" + os.Getenv("PATH")}, got)
	script, err := os.ReadFile(filepath.Join(dir, "bundle"))
	require.NoError(t, err)
	assert.Contains(t, string(script), "export HTTPS_PROXY='http://127.0.0.1:1'")
	assert.Contains(t, stderr.String(), "--scope job")
}

// Not parallel: it sets the variables a previous start exported.
func TestStartAgainReusesTheLiveProxy(t *testing.T) {
	stateDir := t.TempDir()
	writeDaemonState(t, stateDir, os.Getpid())
	saved := []string{"HTTPS_PROXY=http://127.0.0.1:4321", "NODE_EXTRA_CA_CERTS=" + filepath.Join(stateDir, "bundle.pem"), session.StateDirEnv + "=" + stateDir}
	require.NoError(t, session.SaveExports(stateDir, session.Exports{Scope: scopeJob, Env: saved}))
	t.Setenv(session.StateDirEnv, stateDir)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:4321")
	t.Setenv(scopeEnv, "")

	for range 2 {
		run := cmdtest.SetupCmdForTest(t, NewCmd, false)
		out, err := run("")

		require.NoError(t, err)
		assert.Equal(t, session.ShellExports(saved), out.OutBuf.String())
	}
	addr, err := os.ReadFile(filepath.Join(stateDir, session.AddrFile))
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1:4321", string(addr), "start must not replace the running proxy")
}

// Not parallel: it sets the variables a previous start exported.
func TestStartAgainReusesTheLiveProxyThroughItsWrappers(t *testing.T) {
	stateDir := t.TempDir()
	writeDaemonState(t, stateDir, os.Getpid())
	wrappers := filepath.Join(stateDir, session.WrappersDir)
	saved := []string{"PIP_PROXY=http://127.0.0.1:4322", session.StateDirEnv + "=" + stateDir, "PATH=" + wrappers + string(os.PathListSeparator) + "/usr/bin"}
	require.NoError(t, session.SaveExports(stateDir, session.Exports{Scope: scopePackageManagers, Env: saved}))
	t.Setenv(session.StateDirEnv, stateDir)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv(scopeEnv, "")
	t.Setenv("PATH", "/job/bin"+string(os.PathListSeparator)+wrappers+string(os.PathListSeparator)+"/usr/bin")

	run := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := run("")

	require.NoError(t, err)
	assert.Equal(t, session.ShellExports(saved[:2]), out.OutBuf.String(), "the shell keeps the PATH it has, with the directories the job added")
}

// Not parallel: it sets the variables a previous start exported.
func TestStartAgainRefusesToChangeTheScope(t *testing.T) {
	stateDir := t.TempDir()
	writeDaemonState(t, stateDir, os.Getpid())
	saved := []string{"PIP_PROXY=http://127.0.0.1:4322", session.StateDirEnv + "=" + stateDir}
	require.NoError(t, session.SaveExports(stateDir, session.Exports{Scope: scopePackageManagers, Env: saved}))
	t.Setenv(session.StateDirEnv, stateDir)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("PATH", filepath.Join(stateDir, session.WrappersDir)+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, c := range []struct {
		args, envScope string
		refused        bool
	}{
		{args: "--scope job", refused: true},
		{envScope: scopeJob, refused: true},
		{args: "--scope package-managers"},
		{envScope: scopePackageManagers},
	} {
		t.Setenv(scopeEnv, c.envScope)
		run := cmdtest.SetupCmdForTest(t, NewCmd, false)
		out, err := run(c.args)

		if c.refused {
			require.ErrorContainsf(t, err, "--scope package-managers", "%+v", c)
			assert.Equalf(t, "false\n", out.OutBuf.String(), "%+v: the eval must fail rather than leave the job believing every process is routed", c)
			continue
		}
		require.NoErrorf(t, err, "%+v", c)
		assert.Equalf(t, session.ShellExports(saved), out.OutBuf.String(), "%+v", c)
	}
}

// Not parallel: it sets the variables a previous start exported.
func TestStartAgainFailsWhenTheEarlierProxyIsGone(t *testing.T) {
	stateDir := t.TempDir()
	exited := exec.Command(os.Args[0], "-test.run=^$")
	require.NoError(t, exited.Run())
	writeDaemonState(t, stateDir, exited.Process.Pid)
	t.Setenv(session.StateDirEnv, stateDir)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:4321")

	run := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := run("")

	require.Error(t, err)
	assert.Contains(t, err.Error(), stateDir)
	assert.Equal(t, "false\n", out.OutBuf.String())
}

func writeDaemonState(t *testing.T, dir string, pid int) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, session.AddrFile), []byte("127.0.0.1:4321"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, session.PIDFile), []byte(strconv.Itoa(pid)), 0o600))
}

func TestStartRejectsArguments(t *testing.T) {
	t.Parallel()
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("job")
	require.Error(t, err)
	// The output is eval'd, so it must make the eval fail rather than be empty.
	assert.Equal(t, "false\n", out.OutBuf.String())
}

func TestRoutingEnvPointsGroupsAtTheDaemonsListeners(t *testing.T) {
	t.Parallel()
	const def = "http://127.0.0.1:1000"
	stateDir := t.TempDir()
	without, _, err := routingEnv(stateDir, def, "/state/ca-bundle.pem", "", nil)
	require.NoError(t, err)
	assert.Contains(t, without, "PIP_PROXY="+def)

	require.NoError(t, os.WriteFile(filepath.Join(stateDir, session.ListenersFile), []byte(`{"pip":"127.0.0.1:1003"}`), 0o644))
	with, _, err := routingEnv(stateDir, def, "/state/ca-bundle.pem", "", nil)
	require.NoError(t, err)
	assert.Contains(t, with, "PIP_PROXY=http://127.0.0.1:1003")
	assert.Contains(t, with, "HTTPS_PROXY="+def)
	for _, e := range with {
		if k, _, _ := strings.Cut(e, "="); k != "PIP_PROXY" {
			assert.Contains(t, without, e, "only pip's variables move to its listener")
		}
	}
}

func bundleEnvIn(t *testing.T, config, stateDir string) ([]string, string) {
	t.Helper()
	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "Gemfile"), []byte("source 'https://rubygems.org'\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(project, "company-ca.pem"), []byte("-----BEGIN CERTIFICATE-----\ncompany\n-----END CERTIFICATE-----\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".bundle"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".bundle", "config"), []byte(config), 0o644))
	proxyCA := filepath.Join(t.TempDir(), "proxy-ca.pem")
	require.NoError(t, os.WriteFile(proxyCA, []byte("-----BEGIN CERTIFICATE-----\nproxy\n-----END CERTIFICATE-----\n"), 0o644))
	t.Setenv("BUNDLE_GEMFILE", "")
	t.Setenv("BUNDLE_APP_CONFIG", "")
	t.Chdir(t.TempDir())
	ios, _, _, errOut := cmdtest.TestIOStreams()
	env := (&options{io: ios}).bundleEnv(stateDir, project, proxyCA)
	return env, errOut.String()
}

const pinnedCAConfig = "---\nBUNDLE_SSL_CA_CERT: \"company-ca.pem\"\n"

func TestBundleEnvCopiesTheBundlerConfigOfTheProjectDir(t *testing.T) {
	stateDir := t.TempDir()

	env, stderr := bundleEnvIn(t, pinnedCAConfig, stateDir)

	require.Len(t, env, 1)
	appDir, ok := strings.CutPrefix(env[0], "BUNDLE_APP_CONFIG=")
	require.True(t, ok, "start must read the Bundler config of the project dir, not of the directory it runs in")
	assert.True(t, strings.HasPrefix(appDir, stateDir), "the copy lives in the state dir")
	assert.Contains(t, stderr, "every bundle command in this job now reads a copy")
}

func TestBundleEnvLeavesAConfigWithoutALocalCAAlone(t *testing.T) {
	env, stderr := bundleEnvIn(t, "---\nBUNDLE_PATH: \"vendor/bundle\"\n", t.TempDir())

	assert.Empty(t, env)
	assert.Empty(t, stderr)
}

func TestBundleEnvWarnsWhenTheCopyFails(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))

	env, stderr := bundleEnvIn(t, pinnedCAConfig, notADir)

	assert.Empty(t, env)
	assert.Contains(t, stderr, "Bundler's local BUNDLE_SSL_CA_CERT does not trust the proxy")
}

func TestPrintNoticesPutsTheDaemonsNoticesInTheJobLog(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	notices := "dependency firewall: npm traffic leaves through proxy.corp:3128\n" +
		"dependency firewall: could not read \x1b[31m.npmrc\x1b[0m:\tpermission denied\r\n"
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, session.NoticesFile), []byte(notices), 0o600))
	ios, _, _, stderr := cmdtest.TestIOStreams()

	require.NoError(t, printNotices(ios, stateDir))

	assert.Equal(t, "dependency firewall: npm traffic leaves through proxy.corp:3128\n"+
		"dependency firewall: could not read .npmrc: permission denied\n", stderr.String())
}
