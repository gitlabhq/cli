//go:build !integration

package start

import (
	"os"
	"path/filepath"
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
