//go:build !integration

package agentsession

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on Windows")
	}

	t.Run("a rewrite tightens a file readable by others", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "f.json")
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o644))
		require.NoError(t, writePrivateFile(path, []byte(`{"v":1}`)))
		info, err := os.Lstat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	})

	t.Run("an existing directory is tightened", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "claude-sessions")
		require.NoError(t, os.Mkdir(dir, 0o755))
		require.NoError(t, ensurePrivateDir(dir))
		info, err := os.Lstat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	})

	t.Run("private directories and files", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o700))
		assert.True(t, isPrivateDir(dir))
		require.NoError(t, os.Chmod(dir, 0o755))
		assert.False(t, isPrivateDir(dir))
		link := filepath.Join(t.TempDir(), "link")
		require.NoError(t, os.Chmod(dir, 0o700))
		require.NoError(t, os.Symlink(dir, link))
		assert.False(t, isPrivateDir(link), "a symlink is not followed")

		file := filepath.Join(dir, "f")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		assert.True(t, isPrivateFile(file))
		require.NoError(t, os.Chmod(file, 0o640))
		assert.False(t, isPrivateFile(file))
		assert.False(t, isPrivateFile(dir), "a directory is not a file")
		sub := filepath.Join(dir, "sub")
		require.NoError(t, os.Mkdir(sub, 0o600))
		assert.False(t, isPrivateFile(sub), "a directory with mode 0600 is not a file either")
		require.NoError(t, os.Chmod(file, 0o600))
		fileLink := filepath.Join(dir, "f-link")
		require.NoError(t, os.Symlink(file, fileLink))
		assert.False(t, isPrivateFile(fileLink), "a symlink is not followed")
	})
}
