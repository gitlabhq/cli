//go:build !integration

package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/opencodeplugin"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func writeClaudeHooks(t *testing.T, home string, commands ...string) {
	t.Helper()
	hooks := map[string][]claudehooks.HookGroup{}
	for i, command := range commands {
		event := []string{"Stop", "SessionEnd"}[i%2]
		hooks[event] = append(hooks[event], claudehooks.HookGroup{Hooks: []claudehooks.HookEntry{{Type: "command", Command: command}}})
	}
	raw, err := json.Marshal(hooks)
	require.NoError(t, err)
	require.NoError(t, claudehooks.WriteSettings(filepath.Join(home, claudehooks.SettingsFile), map[string]json.RawMessage{"hooks": raw}))
}

func absoluteHooks(program string) []string {
	return []string{
		fmt.Sprintf("'%s' minder audit sync --silent >/dev/null 2>&1 &", program),
		fmt.Sprintf("'%s' minder audit sync --silent --complete >/dev/null 2>&1 &", program),
	}
}

func fakeGlab(t *testing.T, dir string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, "bin", "glab")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), perm))
	return path
}

func installOpenCodePlugin(t *testing.T) {
	t.Helper()
	path, err := opencodeplugin.Path()
	require.NoError(t, err)
	_, err = opencodeplugin.Install(path)
	require.NoError(t, err)
}

func expectHelp(mExec *cmdtest.MockExecutor, glab, output string, err error) {
	expectCommandHelp(mExec, glab, "minder", output, err)
}

func expectCommandHelp(mExec *cmdtest.MockExecutor, glab, command, output string, err error) {
	mExec.EXPECT().
		ExecWithIO(gomock.Any(), glab, []string{command, "--help"}, gomock.Any(), nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, _, _ []string, _ io.Reader, _, stderr io.Writer) error {
			_, _ = io.WriteString(stderr, output)
			return err
		})
}

func TestCheckHookPrograms(t *testing.T) {
	tests := map[string]struct {
		setup     func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string
		goos      string
		wantOK    bool
		wantWarn  bool
		wantMsg   string
		wantFix   string
		skipOnWin bool
	}{
		"nothing installed": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				return ""
			},
			wantOK:  true,
			wantMsg: "not installed; no hook, OpenCode plugin, or fallback sync job runs glab",
		},
		"OpenCode plugin on Windows": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				installOpenCodePlugin(t)
				return ""
			},
			goos:    "windows",
			wantOK:  true,
			wantMsg: "not installed; no hook, OpenCode plugin, or fallback sync job runs glab",
		},
		"missing program": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := filepath.Join(home, "gone", "glab")
				writeClaudeHooks(t, home, absoluteHooks(glab)...)
				return glab
			},
			wantMsg: "the Claude Code hooks run {glab}, which does not exist",
			wantFix: setupFix,
		},
		"program not executable": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o644)
				writeClaudeHooks(t, home, absoluteHooks(glab)...)
				return glab
			},
			wantMsg:   "the Claude Code hooks run {glab}, which is not executable",
			wantFix:   setupFix,
			skipOnWin: true,
		},
		"program without minder": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, absoluteHooks(glab)...)
				expectHelp(mExec, glab, "   ERROR\n\n  Unknown command \"minder\" for \"glab\".\n", errors.New("exit status 1"))
				return glab
			},
			wantMsg: "the Claude Code hooks run {glab}, which has no 'minder' command",
			wantFix: setupFix,
		},
		"program whose minder help fails": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, absoluteHooks(glab)...)
				expectHelp(mExec, glab, "", errors.New("exit status 2"))
				return glab
			},
			wantMsg: "the Claude Code hooks run {glab}, which could not run 'minder --help': exit status 2",
			wantFix: setupFix,
		},
		"good program": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, absoluteHooks(glab)...)
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				expectVersion(mExec, glab, testVersion, nil)
				return glab
			},
			wantOK:  true,
			wantMsg: "the Claude Code hooks run {glab}",
		},
		"program of another build": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, absoluteHooks(glab)...)
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				expectVersion(mExec, glab, "glab 1.120.0 (old1234)", nil)
				return glab
			},
			wantOK:   true,
			wantWarn: true,
			wantMsg:  fmt.Sprintf("the Claude Code hooks run {glab}, which reports %q, not %q like this glab", "glab 1.120.0 (old1234)", testVersion),
			wantFix:  setupFix,
		},
		"bare glab on PATH": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, claudehooks.StopHookCommand, claudehooks.SessionEndHookCommand)
				mExec.EXPECT().LookPath("glab").Return(glab, nil)
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				expectVersion(mExec, glab, testVersion, nil)
				return glab
			},
			wantOK:  true,
			wantMsg: "the Claude Code hooks run glab from PATH ({glab} in this shell, but the agent's PATH can differ)",
		},
		"bare glab not on PATH": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				writeClaudeHooks(t, home, claudehooks.StopHookCommand, claudehooks.SessionEndHookCommand)
				mExec.EXPECT().LookPath("glab").Return("", errors.New("executable file not found in $PATH"))
				return ""
			},
			wantMsg: "the Claude Code hooks run glab, but glab is not in this shell's PATH (the agent's PATH can differ)",
			wantFix: agentPathFix,
		},
		"hooks and plugin share a program": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, claudehooks.StopHookCommand, claudehooks.SessionEndHookCommand)
				installOpenCodePlugin(t)
				mExec.EXPECT().LookPath("glab").Return(glab, nil)
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				expectVersion(mExec, glab, testVersion, nil)
				return glab
			},
			wantOK:    true,
			wantMsg:   "the Claude Code hooks and the OpenCode plugin run glab from PATH ({glab} in this shell, but the agent's PATH can differ)",
			skipOnWin: true,
		},
		"fallback job": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				installTestJob(t, home, glab)
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				return glab
			},
			wantOK:  true,
			wantMsg: "the fallback sync job runs {glab}",
		},
		"hook that names glab under ~": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, "~/bin/glab minder audit sync --silent >/dev/null 2>&1 &")
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				expectVersion(mExec, glab, testVersion, nil)
				return glab
			},
			wantOK:  true,
			wantMsg: "the Claude Code hooks run {glab}",
		},
		"hook that names glab under $HOME": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, `"$HOME/bin/glab" minder audit sync --silent >/dev/null 2>&1 &`)
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				expectVersion(mExec, glab, testVersion, nil)
				return glab
			},
			wantOK:  true,
			wantMsg: "the Claude Code hooks run {glab}",
		},
		"hook whose glab the shell expands": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				writeClaudeHooks(t, home, "$GLAB_DIR/glab minder audit sync --silent >/dev/null 2>&1 &")
				return ""
			},
			wantOK:  true,
			wantMsg: "the Claude Code hooks run $GLAB_DIR/glab, which could not be checked because the shell expands it",
		},
		"hook that runs another tool": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				writeClaudeHooks(t, home, "othertool minder audit sync")
				return ""
			},
			wantOK:  true,
			wantMsg: "not installed; no hook, OpenCode plugin, or fallback sync job runs glab",
		},
		"bare hooks and a job that both need fixing": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				jobGlab := fakeGlab(t, filepath.Join(home, "job"), 0o755)
				writeClaudeHooks(t, home, claudehooks.StopHookCommand, claudehooks.SessionEndHookCommand)
				installTestJob(t, home, jobGlab)
				mExec.EXPECT().LookPath("glab").Return(glab, nil)
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				expectVersion(mExec, glab, "glab 1.120.0 (old1234)", nil)
				expectHelp(mExec, jobGlab, "Unknown command \"minder\" for \"glab\".", errors.New("exit status 1"))
				return glab
			},
			wantMsg:  fmt.Sprintf("the Claude Code hooks run glab from PATH ({glab} in this shell, but the agent's PATH can differ), which reports %q, not %q like this glab; the fallback sync job runs {job}, which has no 'minder' command", "glab 1.120.0 (old1234)", testVersion),
			wantWarn: true,
			wantFix:  agentPathFix + ". " + setupFix,
		},
		"fallback job with a missing program": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := filepath.Join(home, "gone", "glab")
				installTestJob(t, home, glab)
				return glab
			},
			wantOK:  true,
			wantMsg: "the fallback sync job runs {glab}",
		},
		"fallback job without minder": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				installTestJob(t, home, glab)
				expectHelp(mExec, glab, "Error: unknown command \"minder\" for \"glab\"", errors.New("exit status 1"))
				return glab
			},
			wantMsg: "the fallback sync job runs {glab}, which has no 'minder' command",
			wantFix: setupFix,
		},
		"hooks and job share a program": {
			setup: func(t *testing.T, home string, mExec *cmdtest.MockExecutor) string {
				t.Helper()
				glab := fakeGlab(t, home, 0o755)
				writeClaudeHooks(t, home, absoluteHooks(glab)...)
				installTestJob(t, home, glab)
				expectHelp(mExec, glab, "Usage: glab minder", nil)
				expectVersion(mExec, glab, testVersion, nil)
				return glab
			},
			wantOK:  true,
			wantMsg: "the Claude Code hooks and the fallback sync job run {glab}",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.skipOnWin && runtime.GOOS == "windows" {
				t.Skip("Windows has no executable bit, and no OpenCode plugin")
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("GLAB_CONFIG_DIR", filepath.Join(home, "glab"))
			mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
			glab := tc.setup(t, home, mExec)

			goos := tc.goos
			if goos == "" {
				goos = "linux"
			}

			result := checkHookPrograms(t.Context(), newProber(mExec), goos, testBuild)

			assert.Equal(t, "glab run by hooks", result.name)
			assert.Equal(t, tc.wantOK, result.ok)
			assert.Equal(t, tc.wantWarn, result.warn)
			want := strings.ReplaceAll(tc.wantMsg, "{job}", filepath.Join(home, "job", "bin", "glab"))
			assert.Equal(t, strings.ReplaceAll(want, "{glab}", glab), result.message)
			assert.Equal(t, tc.wantFix, result.fix)
		})
	}
}

func TestCheckHookPrograms_LegacyHooksProbeGovern(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(home, "glab"))
	glab := fakeGlab(t, home, 0o755)
	writeClaudeHooks(t, home, fmt.Sprintf("%s govern audit sync --silent >/dev/null 2>&1 &", glab))
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	expectCommandHelp(mExec, glab, "govern", "Usage: glab govern", nil)
	expectVersion(mExec, glab, testVersion, nil)

	result := checkHookPrograms(t.Context(), newProber(mExec), "linux", testBuild)

	assert.True(t, result.ok)
	assert.Equal(t, "the Claude Code hooks run "+glab, result.message)
}

func TestCheckHookPrograms_SharesVersionWithFallbackCheck(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(home, "glab"))
	glab := fakeGlab(t, home, 0o755)
	writeClaudeHooks(t, home, absoluteHooks(glab)...)
	installTestJob(t, home, glab)
	mExec := linuxJobState(t, true, "ExecMainStartTimestampMonotonic=1234\nExecMainStatus=0\n")
	expectVersion(mExec, glab, testVersion, nil)
	expectHelp(mExec, glab, "Usage: glab minder", nil)
	p := newProber(mExec)

	fallback := checkFallbackSync(t.Context(), p, "linux", testBuild, time.Now())
	hooks := checkHookPrograms(t.Context(), p, "linux", testBuild)

	assert.True(t, fallback.ok)
	assert.True(t, hooks.ok)
}

func TestRunDoctor_ShowsHookProgramWarning(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(home, "glab"))
	glab := fakeGlab(t, home, 0o755)
	writeClaudeHooks(t, home, absoluteHooks(glab)...)
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	expectHelp(mExec, glab, "Usage: glab minder", nil)
	expectVersion(mExec, glab, "glab 1.120.0 (old1234)", nil)
	ios, _, stdout, _ := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(ios)

	opts := &options{
		io:     ios,
		config: f.Config,
		apiClient: func(string) (*api.Client, error) {
			return nil, errors.New("not authenticated")
		},
		executor:  mExec,
		buildInfo: testBuild,
		hostname:  "gitlab.com",
	}
	_ = runDoctor(t.Context(), opts)

	assert.Contains(t, stdout.String(), fmt.Sprintf("! glab run by hooks: the Claude Code hooks run %s, which reports", glab))
	assert.Contains(t, stdout.String(), "   Fix: "+setupFix)
}

func TestPluginSpawnRe_MatchesEmbeddedPlugin(t *testing.T) {
	t.Parallel()

	match := pluginSpawnRe.FindSubmatch(opencodeplugin.Source)

	require.NotNil(t, match, "the plugin regex must find how glab's own OpenCode plugin starts glab")
	assert.Equal(t, `"glab"`, string(match[1]))
	assert.Equal(t, "minder", string(match[2]))
}

func TestCheckHookPrograms_ProbeTimesOut(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(home, "glab"))
	glab := fakeGlab(t, home, 0o755)
	writeClaudeHooks(t, home, absoluteHooks(glab)...)
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	mExec.EXPECT().
		ExecWithIO(gomock.Any(), glab, []string{"minder", "--help"}, gomock.Any(), nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ string, _, _ []string, _ io.Reader, _, _ io.Writer) error {
			<-ctx.Done()
			return ctx.Err()
		})
	p := newProber(mExec)
	p.timeout = 10 * time.Millisecond

	result := checkHookPrograms(t.Context(), p, "linux", testBuild)

	assert.False(t, result.ok)
	assert.Equal(t, fmt.Sprintf("the Claude Code hooks run %s, which did not finish 'minder --help' within 10ms", glab), result.message)
	assert.Equal(t, setupFix, result.fix)
}

func TestShellWords(t *testing.T) {
	t.Parallel()
	const home = "/home/me"
	tests := map[string]struct {
		command     string
		wantProgram string
		wantExpands bool
	}{
		"bare":                          {command: "glab minder audit sync", wantProgram: "glab"},
		"single quotes":                 {command: "'/opt/my tools/glab' minder audit sync", wantProgram: "/opt/my tools/glab"},
		"escaped space":                 {command: `/opt/my\ tools/glab minder audit sync`, wantProgram: "/opt/my tools/glab"},
		"Windows path in double quotes": {command: `"C:\Program Files\glab\glab.exe" minder audit sync`, wantProgram: `C:\Program Files\glab\glab.exe`},
		"tilde":                         {command: "~/bin/glab minder audit sync", wantProgram: "/home/me/bin/glab"},
		"$HOME":                         {command: "$HOME/bin/glab minder audit sync", wantProgram: "/home/me/bin/glab"},
		"${HOME} in double quotes":      {command: `"${HOME}/bin/glab" minder audit sync`, wantProgram: "/home/me/bin/glab"},
		"another variable":              {command: "$HOMEBREW_PREFIX/bin/glab minder audit sync", wantProgram: "$HOMEBREW_PREFIX/bin/glab", wantExpands: true},
		"command substitution":          {command: "`which glab` minder audit sync", wantProgram: "`which glab`", wantExpands: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			words, err := shellWords(tc.command, home, 4)

			require.NoError(t, err)
			require.Len(t, words, 4)
			if tc.wantExpands {
				assert.Equal(t, tc.wantProgram, words[0].raw)
			} else {
				assert.Equal(t, tc.wantProgram, words[0].text)
			}
			assert.Equal(t, tc.wantExpands, words[0].expands)
			assert.Equal(t, "minder", words[1].text)
			assert.Equal(t, "sync", words[3].text)
		})
	}
}

func TestShellWords_UnterminatedQuote(t *testing.T) {
	t.Parallel()

	_, err := shellWords(`"/opt/glab minder audit sync`, "/home/me", 4)

	assert.ErrorIs(t, err, errUnterminatedQuote)
}

func TestIsGlab(t *testing.T) {
	t.Parallel()

	assert.True(t, isGlab("/usr/local/bin/glab", "linux"))
	assert.True(t, isGlab(`C:\Tools\GLAB.EXE`, "windows"))
	assert.False(t, isGlab("/usr/local/bin/GLAB", "linux"))
	assert.False(t, isGlab("/usr/local/bin/othertool", "linux"))
}

func TestCheckHookPrograms_ProbeCancelled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(home, "glab"))
	glab := fakeGlab(t, home, 0o755)
	writeClaudeHooks(t, home, absoluteHooks(glab)...)
	ctx, cancel := context.WithCancel(t.Context())
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	mExec.EXPECT().
		ExecWithIO(gomock.Any(), glab, []string{"minder", "--help"}, gomock.Any(), nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ string, _, _ []string, _ io.Reader, _, _ io.Writer) error {
			cancel()
			return ctx.Err()
		})

	result := checkHookPrograms(ctx, newProber(mExec), "linux", testBuild)

	assert.False(t, result.ok)
	assert.Equal(t, fmt.Sprintf("the Claude Code hooks run %s, which could not be checked: context canceled", glab), result.message)
}

func TestReport_Footer(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		checks  []checkResult
		want    string
		wantErr bool
	}{
		"all passed":    {checks: []checkResult{{name: "a", ok: true, message: "fine"}}, want: "All checks passed.\n"},
		"with warnings": {checks: []checkResult{{name: "a", ok: true, warn: true, message: "old", fix: "update"}}, want: "All checks passed, with warnings above.\n"},
		"failed":        {checks: []checkResult{{name: "a", message: "broken"}}, want: "Some checks failed.", wantErr: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ios, _, stdout, _ := cmdtest.TestIOStreams()

			err := report(ios, tc.checks)

			assert.Equal(t, tc.wantErr, err != nil)
			assert.Contains(t, stdout.String(), tc.want)
		})
	}
}
