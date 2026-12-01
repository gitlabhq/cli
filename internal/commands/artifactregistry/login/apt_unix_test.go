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

func TestRootOnlyWritable_StickyParent(t *testing.T) {
	tmp, err := filepath.EvalSymlinks("/tmp")
	require.NoError(t, err)
	info, err := os.Stat(tmp)
	require.NoError(t, err)
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Uid != 0 || info.Mode()&os.ModeSticky == 0 || info.Mode().Perm()&0o002 == 0 {
		t.Skipf("%s is not a root-owned, world-writable directory with the sticky bit", tmp)
	}

	reason, err := rootOnlyWritable(tmp, true)
	require.NoError(t, err)
	assert.Empty(t, reason, "other users cannot rename a root-owned entry of a sticky parent")

	reason, err = rootOnlyWritable(tmp, false)
	require.NoError(t, err)
	assert.Contains(t, reason, "lets group or others write to it", "other users can add files to the directory the timer reads")
}

func TestRootOnlyWritable_CallerOwned(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("the test's temporary directory belongs to root")
	}

	reason, err := rootOnlyWritable(t.TempDir(), true)
	require.NoError(t, err)
	assert.Contains(t, reason, "it is owned by uid")
}
