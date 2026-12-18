//go:build !integration

package end

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/agentsession"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// record writes the session file for this process's parent, as the
// SessionStart hook does.
func record(t *testing.T, sessionID string) string {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the process table can't be read here")
	}
	require.NoError(t, agentsession.RecordSessionStart(gaig.StateDir(), agentsession.HookInput{SessionID: sessionID}, time.Now()))
	files, err := filepath.Glob(filepath.Join(gaig.StateDir(), "claude-sessions", "*.json"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	return files[0]
}

func TestEnd_RemovesTheEndingSession(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	path := record(t, "sess-1")
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithStdin(`{"session_id":"sess-1","reason":"prompt_input_exit"}`))

	out, err := exec("")
	require.NoError(t, err)
	assert.Empty(t, out.OutBuf.String())
	assert.NoFileExists(t, path)
}

func TestEnd_KeepsTheNewSessionAfterClear(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	record(t, "sess-1")
	path := record(t, "sess-2")
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithStdin(`{"session_id":"sess-1","reason":"clear"}`))

	_, err := exec("")
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"session_id":"sess-2"`)
}

func TestEnd_BadInputStillSucceeds(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	path := record(t, "sess-1")
	for _, stdin := range []string{`{`, ``, `{"session_id":"../x"}`} {
		exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithStdin(stdin))
		out, err := exec("")
		require.NoError(t, err, stdin)
		assert.Empty(t, out.OutBuf.String())
	}
	assert.FileExists(t, path)
}

func TestEnd_HiddenAndExcluded(t *testing.T) {
	cmd := NewCmd(cmdtest.NewTestFactory(nil))
	assert.True(t, cmd.Hidden)
	assert.Equal(t, "true", cmd.Annotations[mcpannotations.Exclude])
}
