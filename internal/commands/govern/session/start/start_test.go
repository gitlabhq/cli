//go:build !integration

package start

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func sessionFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "gaig", "claude-sessions", "*.json"))
	require.NoError(t, err)
	return matches
}

func TestStart_RecordsTheSession(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", dir)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "inherited-session")
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the process table can't be read here")
	}
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false,
		cmdtest.WithStdin(`{"session_id":"sess-1","source":"startup","cwd":"/work","transcript_path":"/t.jsonl","hook_event_name":"SessionStart"}`))

	out, err := exec("")
	require.NoError(t, err)
	assert.Empty(t, out.OutBuf.String(), "SessionStart output would be added to the model's context")
	assert.Empty(t, out.ErrBuf.String())

	files := sessionFiles(t, dir)
	require.Len(t, files, 1)
	data, err := os.ReadFile(files[0])
	require.NoError(t, err)
	assert.Contains(t, string(data), `"session_id":"sess-1"`, "stdin wins over CLAUDE_CODE_SESSION_ID")
	assert.Contains(t, string(data), `"source":"startup"`)
}

func TestStart_BadInputStillSucceeds(t *testing.T) {
	for name, stdin := range map[string]string{
		"malformed":       `{"session_id":`,
		"empty":           ``,
		"path session ID": `{"session_id":"../../x","cwd":"/work"}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("GLAB_CONFIG_DIR", dir)
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithStdin(stdin))

			out, err := exec("")
			require.NoError(t, err)
			assert.Empty(t, out.OutBuf.String())
			assert.Empty(t, sessionFiles(t, dir))
		})
	}
}

func TestStart_HiddenAndExcluded(t *testing.T) {
	cmd := NewCmd(cmdtest.NewTestFactory(nil))
	assert.True(t, cmd.Hidden)
	assert.Equal(t, "true", cmd.Annotations[mcpannotations.Exclude])
}
