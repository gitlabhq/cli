//go:build !integration

package session

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Not parallel: it clears the state-directory variable.
func TestNewStateDirIsPrivateAndPerRun(t *testing.T) {
	t.Setenv(StateDirEnv, "")
	a, err := NewStateDir()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(a) })
	b, err := NewStateDir()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(b) })

	assert.NotEqual(t, a, b, "concurrent runs must not share a state directory")
	fi, err := os.Stat(a)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), fi.Mode().Perm(), "other users may pass through, but not list or write")
}

// Not parallel: it sets the state-directory variable.
func TestNewStateDirHonorsAPinnedDir(t *testing.T) {
	pinned := filepath.Join(t.TempDir(), "state")
	t.Setenv(StateDirEnv, pinned)
	got, err := NewStateDir()
	require.NoError(t, err)
	assert.Equal(t, pinned, got)
	fi, err := os.Stat(pinned)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), fi.Mode().Perm(), "other users may pass through, but not list or write")
}

// Not parallel: it sets the state-directory variable.
func TestNewStateDirLetsOthersTraverseAnExistingPinnedDir(t *testing.T) {
	pinned := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(pinned, 0o700))
	require.NoError(t, os.Chmod(pinned, 0o700))
	t.Setenv(StateDirEnv, pinned)

	_, err := NewStateDir()

	require.NoError(t, err)
	fi, err := os.Stat(pinned)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), fi.Mode().Perm())
}

// Not parallel: it changes directory and sets the state-directory variable.
func TestNewStateDirMakesARelativePinnedDirAbsolute(t *testing.T) {
	wd := t.TempDir()
	t.Chdir(wd)
	t.Setenv(StateDirEnv, filepath.Join(".gitlab", "df", "state"))

	got, err := NewStateDir()

	require.NoError(t, err)
	want, err := filepath.Abs(filepath.Join(".gitlab", "df", "state"))
	require.NoError(t, err)
	assert.Equal(t, want, got, "the wrappers on PATH must still be found after the job changes directory")
	assert.DirExists(t, got)
}
