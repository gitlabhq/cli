//go:build !integration

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"git.sr.ht/~timofurrer/ugh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/fallbacksync"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func setUpClaudeConfig(t *testing.T, configDir string) string {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	ios, _, _, _ := cmdtest.TestIOStreams()
	require.NoError(t, runSetup(t.Context(), &options{io: ios, executor: expectNoLinuxJob(t), buildInfo: testBuild, goos: "linux", yes: true, noFallbackSync: true}))
	return filepath.Join(configDir, "settings.json")
}

func assertNoGlabHooks(t *testing.T, path string) {
	t.Helper()
	present, _ := claudehooks.AnyGlabHookPresent(readHooks(t, path))
	assert.False(t, present, path)
}

func TestRunUninstall_RemovesRecordedSettingsWithoutClaudeConfigDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	configDir := filepath.Join(dir, "claude-a")
	path := filepath.Join(configDir, "settings.json")
	hooks := map[string][]claudehooks.HookGroup{}
	claudehooks.AddHook(hooks, "Stop", "echo user-hook")
	hooksJSON, err := claudehooks.MarshalHooks(hooks)
	require.NoError(t, err)
	require.NoError(t, claudehooks.WriteSettings(path, map[string]json.RawMessage{"hooks": hooksJSON}))
	setUpClaudeConfig(t, configDir)

	t.Setenv("CLAUDE_CONFIG_DIR", "")
	ios, _, stdout, _ := cmdtest.TestIOStreams()
	require.NoError(t, runUninstall(t.Context(), &options{io: ios, executor: expectNoLinuxJob(t), goos: "linux", yes: true}))

	assertNoGlabHooks(t, path)
	assert.True(t, claudehooks.HookPresent(readHooks(t, path), "Stop", "echo user-hook"), "unrelated hooks are kept")
	assert.Contains(t, stdout.String(), "Hooks removed from ~/claude-a/settings.json")
	assert.NotContains(t, stdout.String(), "Nothing to uninstall")
}

func TestRunUninstall_RemovesEveryRecordedSettingsFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	a := setUpClaudeConfig(t, filepath.Join(dir, "claude-a"))
	b := setUpClaudeConfig(t, filepath.Join(dir, "claude-b"))

	ios, _, stdout, _ := cmdtest.TestIOStreams()
	require.NoError(t, runUninstall(t.Context(), &options{io: ios, executor: expectNoLinuxJob(t), goos: "linux", yes: true}))

	assertNoGlabHooks(t, a)
	assertNoGlabHooks(t, b)
	assert.Contains(t, stdout.String(), "Hooks removed from ~/claude-a/settings.json")
	assert.Contains(t, stdout.String(), "Hooks removed from ~/claude-b/settings.json")
}

func TestRunUninstall_PromptNamesEveryRecordedSettingsFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	a := setUpClaudeConfig(t, filepath.Join(dir, "claude-a"))
	b := setUpClaudeConfig(t, filepath.Join(dir, "claude-b"))
	aBefore, err := os.ReadFile(a)
	require.NoError(t, err)
	bBefore, err := os.ReadFile(b)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	console := ugh.New(t)
	console.Expect(ugh.Confirm("hooks from ~/claude-b/settings.json and ~/claude-a/settings.json")).Do(ugh.Reject)
	ios, cleanup := cmdtest.TestIOStreamsWithConsole(t, console)
	t.Cleanup(cleanup)
	require.NoError(t, runUninstall(ctx, &options{io: ios, executor: expectNoLinuxJob(t), goos: "linux", uninstall: true}))

	aAfter, err := os.ReadFile(a)
	require.NoError(t, err)
	bAfter, err := os.ReadFile(b)
	require.NoError(t, err)
	assert.Equal(t, string(aBefore), string(aAfter), "declining changes neither file")
	assert.Equal(t, string(bBefore), string(bAfter), "declining changes neither file")
}

func TestRunSetup_RecordsASettingsFileOnlyOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	configDir := filepath.Join(dir, "claude-a")
	path := setUpClaudeConfig(t, configDir)
	alias := filepath.Join(dir, "claude-alias")
	require.NoError(t, os.Symlink(configDir, alias))
	setUpClaudeConfig(t, alias)

	setups, err := fallbacksync.ReadAgentSetups()
	require.NoError(t, err)
	assert.Equal(t, []string{filepath.Clean(path)}, setups["claude-code"].ClaudeSettings)
}

func TestRunUninstall_CorruptRecordedSettingsDoesNotStopTheRest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	a := setUpClaudeConfig(t, filepath.Join(dir, "claude-a"))
	b := setUpClaudeConfig(t, filepath.Join(dir, "claude-b"))
	require.NoError(t, os.WriteFile(a, []byte("{not json"), 0o644))

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	console := ugh.New(t)
	var stderr bytes.Buffer
	console.Expect(ugh.Confirm("hooks from ~/claude-b/settings.json")).Do(func(r *ugh.Response) {
		assert.Contains(t, stderr.String(), "warning: could not read ~/claude-a/settings.json, so its hooks will not be removed", "the warning precedes the prompt")
		ugh.Affirm(r)
	})
	ios, cleanup := cmdtest.TestIOStreamsWithConsole(t, console)
	t.Cleanup(cleanup)
	ios.StdErr = &stderr
	err := runUninstall(ctx, &options{io: ios, executor: expectNoLinuxJob(t), goos: "linux", uninstall: true})

	require.ErrorContains(t, err, "fix ~/claude-a/settings.json and run")
	assertNoGlabHooks(t, b)
	assert.DirExists(t, gaig.StateDir(), "the records are kept for a retry")
	setups, readErr := fallbacksync.ReadAgentSetups()
	require.NoError(t, readErr)
	assert.Contains(t, setups["claude-code"].ClaudeSettings, a)
	assert.Contains(t, setups["claude-code"].ClaudeSettings, b, "cleaned paths need not be pruned")
}

func TestRunUninstall_SkipsDeletedRecordedSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	a := setUpClaudeConfig(t, filepath.Join(dir, "claude-a"))
	b := setUpClaudeConfig(t, filepath.Join(dir, "claude-b"))
	require.NoError(t, os.RemoveAll(filepath.Dir(a)))

	ios, _, _, stderr := cmdtest.TestIOStreams()
	require.NoError(t, runUninstall(t.Context(), &options{io: ios, executor: expectNoLinuxJob(t), goos: "linux", yes: true}))

	assert.NoDirExists(t, filepath.Dir(a))
	assertNoGlabHooks(t, b)
	assert.NotContains(t, stderr.String(), "could not read")
}

func TestRunUninstall_DoesNotWarnAboutRecordedJobSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	configDir := filepath.Join(dir, "cc")
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	ios, _, _, stderr := cmdtest.TestIOStreams()
	require.NoError(t, runSetup(t.Context(), &options{io: ios, executor: expectLinuxInstall(t, "/usr/bin/glab"), buildInfo: testBuild, goos: "linux", yes: true}))

	t.Setenv("CLAUDE_CONFIG_DIR", "")
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	expectNoSystemdShow(mExec)
	mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "disable", "--now", "glab-govern-audit-sync.timer"}, nil).Return(nil, nil)
	mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(nil, nil)
	stderr.Reset()
	require.NoError(t, runUninstall(t.Context(), &options{io: ios, executor: mExec, goos: "linux", yes: true, uninstall: true}))

	assertNoGlabHooks(t, filepath.Join(configDir, "settings.json"))
	assert.NotContains(t, stderr.String(), "glab's hooks are also in")
}

func TestRunUninstall_UnreadableAgentSetupsFailsAboutOtherSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	a := setUpClaudeConfig(t, filepath.Join(dir, "claude-a"))
	b := setUpClaudeConfig(t, filepath.Join(dir, "claude-b"))
	require.NoError(t, os.WriteFile(filepath.Join(gaig.StateDir(), "agent-setups.json"), []byte("{not json"), 0o600))

	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(b))
	ios, _, _, stderr := cmdtest.TestIOStreams()
	err := runUninstall(t.Context(), &options{io: ios, executor: expectNoLinuxJob(t), goos: "linux", yes: true})

	require.ErrorContains(t, err, "settings files other than ~/claude-b/settings.json may still send session data")
	require.ErrorContains(t, err, "with CLAUDE_CONFIG_DIR set to each configuration you used")
	assertNoGlabHooks(t, b)
	present, _ := claudehooks.AnyGlabHookPresent(readHooks(t, a))
	assert.True(t, present, "a file that was not recorded readably is not found")
	assert.Contains(t, stderr.String(), "could not read which Claude Code settings files setup wrote hooks to")
	assert.Contains(t, stderr.String(), "may stay installed")
	assert.NoDirExists(t, gaig.StateDir(), "the corrupt record is reset, as the setup error suggests")
}

func TestRunUninstall_UnreadableAgentSetupsAndSettingsFailsAboutOtherSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	a := setUpClaudeConfig(t, filepath.Join(dir, "claude-a"))
	b := filepath.Join(dir, "claude-b", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(b), 0o700))
	require.NoError(t, os.WriteFile(b, []byte("{not json"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(gaig.StateDir(), "agent-setups.json"), []byte("{not json"), 0o600))

	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(b))
	ios, _, _, stderr := cmdtest.TestIOStreams()
	err := runUninstall(t.Context(), &options{io: ios, executor: expectNoLinuxJob(t), goos: "linux", yes: true})

	require.ErrorContains(t, err, "fix ~/claude-b/settings.json and run")
	require.ErrorContains(t, err, "with CLAUDE_CONFIG_DIR set to each configuration you used")
	assert.Empty(t, stderr.String(), "uninstall stops before the warnings")
	present, _ := claudehooks.AnyGlabHookPresent(readHooks(t, a))
	assert.True(t, present, "a file that was not recorded readably is not found")
	assert.DirExists(t, gaig.StateDir(), "the records are kept for a retry")
}

func TestRunUninstall_FailedRemovalDoesNotStopTheRest(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory that can't be written")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	a := setUpClaudeConfig(t, filepath.Join(dir, "claude-a"))
	b := setUpClaudeConfig(t, filepath.Join(dir, "claude-b"))
	require.NoError(t, os.Chmod(filepath.Dir(a), 0o500))
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(a), 0o700) })
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(a))

	ios, _, stdout, _ := cmdtest.TestIOStreams()
	err := runUninstall(t.Context(), &options{io: ios, executor: expectNoLinuxJob(t), goos: "linux", yes: true})

	require.ErrorContains(t, err, "failed to remove agent session hooks: ~/claude-a/settings.json")
	assertNoGlabHooks(t, b)
	assert.Contains(t, stdout.String(), "Hooks removed from ~/claude-b/settings.json")
	present, _ := claudehooks.AnyGlabHookPresent(readHooks(t, a))
	assert.True(t, present, "the file that could not be written is unchanged")
	assert.DirExists(t, gaig.StateDir(), "the records are kept for a retry")
	setups, readErr := fallbacksync.ReadAgentSetups()
	require.NoError(t, readErr)
	assert.Contains(t, setups["claude-code"].ClaudeSettings, a)
}
