//go:build !integration

package create

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/run"
)

func TestMrBodyAndTitle_MissingRefsInDetachedCheckout(t *testing.T) {
	git.InitGitRepoWithCommit(t)
	output, err := exec.Command("git", "checkout", "--detach", "HEAD").CombinedOutput()
	require.NoError(t, err, "%s", output)

	opts := &options{TargetTrackingBranch: "origin/main", SourceBranch: "topic"}
	err = mrBodyAndTitle(opts)

	require.ErrorContains(t, err, `"origin/main", "topic"`)
	require.ErrorContains(t, err, "fetch or create these refs locally")
	require.ErrorContains(t, err, "--title and --description without --fill")
	var gitError *run.CmdError
	require.ErrorAs(t, err, &gitError)

	output, updateErr := exec.Command("git", "update-ref", "refs/remotes/origin/main", "HEAD").CombinedOutput()
	require.NoError(t, updateErr, "%s", output)

	err = mrBodyAndTitle(opts)
	require.Error(t, err)
	hint, _, _ := strings.Cut(err.Error(), "\n")
	require.Contains(t, hint, `Git cannot resolve "topic"`)
	require.NotContains(t, hint, "origin/main")

	opts.SourceBranch = "HEAD"
	err = mrBodyAndTitle(opts)
	require.EqualError(t, err, "could not find any commits between origin/main and HEAD")
}
