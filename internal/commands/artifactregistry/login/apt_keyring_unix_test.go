//go:build !windows && !integration

package login

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteKeyring_CreatesAReadableDirectoryUnderAStrictUmask is not parallel:
// the umask belongs to the whole process.
func TestWriteKeyring_CreatesAReadableDirectoryUnderAStrictUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })

	root := t.TempDir()
	path := filepath.Join(root, "keyrings", "apt-internal.asc")
	require.NoError(t, writeKeyring(path, []byte("key")))

	info, err := os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "_apt must reach the keyring")
}

func TestWriteKeyring_KeepsTheModeOfAnExistingDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "keyrings")
	require.NoError(t, os.Mkdir(dir, 0o750))
	require.NoError(t, os.Chmod(dir, 0o750))

	require.NoError(t, writeKeyring(filepath.Join(dir, "apt-internal.asc"), []byte("key")))

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o750), info.Mode().Perm(), "glab changes only a directory it created")
}
