//go:build !integration && unix

package session

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Not parallel: it sets the state-directory variable and the umask.
func TestNewStateDirLetsOthersTraverseAPinnedDirAndItsNewParents(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	base := t.TempDir()
	existing := filepath.Join(base, "existing")
	require.NoError(t, os.Mkdir(existing, 0o700))
	require.NoError(t, os.Chmod(existing, 0o700))
	t.Setenv(StateDirEnv, filepath.Join(existing, "new", "state"))

	got, err := NewStateDir()

	require.NoError(t, err)
	for dir := got; dir != existing; dir = filepath.Dir(dir) {
		fi, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o011), fi.Mode().Perm()&0o011, "%s must let others pass through", dir)
	}
	fi, err := os.Stat(existing)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "a parent the job made is left as it is")
}

// Not parallel: it sets the umask.
func TestWrappersAndCABundleStayReadableUnderAStrictUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	stateDir := t.TempDir()
	caPath := filepath.Join(stateDir, "ca.pem")
	require.NoError(t, os.WriteFile(caPath, testCAPEM(t), 0o600))
	wrappers := filepath.Join(stateDir, WrappersDir)

	require.NoError(t, WriteWrappers(wrappers, []string{"HTTPS_PROXY=http://127.0.0.1:1"}))
	bundle, err := WriteMergedBundle(stateDir, caPath, nil, t.Logf)
	require.NoError(t, err)

	for path, want := range map[string]os.FileMode{
		wrappers:                       0o755,
		filepath.Join(wrappers, "gem"): 0o755,
		bundle:                         0o644,
	} {
		fi, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, want, fi.Mode().Perm(), path)
	}
}
