//go:build !integration

package setup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/fallbacksync"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// Uninstall run without the CLAUDE_CONFIG_DIR that setup was run with names
// the hooks it leaves in that configuration, which keep running.
func TestRunUninstall_WarnsAboutHooksInTheJobsConfiguration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	configDir := filepath.Join(dir, "cc")
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)

	ios, _, _, stderr := cmdtest.TestIOStreams()
	setupExec := expectLinuxInstall(t, "/usr/bin/glab")
	require.NoError(t, runSetup(t.Context(), &options{io: ios, executor: setupExec, buildInfo: testBuild, goos: "linux", yes: true}))
	clearRecordedClaudeSettings(t)
	present, _, err := glabHooksIn(filepath.Join(configDir, "settings.json"))
	require.NoError(t, err)
	require.True(t, present)

	t.Setenv("CLAUDE_CONFIG_DIR", "")
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	expectNoSystemdShow(mExec)
	mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "disable", "--now", "glab-govern-audit-sync.timer"}, nil).Return(nil, nil)
	mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(nil, nil)
	stderr.Reset()
	require.NoError(t, runUninstall(t.Context(), &options{io: ios, executor: mExec, goos: "linux", yes: true, uninstall: true}))

	assert.Contains(t, stderr.String(), "warning: glab's hooks are also in ~/cc/settings.json, the configuration the fallback periodic sync job was set up for. This command removed the job but not those hooks.")
	assert.Contains(t, stderr.String(), "env CLAUDE_CONFIG_DIR="+claudehooks.QuoteArg(configDir)+" ")
}

// Uninstall asks systemd for the loaded job's environment, which covers a
// CLAUDE_CONFIG_DIR that a drop-in sets, such as one from systemctl --user
// edit, and not only the job's files.
func TestRunUninstall_WarnsAboutHooksInTheLoadedJobsConfiguration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	configDir := filepath.Join(dir, "cc")
	ios, _, _, stderr := cmdtest.TestIOStreams()

	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	require.NoError(t, runSetup(t.Context(), &options{io: ios, buildInfo: testBuild, goos: "linux", yes: true, noFallbackSync: true}))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	require.NoError(t, runSetup(t.Context(), &options{io: ios, executor: expectLinuxInstall(t, "/usr/bin/glab"), buildInfo: testBuild, goos: "linux", yes: true}))
	clearRecordedClaudeSettings(t)

	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	expectSystemdShow(mExec).Return([]byte("LoadState=loaded\nEnvironment=GLAB_CONFIG_DIR="+filepath.Join(dir, "glab")+" CLAUDE_CONFIG_DIR="+configDir+"\nEnvironmentFiles=\nUnsetEnvironment=\nPassEnvironment=\n"), nil)
	mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "disable", "--now", "glab-govern-audit-sync.timer"}, nil).Return(nil, nil)
	mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(nil, nil)
	stderr.Reset()
	require.NoError(t, runUninstall(t.Context(), &options{io: ios, executor: mExec, goos: "linux", yes: true, uninstall: true}))

	assert.Contains(t, stderr.String(), "warning: glab's hooks are also in ~/cc/settings.json, the configuration the fallback periodic sync job was set up for.")
}

// Setup without Claude Code accepts a relative CLAUDE_CONFIG_DIR, so the job
// must not be given it: Claude Code resolves it from each session's directory.
func TestRunSetup_JobGetsNoRelativeClaudeConfigDir(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(dir, "glab"))
	t.Chdir(dir)
	t.Setenv("CLAUDE_CONFIG_DIR", "cc")

	ios, _, _, _ := cmdtest.TestIOStreams()
	mExec := expectLinuxInstall(t, "/usr/bin/glab")
	require.NoError(t, runSetup(t.Context(), &options{io: ios, executor: mExec, buildInfo: testBuild, goos: "linux", yes: true, agents: []string{"codex"}, agentsChanged: true}))

	unit, err := os.ReadFile(filepath.Join(dir, ".config", "systemd", "user", "glab-govern-audit-sync.service"))
	require.NoError(t, err)
	assert.NotContains(t, string(unit), "CLAUDE_CONFIG_DIR")
}

// clearRecordedClaudeSettings simulates an install by an older glab, which
// did not record the settings files it wrote.
func clearRecordedClaudeSettings(t *testing.T) {
	t.Helper()
	setups, err := fallbacksync.ReadAgentSetups()
	require.NoError(t, err)
	setup := setups["claude-code"]
	setup.ClaudeSettings = nil
	setups["claude-code"] = setup
	require.NoError(t, fallbacksync.SetAgentSetups(setups))
}

// expectNoSystemdShow expects systemctl show once, and lets it fail, as it
// does without a user manager, so that glab reads the job's files.
func expectNoSystemdShow(mExec *cmdtest.MockExecutor) {
	expectSystemdShow(mExec).Return([]byte("Failed to connect to bus"), errors.New("exit status 1"))
}

func expectSystemdShow(mExec *cmdtest.MockExecutor) *cmdtest.MockExecutorExecWithCombinedOutputCall {
	return mExec.EXPECT().
		ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "show", "glab-govern-audit-sync.service", "--property=LoadState,Environment,EnvironmentFiles,UnsetEnvironment,PassEnvironment"}, nil)
}
