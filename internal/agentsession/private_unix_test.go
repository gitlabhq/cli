//go:build !integration && !windows

package agentsession

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// privateSymlink makes a symlink at path. On macOS it gets mode 0600, so
// that only the regular-file check, not the mode check, can refuse it.
// Linux symlinks are always 0777.
func privateSymlink(t *testing.T, target, path string) {
	t.Helper()
	old := syscall.Umask(0o177)
	err := os.Symlink(target, path)
	syscall.Umask(old)
	require.NoError(t, err)
	if runtime.GOOS == "darwin" {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestPrivateFiles_Symlinks(t *testing.T) {
	t.Run("a write does not follow a symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "elsewhere")
		require.NoError(t, os.WriteFile(target, []byte("keep"), 0o600))
		path := filepath.Join(dir, "f.json")
		privateSymlink(t, target, path)

		require.NoError(t, writePrivateFile(path, []byte("secret")))
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, "keep", string(data))
		info, err := os.Lstat(path)
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular())
	})
}
