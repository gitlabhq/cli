//go:build !integration

package pm

import (
	"context"
	"io"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/cilog"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestPip3AndPythonPipTakeOutTheProxyOption(t *testing.T) {
	t.Parallel()
	args := []string{"install", "--proxy", "http://corp:3128", "six"}
	for _, manager := range []PackageManager{Pip3(), PythonPip("python3")} {
		rewriter, ok := manager.(argsRewriter)
		require.True(t, ok)
		assert.Equal(t, []string{"install", "six"}, rewriter.rewriteArgs(args, "http://127.0.0.1:1", "/tmp/ca.pem"), manager.Binary())
	}
}

func TestPipFamilyKeepsPipsName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "pip", Pip3().Name())
	assert.Equal(t, "pip3", Pip3().Binary())
	assert.Equal(t, "pip", PythonPip("python3").Name())
	assert.Equal(t, "python3", PythonPip("python3").Binary())
	assert.Equal(t, []string{"-m", "pip"}, CommandPrefix(PythonPip("python3")))
	assert.Nil(t, CommandPrefix(Pip3()))
	assert.Nil(t, CommandPrefix(Pip()))
}

type recordingExecutor struct {
	name string
	args []string
}

func (*recordingExecutor) LookPath(file string) (string, error) { return "/bin/" + file, nil }

func (e *recordingExecutor) ExecWithIO(_ context.Context, name string, args, _ []string, _ io.Reader, _, _ io.Writer) error {
	e.name, e.args = name, args
	return nil
}

func TestRunPythonPipExecsWithTheModulePrefix(t *testing.T) {
	t.Setenv("GITLAB_CI", "") // honor fake mode even when the suite runs in CI
	t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
	isolateUserConfig(t, t.TempDir())
	clearProxyEnv(t)
	dir := t.TempDir()
	exec := &recordingExecutor{}

	ios, _, _, _ := cmdtest.TestIOStreams()
	err := Run(t.Context(), PythonPip("python3"), RunOptions{
		IO:        ios,
		Executor:  exec,
		BaseDir:   dir,
		ProjectID: "group/proj",
		Args:      []string{"install", "--proxy", "http://corp:3128", "six"},
	})

	require.NoError(t, err)
	assert.Equal(t, "/bin/python3", exec.name)
	assert.Equal(t, []string{"-m", "pip", "install", "six"}, exec.args)
	log, err := cilog.Load(dir)
	require.NoError(t, err)
	assert.Equal(t, "pip install six", log.Session.Command)
}

func TestPipFamilyReadsTheVirtualenvSiteFile(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pip's user config lives under %APPDATA% on Windows")
	}
	for _, manager := range []PackageManager{Pip3(), PythonPip("python3")} {
		runConfigCases(t, manager, []configCase{{
			name: "the virtualenv holding " + manager.Binary(),
			files: map[string]string{
				"venv/bin/" + manager.Binary(): "",
				"venv/pyvenv.cfg":              "home = /usr/bin\n",
				"venv/pip.conf":                "[global]\nproxy = http://site:5\n",
			},
			env:    []string{"PATH=$ROOT/venv/bin"},
			args:   []string{"install", "six"},
			want:   upstreamProxy{Source: "$ROOT/venv/pip.conf (global.proxy)", URL: "http://site:5"},
			wantOK: true,
		}})
	}
}
