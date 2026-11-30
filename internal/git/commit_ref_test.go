//go:build !integration

package git

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCommitRefMissing(t *testing.T) {
	dir := InitGitRepoWithCommit(t)
	require.False(t, CommitRefMissing("HEAD"))
	require.True(t, CommitRefMissing("missing-branch"))

	t.Setenv("GIT_DIR", filepath.Join(dir, "nonexistent"))
	require.False(t, CommitRefMissing("missing-branch"))
}
