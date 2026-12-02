//go:build !integration

package gaig

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const detachedHelperEnv = "GLAB_TEST_DETACHED_HELPER"

// TestDetachedHelper is the process StartDetached starts: this test binary,
// with the environment the test passes. It waits for the test to let it go,
// then writes its working directory and arguments to a file.
func TestDetachedHelper(t *testing.T) {
	if os.Getenv(detachedHelperEnv) != "1" {
		t.Skip("run by TestStartDetached_DoesNotWaitForTheProcess")
	}
	require.Eventually(t, func() bool {
		_, err := os.Stat("release")
		return err == nil
	}, 30*time.Second, 10*time.Millisecond)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile("done", []byte(cwd+"\n"+os.Args[len(os.Args)-1]), 0o600))
}

func TestStartDetached_DoesNotWaitForTheProcess(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	// Test binaries that import cmdtest exit at start outside a Git work tree.
	require.NoError(t, exec.CommandContext(t.Context(), "git", "init", "--quiet", dir).Run())
	env := append(os.Environ(), detachedHelperEnv+"=1")

	require.NoError(t, StartDetached(dir, env, "-test.run=^TestDetachedHelper$", "-test.count=1", "--", "fetch"))

	_, err = os.Stat(filepath.Join(dir, "done"))
	require.ErrorIs(t, err, os.ErrNotExist, "StartDetached returned before the process finished")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "release"), nil, 0o600))
	var done []byte
	require.Eventually(t, func() bool {
		done, err = os.ReadFile(filepath.Join(dir, "done"))
		return err == nil
	}, 30*time.Second, 20*time.Millisecond)
	assert.Equal(t, dir+"\nfetch", string(done))
}
