//go:build !integration

package generate

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestChangelogGenerate(t *testing.T) {
	notes := "## 1.0.0 (2023-04-02)\n\n### FirstName LastName firstname@lastname.com (1 changes)\n\n- [initial commit](gitlab-org/cli@somehash ([merge request](gitlab-org/cli!1))\n"
	errNoPreviousTag := &gitlab.ErrorResponse{StatusCode: http.StatusUnprocessableEntity, Message: "Failed to generate the changelog"}

	// setup returns the from value of each request glab should send, in order.
	cases := map[string]struct {
		args          string
		noPreviousTag bool
		setup         func(t *testing.T) []*string
	}{
		"tagged repository": {
			args: "--version 1.0.0",
			setup: func(t *testing.T) []*string {
				t.Helper()
				git.InitGitRepoWithCommit(t)
				require.NoError(t, git.GitCommand("tag", "0.1.0").Run())
				return []*string{nil}
			},
		},
		"repository without tags for a project with a previous tag": {
			args: "--version 1.0.0",
			setup: func(t *testing.T) []*string {
				t.Helper()
				git.InitGitRepoWithCommit(t)
				return []*string{nil}
			},
		},
		"first release": {
			args:          "--version 1.0.0",
			noPreviousTag: true,
			setup: func(t *testing.T) []*string {
				t.Helper()
				git.InitGitRepoWithCommit(t)
				root, err := git.GitCommand("rev-parse", "HEAD").Output()
				require.NoError(t, err)
				return []*string{nil, new(strings.TrimSpace(string(root)))}
			},
		},
		"first release with --from": {
			args:          "--version 1.0.0 --from abc123",
			noPreviousTag: true,
			setup: func(t *testing.T) []*string {
				t.Helper()
				git.InitGitRepoWithCommit(t)
				return []*string{new("abc123")}
			},
		},
		"first release with a repository override": {
			args:          "--version 1.0.0",
			noPreviousTag: true,
			setup: func(t *testing.T) []*string {
				t.Helper()
				git.InitGitRepoWithCommit(t)
				t.Setenv("GITLAB_REPO", "OWNER/REPO")
				return []*string{nil}
			},
		},
		"repository override outside a git repository": {
			args: "--version 1.0.0",
			setup: func(t *testing.T) []*string {
				t.Helper()
				t.Chdir(t.TempDir())
				t.Setenv("GITLAB_REPO", "OWNER/REPO")
				return []*string{nil}
			},
		},
		"first release in a shallow clone": {
			args:          "--version 1.0.0",
			noPreviousTag: true,
			setup: func(t *testing.T) []*string {
				t.Helper()
				origin := git.InitGitRepoWithCommit(t)
				require.NoError(t, git.GitCommand("commit", "--allow-empty", "-m", "second").Run())
				clone := t.TempDir()
				require.NoError(t, git.GitCommand("clone", "--no-local", "--depth=1", origin, clone).Run())
				t.Chdir(clone)
				return []*string{nil}
			},
		},
		"first release in a repository without commits": {
			args:          "--version 1.0.0",
			noPreviousTag: true,
			setup: func(t *testing.T) []*string {
				t.Helper()
				git.InitGitRepo(t)
				return []*string{nil}
			},
		},
	}

	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			requests := tt.setup(t)
			lastFailed := tt.noPreviousTag && requests[len(requests)-1] == nil

			tc := gitlabtesting.NewTestClient(t)
			var calls []any
			for _, from := range requests {
				call := tc.MockRepositories.EXPECT().
					GenerateChangelogData("OWNER/REPO", gitlab.GenerateChangelogDataOptions{Version: new("1.0.0"), From: from}, gomock.Any())
				if tt.noPreviousTag && from == nil {
					call.Return(nil, nil, errNoPreviousTag)
				} else {
					call.Return(&gitlab.ChangelogData{Notes: notes}, nil, nil)
				}
				calls = append(calls, call)
			}
			gomock.InOrder(calls...)

			exec := cmdtest.SetupCmdForTest(
				t,
				NewCmdGenerate,
				false,
				cmdtest.WithGitLabClient(tc.Client),
			)

			out, err := exec(tt.args)
			if lastFailed {
				require.ErrorIs(t, err, errNoPreviousTag)
			} else {
				require.NoError(t, err)
				assert.Equal(t, notes, out.OutBuf.String())
			}

			if len(requests) > 1 {
				assert.Contains(t, out.ErrBuf.String(), *requests[1])
			} else {
				assert.Empty(t, out.ErrBuf.String())
			}
		})
	}
}

func TestChangelogGenerateWithError(t *testing.T) {
	cases := map[string]struct {
		httpStatus  int
		httpMsgJSON string
		errorMsg    string
	}{
		"unauthorized": {
			httpStatus:  http.StatusUnauthorized,
			httpMsgJSON: "{message: 401 Unauthorized}",
			errorMsg:    "GET https://gitlab.com/api/v4/projects/37777023/repository/changelog: 401 failed to parse unknown error format: {message: 401 Unauthorized}",
		},
		"not found": {
			httpStatus:  http.StatusNotFound,
			httpMsgJSON: "{message: 404 Project Not Found}",
			errorMsg:    "404 Not Found",
		},
	}

	for name, v := range cases {
		t.Run(name, func(t *testing.T) {
			tc := gitlabtesting.NewTestClient(t)
			tc.MockRepositories.EXPECT().
				GenerateChangelogData("OWNER/REPO", gitlab.GenerateChangelogDataOptions{Version: new("1.0.0")}, gomock.Any()).
				Return(nil, nil, errors.New(v.errorMsg))

			exec := cmdtest.SetupCmdForTest(
				t,
				NewCmdGenerate,
				false,
				cmdtest.WithGitLabClient(tc.Client),
			)

			_, err := exec("--version 1.0.0")
			require.Error(t, err)
		})
	}
}
