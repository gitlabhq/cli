//go:build !integration

package dfcmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func pipSpec() ProxySpec {
	return ProxySpec{
		Manager: pm.Pip,
		Use:     "pip <pip args>",
		Short:   "Run pip through the GitLab Dependency Firewall.",
		Entrypoints: []Entrypoint{
			{Name: "pip3", Manager: pm.Pip3},
			{Name: "python", Manager: func() pm.PackageManager { return pm.PythonPip("python") }},
		},
	}
}

// runPip mounts the pip command under a root, as in the binary, so the name
// the user typed reaches cobra's CalledAs.
func runPip(t *testing.T, cli string) (*fakeExecutor, error) {
	t.Helper()
	t.Chdir(t.TempDir())
	fe := &fakeExecutor{}
	run := cmdtest.SetupCmdForTest(
		t,
		func(f cmdutils.Factory) *cobra.Command {
			root := &cobra.Command{Use: "glab", SilenceErrors: true, SilenceUsage: true}
			root.AddCommand(NewProxyCmd(f, pipSpec()))
			return root
		},
		false,
		cmdtest.WithExecutor(fe),
		cmdtest.WithBaseRepo("g", "p", "gitlab.com"),
		cmdtest.WithGitLabClient(newPolicyClient(t)),
	)
	_, err := run(cli)
	return fe, err
}

func TestTheCommandNameRunsItsOwnBinary(t *testing.T) {
	fe, err := runPip(t, "pip install six")

	require.NoError(t, err)
	assert.Equal(t, "/usr/bin/pip", fe.gotName)
	assert.Equal(t, []string{"install", "six"}, fe.gotArgs)
}

func TestAnEntrypointRunsTheBinaryTheUserNamed(t *testing.T) {
	fe, err := runPip(t, "pip3 install six")

	require.NoError(t, err)
	assert.Equal(t, "/usr/bin/pip3", fe.gotName)
	assert.Equal(t, []string{"install", "six"}, fe.gotArgs)
}

func TestPythonRunsPipAsAModule(t *testing.T) {
	fe, err := runPip(t, "python -m pip install --proxy http://corp:3128 six")

	require.NoError(t, err)
	assert.Equal(t, "/usr/bin/python", fe.gotName)
	assert.Equal(t, []string{"-m", "pip", "install", "six"}, fe.gotArgs)
}

func TestPythonForwardsPipsHelp(t *testing.T) {
	fe, err := runPip(t, "python -m pip --help")

	require.NoError(t, err)
	assert.Equal(t, []string{"-m", "pip", "--help"}, fe.gotArgs)
}

func TestPythonRunsNothingButPip(t *testing.T) {
	for _, cli := range []string{"python", "python -c 1", "python -m venv .venv", "python -m"} {
		t.Run(cli, func(t *testing.T) {
			fe, err := runPip(t, cli)

			require.Error(t, err)
			assert.Contains(t, err.Error(), `"python -m pip"`)
			assert.Empty(t, fe.gotName, "nothing may run")
		})
	}
}
