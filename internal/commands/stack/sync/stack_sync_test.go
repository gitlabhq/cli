//go:build !integration

package sync

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/git"
	git_testing "gitlab.com/gitlab-org/cli/internal/git/testing"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

type SyncScenario struct {
	refs                map[string]TestRef
	title               string
	baseBranch          string
	pushNeeded          bool
	pushErr             error
	noVerify            bool
	skipPush            bool
	updateBase          bool
	rebaseError         bool
	skipMRCreation      bool
	assignees           []string
	labels              []string
	reviewers           []string
	template            string
	templateContents    string
	wantSkippedBranches []string
}

type TestRef struct {
	ref   git.StackRef
	state string
}

func TestSyncMergeRequestTargets(t *testing.T) {
	const lowerURL = "https://gitlab.com/stack_guy/stackproject/-/merge_requests/1"
	const upperURL = "https://gitlab.com/stack_guy/stackproject/-/merge_requests/2"
	lower := git.StackRef{SHA: "lower", Branch: "layer-a", Next: "upper", MR: lowerURL}
	upper := git.StackRef{SHA: "upper", Branch: "layer-b", Prev: "lower", MR: upperURL}
	lowerMR := gitlab.BasicMergeRequest{IID: 1, ProjectID: 20, TargetProjectID: 21, State: "opened", WebURL: lowerURL, SourceBranch: lower.Branch, TargetBranch: "old-base"}
	upperMR := gitlab.BasicMergeRequest{IID: 2, ProjectID: 20, State: "opened", WebURL: upperURL, SourceBranch: upper.Branch, TargetBranch: "main"}
	correctTarget := upperMR
	correctTarget.TargetBranch = lower.Branch
	closedMR := upperMR
	closedMR.State = "closed"
	unrelatedMR := upperMR
	unrelatedMR.IID, unrelatedMR.WebURL = lowerMR.IID, lowerMR.WebURL
	differentSource := upperMR
	differentSource.SourceBranch = "different-branch"
	updateErr := errors.New("target branch is unavailable")
	lookupErr := errors.New("cannot contact target project")
	for _, tc := range []struct {
		name                  string
		ref                   git.StackRef
		mr                    gitlab.BasicMergeRequest
		skipPush              bool
		notBasedOnPredecessor bool
		want                  string
		updateErr             error
		lookupErr             error
	}{
		{name: "retarget first diff to the base", ref: lower, mr: lowerMR, want: "main"},
		{name: "skip deleted base", ref: lower, mr: lowerMR, lookupErr: gitlab.ErrNotFound},
		{name: "surface base lookup error", ref: lower, mr: lowerMR, lookupErr: lookupErr},
		{name: "retarget later diff to its predecessor", ref: upper, mr: upperMR, want: lower.Branch},
		{name: "skip already correct target", ref: upper, mr: correctTarget},
		{name: "skip closed merge request", ref: upper, mr: closedMR},
		{name: "skip another merge request returned for the branch", ref: upper, mr: unrelatedMR},
		{name: "skip merge request on another source branch", ref: upper, mr: differentSource},
		{name: "skip writes in local sync", ref: upper, mr: upperMR, skipPush: true},
		{name: "skip a branch outside its predecessor history", ref: upper, mr: upperMR, notBasedOnPredecessor: true},
		{name: "surface update failure", ref: upper, mr: upperMR, want: lower.Branch, updateErr: updateErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			git.InitGitRepoWithCommit(t)
			stack := git.Stack{Title: "test-stack", Refs: map[string]git.StackRef{lower.SHA: lower, upper.SHA: upper}}
			_, err := git.AddStackRefDir(stack.Title)
			require.NoError(t, err)
			require.NoError(t, git.AddStackBaseBranch(stack.Title, "main"))
			gr := git.NewGitCommand(nil)
			_, err = gr.Git("branch", lower.Branch)
			require.NoError(t, err)
			_, err = gr.Git("branch", upper.Branch)
			require.NoError(t, err)
			if tc.notBasedOnPredecessor {
				_, err = gr.Git("checkout", lower.Branch)
				require.NoError(t, err)
				_, err = gr.Git("commit", "--allow-empty", "-m", "advance predecessor")
				require.NoError(t, err)
			}
			client := gitlabtesting.NewTestClient(t)
			_, opts := setupTestFactory(t, client)
			opts.labClient = client.Client
			opts.skipPush = tc.skipPush
			if tc.ref.IsFirst() {
				client.MockBranches.EXPECT().GetBranch(tc.mr.TargetProjectID, "main", gomock.Any()).Return(nil, nil, tc.lookupErr)
			}
			if tc.want != "" {
				client.MockMergeRequests.EXPECT().UpdateMergeRequest(tc.mr.ProjectID, tc.mr.IID, &gitlab.UpdateMergeRequestOptions{
					TargetBranch: new(tc.want),
				}, gomock.Any()).Return(nil, nil, tc.updateErr)
			}
			err = opts.syncMergeRequestTargets(t.Context(), &stack, map[string]*gitlab.MergeRequest{
				tc.ref.SHA: {BasicMergeRequest: tc.mr},
			}, gr)
			if tc.notBasedOnPredecessor {
				require.NoError(t, err)
				return
			}
			if tc.updateErr != nil {
				require.ErrorIs(t, err, tc.updateErr)
				require.ErrorContains(t, err, `merge request !2 at "layer-a"`)
				return
			}
			if errors.Is(tc.lookupErr, lookupErr) {
				require.ErrorIs(t, err, lookupErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestSyncMergeRequestTargetsHonorsSkipMRRetarget(t *testing.T) {
	t.Parallel()

	ios, _, _, _ := cmdtest.TestIOStreams()
	client := gitlabtesting.NewTestClient(t)
	opts := &options{io: ios, labClient: client.Client, skipMRRetargeting: true}
	lower := git.StackRef{SHA: "lower", Branch: "layer-a", Next: "upper", MR: "https://gitlab.com/stack_guy/stackproject/-/merge_requests/1"}
	upper := git.StackRef{SHA: "upper", Branch: "layer-b", Prev: "lower", MR: "https://gitlab.com/stack_guy/stackproject/-/merge_requests/2"}
	stack := git.Stack{Title: "test-stack", Refs: map[string]git.StackRef{lower.SHA: lower, upper.SHA: upper}}
	mr := gitlab.BasicMergeRequest{IID: 2, ProjectID: 20, State: "opened", WebURL: upper.MR, SourceBranch: upper.Branch, TargetBranch: "main"}

	ctrl := gomock.NewController(t)
	gr := git_testing.NewMockGitRunner(ctrl)
	err := opts.syncMergeRequestTargets(t.Context(), &stack, map[string]*gitlab.MergeRequest{
		upper.SHA: {BasicMergeRequest: mr},
	}, gr)

	require.NoError(t, err)
}

func TestSyncMergeRequestTargetsMergeBaseFailure(t *testing.T) {
	t.Parallel()

	ios, _, _, _ := cmdtest.TestIOStreams()
	client := gitlabtesting.NewTestClient(t)
	opts := &options{io: ios, labClient: client.Client}
	lower := git.StackRef{SHA: "lower", Branch: "layer-a", Next: "upper", MR: "https://gitlab.com/stack_guy/stackproject/-/merge_requests/1"}
	upper := git.StackRef{SHA: "upper", Branch: "layer-b", Prev: "lower", MR: "https://gitlab.com/stack_guy/stackproject/-/merge_requests/2"}
	stack := git.Stack{Title: "test-stack", Refs: map[string]git.StackRef{lower.SHA: lower, upper.SHA: upper}}
	mr := gitlab.BasicMergeRequest{IID: 2, ProjectID: 20, State: "opened", WebURL: upper.MR, SourceBranch: upper.Branch, TargetBranch: "main"}
	gitErr := errors.New("fatal: bad revision")

	ctrl := gomock.NewController(t)
	gr := git_testing.NewMockGitRunner(ctrl)
	gr.EXPECT().Git("merge-base", "--is-ancestor", "--end-of-options", "refs/heads/layer-a", "refs/heads/layer-b").Return("", gitErr)

	err := opts.syncMergeRequestTargets(t.Context(), &stack, map[string]*gitlab.MergeRequest{
		upper.SHA: {BasicMergeRequest: mr},
	}, gr)

	require.ErrorIs(t, err, gitErr)
	require.ErrorContains(t, err, "error checking whether layer-b is based on layer-a")
}

func setupTestFactory(t *testing.T, testClient *gitlabtesting.TestClient) (cmdutils.Factory, *options) {
	t.Helper()

	ios, _, _, _ := cmdtest.TestIOStreams()

	// Create api.Client that wraps the mock gitlab.Client
	apiClient, err := api.NewClient(
		func(*http.Client) (gitlab.AuthSource, error) {
			return gitlab.AccessTokenAuthSource{Token: ""}, nil
		},
		api.WithGitLabClient(testClient.Client),
	)
	require.NoError(t, err)

	f := cmdtest.NewTestFactory(ios,
		cmdtest.WithGitLabClient(testClient.Client),
		func(f *cmdtest.Factory) {
			f.BaseRepoStub = func() (glrepo.Interface, error) {
				return glrepo.TestProject("stack_guy", "stackproject"), nil
			}
			f.ApiClientStub = func(repoHost string) (*api.Client, error) {
				return apiClient, nil
			}
		},
		func(f *cmdtest.Factory) {
			f.RemotesStub = func() (glrepo.Remotes, error) {
				r := glrepo.Remotes{
					&glrepo.Remote{
						Remote: &git.Remote{
							Name:     "origin",
							Resolved: "head: gitlab.com/stack_guy/stackproject",
						},
						Repo: glrepo.TestProject("stack_guy", "stackproject"),
					},
				}
				return r, nil
			}
		},
	)

	client, _ := f.GitLabClient()

	return f, &options{
		io:        ios,
		remotes:   f.Remotes,
		labClient: client,
		baseRepo:  f.BaseRepo,
	}
}

func TestNewCmdSyncStack_Flags(t *testing.T) {
	t.Parallel()
	ios, _, _, _ := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(ios)
	var gr git.StandardGitCommand

	cmd := NewCmdSyncStack(f, gr)

	// Test --no-verify flag exists
	noVerifyFlag := cmd.Flag("no-verify")
	require.NotNil(t, noVerifyFlag)
	assert.Equal(t, "false", noVerifyFlag.DefValue)
	assert.Contains(t, noVerifyFlag.Usage, "pre-push hook")

	// Test --update-base flag exists
	updateBaseFlag := cmd.Flag("update-base")
	require.NotNil(t, updateBaseFlag)
	assert.Equal(t, "false", updateBaseFlag.DefValue)
	assert.Contains(t, updateBaseFlag.Usage, "base branch")

	// Test --skip-mr-creation flag exists
	skipMRCreationFlag := cmd.Flag("skip-mr-creation")
	require.NotNil(t, skipMRCreationFlag)
	assert.Equal(t, "false", skipMRCreationFlag.DefValue)
	assert.Contains(t, skipMRCreationFlag.Usage, "merge requests")

	skipMRRetargetingFlag := cmd.Flag("skip-mr-retargeting")
	require.NotNil(t, skipMRRetargetingFlag)
	assert.Equal(t, "false", skipMRRetargetingFlag.DefValue)
	assert.Contains(t, skipMRRetargetingFlag.Usage, "target branches")

	// Test --assignee flag exists
	assigneeFlag := cmd.Flag("assignee")
	require.NotNil(t, assigneeFlag)
	assert.Equal(t, "[]", assigneeFlag.DefValue)
	assert.Equal(t, "a", assigneeFlag.Shorthand)
	assert.Contains(t, assigneeFlag.Usage, "usernames")

	// Test --label flag exists
	labelFlag := cmd.Flag("label")
	require.NotNil(t, labelFlag)
	assert.Equal(t, "[]", labelFlag.DefValue)
	assert.Equal(t, "l", labelFlag.Shorthand)
	assert.Contains(t, labelFlag.Usage, "name")

	// Test --reviewer flag exists
	reviewerFlag := cmd.Flag("reviewer")
	require.NotNil(t, reviewerFlag)
	assert.Equal(t, "[]", reviewerFlag.DefValue)
	assert.Contains(t, reviewerFlag.Usage, "usernames")

	// Test --skip-push flag exists
	skipPushFlag := cmd.Flag("skip-push")
	require.NotNil(t, skipPushFlag)
	assert.Equal(t, "false", skipPushFlag.DefValue)
	assert.Contains(t, skipPushFlag.Usage, "pushing")
}

func TestNewCmdSyncStack_MissingTemplate(t *testing.T) {
	git.InitGitRepoWithCommit(t)
	ios, _, _, _ := cmdtest.TestIOStreams()
	cmd := NewCmdSyncStack(cmdtest.NewTestFactory(ios), git.StandardGitCommand{})
	cmd.SetArgs([]string{"--template", "missing"})

	require.ErrorContains(t, cmd.Execute(), `template "missing" not found`)
}

func TestStackSyncRetargetsAfterSuccessfulPush(t *testing.T) {
	for _, pushErr := range []error{nil, errors.New("lease rejected")} {
		name := "successful push permits retargeting"
		if pushErr != nil {
			name = "rejected push prevents retargeting"
		}
		t.Run(name, func(t *testing.T) {
			git.InitGitRepoWithCommit(t)
			const title = "test-stack"
			const url = "https://gitlab.com/stack_guy/stackproject/-/merge_requests/1"
			const source = "layer-a"
			require.NoError(t, git.SetCurrentStackTitle(title))
			require.NoError(t, git.AddStackRefFile(title, git.StackRef{SHA: "first", Branch: source, MR: url}))
			require.NoError(t, git.AddStackBaseBranch(title, "main"))

			client := gitlabtesting.NewTestClient(t)
			f, opts := setupTestFactory(t, client)
			opts.updateBase = true
			mr := gitlab.BasicMergeRequest{ProjectID: 20, TargetProjectID: 21, IID: 1, State: "opened", SourceBranch: source, TargetBranch: "old-base", WebURL: url}
			client.MockUsers.EXPECT().CurrentUser(gomock.Any()).Return(&gitlab.User{Username: "stack_guy"}, nil, nil)
			client.MockMergeRequests.EXPECT().ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).Return([]*gitlab.BasicMergeRequest{&mr}, nil, nil)
			client.MockMergeRequests.EXPECT().GetMergeRequest("stack_guy/stackproject", mr.IID, gomock.Any()).Return(&gitlab.MergeRequest{BasicMergeRequest: mr}, nil, nil)

			gr := git_testing.NewMockGitRunner(gomock.NewController(t))
			pushed := false
			gomock.InOrder(
				gr.EXPECT().Git([]string{"fetch", "origin"}),
				gr.EXPECT().Git([]string{"checkout", source}),
				gr.EXPECT().Git([]string{"rebase", "--fork-point", "--update-refs", "origin/main"}),
				gr.EXPECT().Git([]string{"checkout", source}),
				gr.EXPECT().Git([]string{"status", "-uno"}).Return(NothingToCommit, nil),
				gr.EXPECT().GitWithIO(gomock.Any(), gomock.Any(), []string{"push", "origin", "--force-with-lease", source}).
					DoAndReturn(func(_, _ io.Writer, _ ...string) error {
						pushed = pushErr == nil
						return pushErr
					}),
			)
			if pushErr == nil {
				client.MockBranches.EXPECT().GetBranch(mr.TargetProjectID, "main", gomock.Any()).Return(nil, nil, nil)
				client.MockMergeRequests.EXPECT().UpdateMergeRequest(mr.ProjectID, mr.IID, &gitlab.UpdateMergeRequestOptions{
					TargetBranch: new("main"),
				}, gomock.Any()).DoAndReturn(func(_ any, _ int64, _ *gitlab.UpdateMergeRequestOptions, _ ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
					require.True(t, pushed)
					return nil, nil, nil
				})
			}
			err := opts.run(t.Context(), f, gr)
			if pushErr != nil {
				require.ErrorIs(t, err, pushErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestStackSyncRetargetsOpenMRAfterMergedDiffRemoval(t *testing.T) {
	git.InitGitRepoWithCommit(t)
	const title = "merged-stack"
	const lowerBranch = "layer-a"
	const upperBranch = "layer-b"
	const lowerURL = "https://gitlab.com/stack_guy/stackproject/-/merge_requests/1"
	const upperURL = "https://gitlab.com/stack_guy/stackproject/-/merge_requests/2"

	require.NoError(t, git.SetCurrentStackTitle(title))
	_, err := git.AddStackRefDir(title)
	require.NoError(t, err)
	require.NoError(t, git.AddStackRefFile(title, git.StackRef{SHA: "lower", Branch: lowerBranch, Next: "upper", MR: lowerURL}))
	require.NoError(t, git.AddStackRefFile(title, git.StackRef{SHA: "upper", Branch: upperBranch, Prev: "lower", MR: upperURL}))
	require.NoError(t, git.AddStackBaseBranch(title, "main"))

	client := gitlabtesting.NewTestClient(t)
	f, opts := setupTestFactory(t, client)
	lowerMR := gitlab.BasicMergeRequest{IID: 1, ProjectID: 20, TargetProjectID: 21, State: "merged", WebURL: lowerURL, SourceBranch: lowerBranch, TargetBranch: "main"}
	upperMR := gitlab.BasicMergeRequest{IID: 2, ProjectID: 20, TargetProjectID: 21, State: "opened", WebURL: upperURL, SourceBranch: upperBranch, TargetBranch: lowerBranch}

	client.MockUsers.EXPECT().CurrentUser(gomock.Any()).Return(&gitlab.User{Username: "stack_guy"}, nil, nil)
	client.MockMergeRequests.EXPECT().ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
		DoAndReturn(func(_ any, listOpts *gitlab.ListProjectMergeRequestsOptions, _ ...gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
			if *listOpts.SourceBranch == lowerBranch {
				return []*gitlab.BasicMergeRequest{&lowerMR}, nil, nil
			}
			require.Equal(t, upperBranch, *listOpts.SourceBranch)
			return []*gitlab.BasicMergeRequest{&upperMR}, nil, nil
		}).Times(2)
	client.MockMergeRequests.EXPECT().GetMergeRequest("stack_guy/stackproject", gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ any, iid int64, _ *gitlab.GetMergeRequestsOptions, _ ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
			if iid == lowerMR.IID {
				return &gitlab.MergeRequest{BasicMergeRequest: lowerMR}, nil, nil
			}
			require.Equal(t, upperMR.IID, iid)
			return &gitlab.MergeRequest{BasicMergeRequest: upperMR}, nil, nil
		}).Times(2)
	client.MockBranches.EXPECT().GetBranch(upperMR.TargetProjectID, "main", gomock.Any()).Return(nil, nil, nil)
	client.MockMergeRequests.EXPECT().UpdateMergeRequest(upperMR.ProjectID, upperMR.IID, &gitlab.UpdateMergeRequestOptions{
		TargetBranch: new("main"),
	}, gomock.Any()).Return(nil, nil, nil)

	ctrl := gomock.NewController(t)
	gr := git_testing.NewMockGitRunner(ctrl)
	gomock.InOrder(
		gr.EXPECT().Git("fetch", "origin"),
		gr.EXPECT().Git("checkout", lowerBranch),
		gr.EXPECT().Git("status", "-uno").Return(NothingToCommit, nil),
		gr.EXPECT().Git("checkout", "main"),
		gr.EXPECT().Git("branch", "-D", lowerBranch),
		gr.EXPECT().Git("checkout", upperBranch),
		gr.EXPECT().Git("status", "-uno").Return(NothingToCommit, nil),
	)

	require.NoError(t, opts.run(t.Context(), f, gr))
}

func TestStackSyncSkipMRRetargeting(t *testing.T) {
	git.InitGitRepoWithCommit(t)
	const title = "skip-retargeting-stack"
	const branch = "layer-a"
	const url = "https://gitlab.com/stack_guy/stackproject/-/merge_requests/1"

	require.NoError(t, git.SetCurrentStackTitle(title))
	_, err := git.AddStackRefDir(title)
	require.NoError(t, err)
	require.NoError(t, git.AddStackRefFile(title, git.StackRef{SHA: "lower", Branch: branch, MR: url}))

	client := gitlabtesting.NewTestClient(t)
	f, opts := setupTestFactory(t, client)
	opts.skipMRRetargeting = true
	mr := gitlab.BasicMergeRequest{IID: 1, ProjectID: 20, TargetProjectID: 21, State: "opened", WebURL: url, SourceBranch: branch, TargetBranch: "old-base"}

	client.MockUsers.EXPECT().CurrentUser(gomock.Any()).Return(&gitlab.User{Username: "stack_guy"}, nil, nil)
	client.MockMergeRequests.EXPECT().ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).Return([]*gitlab.BasicMergeRequest{&mr}, nil, nil)
	client.MockMergeRequests.EXPECT().GetMergeRequest("stack_guy/stackproject", mr.IID, gomock.Any()).Return(&gitlab.MergeRequest{BasicMergeRequest: mr}, nil, nil)

	ctrl := gomock.NewController(t)
	gr := git_testing.NewMockGitRunner(ctrl)
	gomock.InOrder(
		gr.EXPECT().Git("fetch", "origin"),
		gr.EXPECT().Git("checkout", branch),
		gr.EXPECT().Git("status", "-uno").Return(NothingToCommit, nil),
	)

	require.NoError(t, opts.run(t.Context(), f, gr))
}

func Test_stackSync(t *testing.T) {
	type args struct {
		stack SyncScenario
	}

	forcePushErr := errors.New("pre-push hook rejected force push")

	twoNewBranches := func(template, templateContents string) args {
		return args{stack: SyncScenario{
			title:            "my cool stack",
			template:         template,
			templateContents: templateContents,
			refs: map[string]TestRef{
				"1": {
					ref:   git.StackRef{SHA: "1", Next: "2", Branch: "Branch1", Description: "first branch\n\nFirst diff details"},
					state: NothingToCommit,
				},
				"2": {
					ref:   git.StackRef{SHA: "2", Prev: "1", Branch: "Branch2", Description: "second branch"},
					state: NothingToCommit,
				},
			},
		}}
	}
	mockTwoNewMergeRequests := func(firstDescription, secondDescription string) func(*testing.T, *gitlabtesting.TestClient) {
		return func(t *testing.T, testClient *gitlabtesting.TestClient) {
			t.Helper()
			testClient.MockUsers.EXPECT().CurrentUser(gomock.Any()).Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

			requests := []gitlab.BasicMergeRequest{
				{IID: 43, SourceBranch: "Branch1", TargetBranch: "main", Title: "first branch", Description: firstDescription},
				{IID: 44, SourceBranch: "Branch2", TargetBranch: "Branch1", Title: "second branch", Description: secondDescription},
			}
			for _, want := range requests {
				testClient.MockMergeRequests.EXPECT().CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(_ any, opts *gitlab.CreateMergeRequestOptions, _ ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						require.Equal(t, want.SourceBranch, *opts.SourceBranch)
						require.Equal(t, want.TargetBranch, *opts.TargetBranch)
						require.Equal(t, want.Title, *opts.Title)
						require.Equal(t, want.Description, *opts.Description)
						return &gitlab.MergeRequest{BasicMergeRequest: want}, nil, nil
					})
			}
		}
	}

	mockCurrentUser := func(t *testing.T, client *gitlabtesting.TestClient) {
		t.Helper()
		client.MockUsers.EXPECT().CurrentUser(gomock.Any()).
			Return(&gitlab.User{Username: "stack_guy"}, nil, nil)
	}
	skipMRCreationArgs := func(template string) args {
		return args{
			stack: SyncScenario{
				title:          "skip mr stack",
				skipMRCreation: true,
				template:       template,
				refs: map[string]TestRef{
					"1": {
						ref:   git.StackRef{SHA: "1", Prev: "", Next: "2", Branch: "Branch1", MR: "", Description: "first branch"},
						state: NothingToCommit,
					},
					"2": {
						ref:   git.StackRef{SHA: "2", Prev: "1", Next: "", Branch: "Branch2", MR: "", Description: "second branch"},
						state: NothingToCommit,
					},
				},
			},
		}
	}

	skipPushArgs := func(template string) args {
		return args{
			stack: SyncScenario{
				title:    "skip push no mr",
				skipPush: true,
				template: template,
				refs: map[string]TestRef{
					"1": {
						ref: git.StackRef{
							SHA:         "1",
							Prev:        "",
							Next:        "",
							Branch:      "Branch1",
							MR:          "",
							Description: "test branch",
						},
						state: NothingToCommit,
					},
				},
			},
		}
	}

	tests := []struct {
		name                string
		args                args
		setupMocks          func(t *testing.T, testClient *gitlabtesting.TestClient)
		wantErr             bool
		wantErrMsg          string
		wantErrIs           error
		wantTemplateWarning bool
	}{
		{
			name: "two branches, 1st branch has MR, 2nd branch behind, stacks are named",
			args: args{
				stack: SyncScenario{
					title: "my cool stack",
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA: "1", Prev: "", Next: "2", Branch: "Branch1",
								MR:          "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
								Description: "single line desc",
							},
							state: NothingToCommit,
						},
						"2": {
							ref:   git.StackRef{SHA: "2", Prev: "1", Next: "", Branch: "Branch2", MR: "", Description: "multi line desc\n\ndescription, bark!"},
							state: BranchIsBehind,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				// MockStackUser
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.ListProjectMergeRequestsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								Title:        "test mr title",
								TargetBranch: "main",
								SourceBranch: "Branch1",
								State:        "opened",
								Description:  "test mr description25",
								Author:       &gitlab.BasicUser{ID: 1, Username: "admin"},
							},
						}, nil, nil
					})

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", int64(25), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:           25,
							IID:          25,
							ProjectID:    3,
							Title:        "test mr title",
							TargetBranch: "main",
							SourceBranch: "Branch1",
							State:        "opened",
							Description:  "test mr description25",
							Author:       &gitlab.BasicUser{ID: 1, Username: "admin"},
						},
					}, nil, nil)

				// MockPostStackMR(Source: "Branch2", Target: "Branch1", Title: "multi line desc", Description: "description, bark!")
				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch2", *opts.SourceBranch)
						assert.Equal(t, "Branch1", *opts.TargetBranch)
						assert.Equal(t, "multi line desc", *opts.Title)
						assert.Equal(t, "description, bark!", *opts.Description)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          42,
								SourceBranch: "Branch2",
								TargetBranch: "Branch1",
								Title:        "multi line desc",
								Description:  "description, bark!",
							},
						}, nil, nil
					})
			},
		},

		{
			name:       "two branches, no MRs, nothing to commit",
			args:       twoNewBranches("", ""),
			setupMocks: mockTwoNewMergeRequests("First diff details", ""),
		},
		{
			name:       "two new merge requests use the template and preserve their commit message bodies",
			args:       twoNewBranches("Review", "## Review\n"),
			setupMocks: mockTwoNewMergeRequests("## Review\n\nFirst diff details", "## Review"),
		},

		{
			name: "a complicated scenario",
			args: args{
				stack: SyncScenario{
					title:      "my cool stack",
					pushNeeded: true,
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA: "1", Prev: "", Next: "2", Branch: "Branch1",
								MR: "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
							},
							state: NothingToCommit,
						},
						"2": {
							ref:   git.StackRef{SHA: "2", Prev: "1", Next: "3", Branch: "Branch2", MR: ""},
							state: NothingToCommit,
						},
						"3": {
							ref:   git.StackRef{SHA: "3", Prev: "2", Next: "4", Branch: "Branch3", MR: ""},
							state: NothingToCommit,
						},
						"4": {
							ref:   git.StackRef{SHA: "4", Prev: "3", Next: "5", Branch: "Branch4", MR: ""},
							state: BranchHasDiverged,
						},
						"5": {
							ref:   git.StackRef{SHA: "5", Prev: "4", Next: "6", Branch: "Branch5", MR: ""},
							state: NothingToCommit,
						},
						"6": {
							ref:   git.StackRef{SHA: "6", Prev: "5", Next: "", Branch: "Branch6", MR: ""},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				// MockStackUser
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.ListProjectMergeRequestsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								SourceBranch: "Branch1",
								State:        "opened",
							},
						}, nil, nil
					})

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", int64(25), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:           25,
							IID:          25,
							ProjectID:    3,
							SourceBranch: "Branch1",
							State:        "opened",
						},
					}, nil, nil)

				// Create MRs for Branch2-6
				for i := 2; i <= 6; i++ {
					testClient.MockMergeRequests.EXPECT().
						CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
						Return(&gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID: int64(40 + i),
							},
						}, nil, nil)
				}
			},
		},
		{
			name: "non standard base branch",
			args: args{
				stack: SyncScenario{
					title:      "my cool stack",
					baseBranch: "jawn",
					refs: map[string]TestRef{
						"1": {
							ref:   git.StackRef{SHA: "1", Prev: "", Next: "2", Branch: "Branch1", MR: ""},
							state: BranchIsBehind,
						},
						"2": {
							ref:   git.StackRef{SHA: "2", Prev: "1", Next: "", Branch: "Branch2", MR: ""},
							state: BranchIsBehind,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				// MockStackUser
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				// MockPostStackMR(Source: "Branch1", Target: "jawn")
				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						assert.Equal(t, "jawn", *opts.TargetBranch)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          45,
								SourceBranch: "Branch1",
								TargetBranch: "jawn",
							},
						}, nil, nil
					})

				// MockPostStackMR(Source: "Branch2", Target: "Branch1")
				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch2", *opts.SourceBranch)
						assert.Equal(t, "Branch1", *opts.TargetBranch)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          46,
								SourceBranch: "Branch2",
								TargetBranch: "Branch1",
							},
						}, nil, nil
					})
			},
		},

		{
			name: "no-verify flag is passed to git push",
			args: args{
				stack: SyncScenario{
					title:    "my cool stack",
					noVerify: true,
					refs: map[string]TestRef{
						"1": {
							ref:   git.StackRef{SHA: "1", Prev: "", Next: "2", Branch: "Branch1", MR: "", Description: "first branch"},
							state: NothingToCommit,
						},
						"2": {
							ref:   git.StackRef{SHA: "2", Prev: "1", Next: "", Branch: "Branch2", MR: "", Description: "second branch"},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				// MockStackUser
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				// MockPostStackMR(Source: "Branch1", Target: "main", Title: "first branch")
				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						assert.Equal(t, "main", *opts.TargetBranch)
						assert.Equal(t, "first branch", *opts.Title)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          47,
								SourceBranch: "Branch1",
								TargetBranch: "main",
								Title:        "first branch",
							},
						}, nil, nil
					})

				// MockPostStackMR(Source: "Branch2", Target: "Branch1", Title: "second branch")
				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch2", *opts.SourceBranch)
						assert.Equal(t, "Branch1", *opts.TargetBranch)
						assert.Equal(t, "second branch", *opts.Title)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          48,
								SourceBranch: "Branch2",
								TargetBranch: "Branch1",
								Title:        "second branch",
							},
						}, nil, nil
					})
			},
		},

		{
			name: "no-verify flag with force push",
			args: args{
				stack: SyncScenario{
					title:      "my cool stack",
					noVerify:   true,
					pushNeeded: true,
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA: "1", Prev: "", Next: "2", Branch: "Branch1",
								MR: "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
							},
							state: NothingToCommit,
						},
						"2": {
							ref:   git.StackRef{SHA: "2", Prev: "1", Next: "", Branch: "Branch2", MR: ""},
							state: BranchHasDiverged,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				// MockStackUser
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.ListProjectMergeRequestsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								Title:        "test mr title",
								TargetBranch: "main",
								SourceBranch: "Branch1",
								State:        "opened",
								Description:  "test mr description25",
								Author:       &gitlab.BasicUser{ID: 1, Username: "admin"},
							},
						}, nil, nil
					})

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", int64(25), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:           25,
							IID:          25,
							ProjectID:    3,
							Title:        "test mr title",
							TargetBranch: "main",
							SourceBranch: "Branch1",
							State:        "opened",
							Description:  "test mr description25",
							Author:       &gitlab.BasicUser{ID: 1, Username: "admin"},
						},
					}, nil, nil)

				// MockPostStackMR(Source: "Branch2", Target: "Branch1")
				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch2", *opts.SourceBranch)
						assert.Equal(t, "Branch1", *opts.TargetBranch)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          49,
								SourceBranch: "Branch2",
								TargetBranch: "Branch1",
							},
						}, nil, nil
					})
			},
		},

		{
			name: "update-base rebases stack onto base branch with diverged branches",
			args: args{
				stack: SyncScenario{
					title:      "my cool stack",
					updateBase: true,
					pushNeeded: true,
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA: "1", Prev: "", Next: "2", Branch: "Branch1",
								MR: "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
							},
							state: BranchHasDiverged,
						},
						"2": {
							ref: git.StackRef{
								SHA: "2", Prev: "1", Next: "", Branch: "Branch2",
								MR: "http://gitlab.com/stack_guy/stackproject/-/merge_requests/2",
							},
							state: BranchHasDiverged,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.ListProjectMergeRequestsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								SourceBranch: *opts.SourceBranch,
								State:        "opened",
							},
						}, nil, nil
					}).Times(2)

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", int64(25), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:        25,
							IID:       25,
							ProjectID: 3,
							State:     "opened",
						},
					}, nil, nil).Times(2)
			},
		},

		{
			name: "update-base with custom base branch",
			args: args{
				stack: SyncScenario{
					title:      "my cool stack",
					baseBranch: "develop",
					updateBase: true,
					pushNeeded: true,
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA: "1", Prev: "", Next: "2", Branch: "Branch1",
								MR: "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
							},
							state: BranchHasDiverged,
						},
						"2": {
							ref: git.StackRef{
								SHA: "2", Prev: "1", Next: "", Branch: "Branch2",
								MR: "http://gitlab.com/stack_guy/stackproject/-/merge_requests/2",
							},
							state: BranchHasDiverged,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.ListProjectMergeRequestsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								SourceBranch: *opts.SourceBranch,
								State:        "opened",
							},
						}, nil, nil
					}).Times(2)

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", int64(25), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:        25,
							IID:       25,
							ProjectID: 3,
							State:     "opened",
						},
					}, nil, nil).Times(2)
			},
		},

		{
			name: "failed force-push hook preserves wrapped error",
			args: args{
				stack: SyncScenario{
					title:      "force push failure",
					updateBase: true,
					pushNeeded: true,
					pushErr:    forcePushErr,
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA:    "1",
								Branch: "Branch1",
								MR:     "http://gitlab.com/stack_guy/stackproject/-/merge_requests/25",
							},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)
				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					Return([]*gitlab.BasicMergeRequest{
						{
							ID:           25,
							IID:          25,
							ProjectID:    3,
							SourceBranch: "Branch1",
							State:        "opened",
						},
					}, nil, nil)
				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", int64(25), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:           25,
							IID:          25,
							ProjectID:    3,
							SourceBranch: "Branch1",
							State:        "opened",
						},
					}, nil, nil)
			},
			wantErr:    true,
			wantErrMsg: "error pushing branches to remote",
			wantErrIs:  forcePushErr,
		},

		{
			name: "update-base rebase failure includes target branch name in error",
			args: args{
				stack: SyncScenario{
					title:       "my cool stack",
					updateBase:  true,
					rebaseError: true,
					baseBranch:  "feature-branch",
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA: "1", Prev: "", Next: "2", Branch: "Branch1",
								MR: "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
							},
							state: NothingToCommit,
						},
						"2": {
							ref: git.StackRef{
								SHA: "2", Prev: "1", Next: "", Branch: "Branch2",
								MR: "http://gitlab.com/stack_guy/stackproject/-/merge_requests/2",
							},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)
			},
			wantErr:    true,
			wantErrMsg: "could not rebase onto origin/feature-branch",
		},

		{
			name: "single branch with custom assignees",
			args: args{
				stack: SyncScenario{
					title:     "assignee stack",
					assignees: []string{"reviewer1", "reviewer2"},
					refs: map[string]TestRef{
						"1": {
							ref:   git.StackRef{SHA: "1", Prev: "", Next: "", Branch: "Branch1", MR: "", Description: "test MR"},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy", ID: 100}, nil, nil)

				testClient.MockUsers.EXPECT().
					ListUsers(gomock.Any()).
					Return([]*gitlab.User{{ID: 201, Username: "reviewer1"}}, nil, nil)
				testClient.MockUsers.EXPECT().
					ListUsers(gomock.Any()).
					Return([]*gitlab.User{{ID: 202, Username: "reviewer2"}}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						assert.Equal(t, "main", *opts.TargetBranch)
						assert.Equal(t, "test MR", *opts.Title)
						assert.NotNil(t, opts.AssigneeIDs)
						assert.ElementsMatch(t, []int64{201, 202}, *opts.AssigneeIDs)
						assert.Nil(t, opts.AssigneeID)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          47,
								SourceBranch: "Branch1",
								TargetBranch: "main",
								Title:        "test MR",
							},
						}, nil, nil
					})
			},
		},

		{
			name: "single branch with custom labels",
			args: args{
				stack: SyncScenario{
					title:  "label stack",
					labels: []string{"bug", "priority::high"},
					refs: map[string]TestRef{
						"1": {
							ref:   git.StackRef{SHA: "1", Prev: "", Next: "", Branch: "Branch1", MR: "", Description: "test MR with labels"},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy", ID: 100}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						assert.Equal(t, "main", *opts.TargetBranch)
						assert.Equal(t, "test MR with labels", *opts.Title)
						assert.NotNil(t, opts.Labels)
						assert.ElementsMatch(t, []string{"bug", "priority::high"}, *opts.Labels)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          47,
								SourceBranch: "Branch1",
								TargetBranch: "main",
								Title:        "test MR with labels",
							},
						}, nil, nil
					})
			},
		},

		{
			name: "single branch with custom reviewers",
			args: args{
				stack: SyncScenario{
					title:     "reviewer stack",
					reviewers: []string{"reviewer1", "reviewer2"},
					refs: map[string]TestRef{
						"1": {
							ref:   git.StackRef{SHA: "1", Prev: "", Next: "", Branch: "Branch1", MR: "", Description: "test MR with reviewers"},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy", ID: 100}, nil, nil)

				testClient.MockUsers.EXPECT().
					ListUsers(gomock.Any()).
					Return([]*gitlab.User{{ID: 201, Username: "reviewer1"}}, nil, nil)
				testClient.MockUsers.EXPECT().
					ListUsers(gomock.Any()).
					Return([]*gitlab.User{{ID: 202, Username: "reviewer2"}}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					CreateMergeRequest("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.CreateMergeRequestOptions, options ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						assert.Equal(t, "main", *opts.TargetBranch)
						assert.Equal(t, "test MR with reviewers", *opts.Title)
						assert.NotNil(t, opts.ReviewerIDs)
						assert.ElementsMatch(t, []int64{201, 202}, *opts.ReviewerIDs)
						return &gitlab.MergeRequest{
							BasicMergeRequest: gitlab.BasicMergeRequest{
								IID:          47,
								SourceBranch: "Branch1",
								TargetBranch: "main",
								Title:        "test MR with reviewers",
							},
						}, nil, nil
					})
			},
		},

		{
			name:       "skip-mr-creation skips MR creation for branches without MRs",
			args:       skipMRCreationArgs(""),
			setupMocks: mockCurrentUser,
		},
		{
			name:                "skip-mr-creation warns and ignores a missing template for branches without MRs",
			args:                skipMRCreationArgs("missing"),
			setupMocks:          mockCurrentUser,
			wantTemplateWarning: true,
		},

		{
			name: "skip-mr-creation still checks existing MRs",
			args: args{
				stack: SyncScenario{
					title:          "skip mr with existing",
					skipMRCreation: true,
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA: "1", Prev: "", Next: "2", Branch: "Branch1",
								MR:          "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
								Description: "has MR",
							},
							state: NothingToCommit,
						},
						"2": {
							ref:   git.StackRef{SHA: "2", Prev: "1", Next: "", Branch: "Branch2", MR: "", Description: "no MR"},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()
				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.ListProjectMergeRequestsOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						assert.Equal(t, "Branch1", *opts.SourceBranch)
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								SourceBranch: "Branch1",
								State:        "opened",
							},
						}, nil, nil
					})

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", int64(25), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:        25,
							IID:       25,
							ProjectID: 3,
							State:     "opened",
						},
					}, nil, nil)
			},
		},

		{
			name: "skip-push rebases diverged stack without pushing",
			args: args{
				stack: SyncScenario{
					title:      "skip push cascade",
					skipPush:   true,
					pushNeeded: true,
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA:    "1",
								Prev:   "",
								Next:   "2",
								Branch: "Branch1",
								MR:     "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
							},
							state: NothingToCommit,
						},
						"2": {
							ref: git.StackRef{
								SHA:    "2",
								Prev:   "1",
								Next:   "",
								Branch: "Branch2",
								MR:     "http://gitlab.com/stack_guy/stackproject/-/merge_requests/2",
							},
							state: BranchHasDiverged,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()

				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(
						pid any,
						opts *gitlab.ListProjectMergeRequestsOptions,
						options ...gitlab.RequestOptionFunc,
					) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								SourceBranch: *opts.SourceBranch,
								State:        "opened",
							},
						}, nil, nil
					}).Times(2)

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", gomock.Any(), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:    25,
							IID:   25,
							State: "opened",
						},
					}, nil, nil).Times(2)
			},
		},

		{
			name:       "skip-push skips MR creation for branches without MRs",
			args:       skipPushArgs(""),
			setupMocks: mockCurrentUser,
		},
		{
			name:                "skip-push warns and ignores a missing template for branches without MRs",
			args:                skipPushArgs("missing"),
			setupMocks:          mockCurrentUser,
			wantTemplateWarning: true,
		},

		{
			name: "skip-push with update-base rebases all branches without pushing",
			args: args{
				stack: SyncScenario{
					title:      "skip push with update base",
					skipPush:   true,
					updateBase: true,
					pushNeeded: true,
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA:    "1",
								Prev:   "",
								Next:   "2",
								Branch: "Branch1",
								MR:     "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
							},
							state: NothingToCommit,
						},
						"2": {
							ref: git.StackRef{
								SHA:    "2",
								Prev:   "1",
								Next:   "",
								Branch: "Branch2",
								MR:     "http://gitlab.com/stack_guy/stackproject/-/merge_requests/2",
							},
							state: NothingToCommit,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()

				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(
						pid any,
						opts *gitlab.ListProjectMergeRequestsOptions,
						options ...gitlab.RequestOptionFunc,
					) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								SourceBranch: *opts.SourceBranch,
								State:        "opened",
							},
						}, nil, nil
					}).Times(2)

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", gomock.Any(), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:    25,
							IID:   25,
							State: "opened",
						},
					}, nil, nil).Times(2)
			},
		},

		{
			name: "skip-push logs only modified and downstream rebased branches",
			args: args{
				stack: SyncScenario{
					title:               "skip push cascade logging",
					skipPush:            true,
					pushNeeded:          true,
					wantSkippedBranches: []string{"Branch2", "Branch3"},
					refs: map[string]TestRef{
						"1": {
							ref: git.StackRef{
								SHA:    "1",
								Prev:   "",
								Next:   "2",
								Branch: "Branch1",
								MR:     "http://gitlab.com/stack_guy/stackproject/-/merge_requests/1",
							},
							state: NothingToCommit,
						},
						"2": {
							ref: git.StackRef{
								SHA:    "2",
								Prev:   "1",
								Next:   "3",
								Branch: "Branch2",
								MR:     "http://gitlab.com/stack_guy/stackproject/-/merge_requests/2",
							},
							state: BranchHasDiverged,
						},
						"3": {
							ref: git.StackRef{
								SHA:    "3",
								Prev:   "2",
								Next:   "",
								Branch: "Branch3",
								MR:     "http://gitlab.com/stack_guy/stackproject/-/merge_requests/3",
							},
							state: BranchHasDiverged,
						},
					},
				},
			},
			setupMocks: func(t *testing.T, testClient *gitlabtesting.TestClient) {
				t.Helper()

				testClient.MockUsers.EXPECT().
					CurrentUser(gomock.Any()).
					Return(&gitlab.User{Username: "stack_guy"}, nil, nil)

				testClient.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("stack_guy/stackproject", gomock.Any()).
					DoAndReturn(func(
						pid any,
						opts *gitlab.ListProjectMergeRequestsOptions,
						options ...gitlab.RequestOptionFunc,
					) ([]*gitlab.BasicMergeRequest, *gitlab.Response, error) {
						return []*gitlab.BasicMergeRequest{
							{
								ID:           25,
								IID:          25,
								ProjectID:    3,
								SourceBranch: *opts.SourceBranch,
								State:        "opened",
							},
						}, nil, nil
					}).Times(3)

				testClient.MockMergeRequests.EXPECT().
					GetMergeRequest("stack_guy/stackproject", gomock.Any(), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{
							ID:    25,
							IID:   25,
							State: "opened",
						},
					}, nil, nil).Times(3)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			git.InitGitRepoWithCommit(t)

			testClient := gitlabtesting.NewTestClient(t)
			tc.setupMocks(t, testClient)

			ctrl := gomock.NewController(t)
			mockCmd := git_testing.NewMockGitRunner(ctrl)

			f, opts := setupTestFactory(t, testClient)

			stdout := &bytes.Buffer{}
			stderr := &bytes.Buffer{}
			opts.io.StdOut = stdout
			opts.io.StdErr = stderr

			// Set options from test case
			opts.noVerify = tc.args.stack.noVerify
			opts.skipPush = tc.args.stack.skipPush
			opts.updateBase = tc.args.stack.updateBase
			opts.skipMRCreation = tc.args.stack.skipMRCreation
			opts.assignees = tc.args.stack.assignees
			opts.labels = tc.args.stack.labels
			opts.reviewers = tc.args.stack.reviewers
			opts.template = tc.args.stack.template
			if tc.args.stack.templateContents != "" {
				templateDir := filepath.Join(".gitlab", "merge_request_templates")
				require.NoError(t, os.MkdirAll(templateDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(templateDir, opts.template+".md"), []byte(tc.args.stack.templateContents), 0o600))
			}

			err := git.SetCurrentStackTitle(tc.args.stack.title)
			require.NoError(t, err)

			createStack(t, tc.args.stack.title, tc.args.stack.refs)
			stack, err := git.GatherStackRefs(tc.args.stack.title)
			require.NoError(t, err)

			mockCmd.EXPECT().Git([]string{"fetch", "origin"})

			if tc.args.stack.updateBase {
				baseBranch := "main"
				if tc.args.stack.baseBranch != "" {
					baseBranch = tc.args.stack.baseBranch
					err := git.AddStackBaseBranch(tc.args.stack.title, tc.args.stack.baseBranch)
					require.NoError(t, err)
				} else {
					mockCmd.EXPECT().Git([]string{"remote", "show", "origin"}).Return("HEAD branch: main", nil)
				}

				mockCmd.EXPECT().Git([]string{"checkout", stack.Last().Branch})
				if tc.args.stack.rebaseError {
					mockCmd.EXPECT().Git([]string{"rebase", "--fork-point", "--update-refs", "origin/" + baseBranch}).
						Return("", fmt.Errorf("conflict"))
				} else {
					mockCmd.EXPECT().Git([]string{"rebase", "--fork-point", "--update-refs", "origin/" + baseBranch})
				}
			}

			if !tc.args.stack.rebaseError {
				for ref := range stack.Iter() {
					state := tc.args.stack.refs[ref.SHA].state

					mockCmd.EXPECT().Git([]string{"checkout", ref.Branch})
					mockCmd.EXPECT().Git([]string{"status", "-uno"}).Return(state, nil)

					switch state {
					case BranchIsBehind:
						mockCmd.EXPECT().Git([]string{"pull"}).Return(state, nil)

					case BranchHasDiverged:
						mockCmd.EXPECT().Git([]string{"checkout", stack.Last().Branch})
						mockCmd.EXPECT().Git([]string{"rebase", "--fork-point", "--update-refs", ref.Branch})

					case NothingToCommit:
					}

					if ref.MR == "" && !tc.args.stack.skipMRCreation && !tc.args.stack.skipPush {
						if ref.IsFirst() == true {
							if tc.args.stack.baseBranch != "" {
								err := git.AddStackBaseBranch(tc.args.stack.title, tc.args.stack.baseBranch)
								require.NoError(t, err)
								mockCmd.EXPECT().Git([]string{"ls-remote", "--exit-code", "--heads", "origin", tc.args.stack.baseBranch})
							} else {
								// this is to check for the default branch
								mockCmd.EXPECT().Git([]string{"remote", "show", "origin"}).Return("HEAD branch: main", nil)
								mockCmd.EXPECT().Git([]string{"ls-remote", "--exit-code", "--heads", "origin", "main"})
							}
						}

						// Build push command with --no-verify if noVerify is set
						pushCmd := []string{"push", "--set-upstream", "origin"}
						if tc.args.stack.noVerify {
							pushCmd = append(pushCmd, "--no-verify")
						}
						pushCmd = append(pushCmd, ref.Branch)
						mockCmd.EXPECT().
							GitWithIO(gomock.Any(), gomock.Any(), pushCmd).
							Return(nil)

					}
				}
			}

			if tc.args.stack.pushNeeded && !tc.args.stack.skipPush {
				command := []string{"push", "origin", "--force-with-lease"}
				if tc.args.stack.noVerify {
					command = append(command, "--no-verify")
				}
				command = append(command, stack.Branches()...)
				mockCmd.EXPECT().
					GitWithIO(gomock.Any(), gomock.Any(), command).
					Return(tc.args.stack.pushErr)
			}

			err = opts.run(t.Context(), f, mockCmd)

			if tc.wantErr {
				require.Error(t, err)
				if tc.wantErrMsg != "" {
					assert.Contains(t, err.Error(), tc.wantErrMsg)
				}
				if tc.wantErrIs != nil {
					require.ErrorIs(t, err, tc.wantErrIs)
				}
			} else {
				require.NoError(t, err)
			}

			const templateWarning = "[Warning] --template is ignored with --skip-push or --skip-mr-creation."
			if tc.wantTemplateWarning {
				assert.Contains(t, stderr.String(), templateWarning)
			} else {
				assert.NotContains(t, stderr.String(), templateWarning)
			}

			if tc.args.stack.pushNeeded && tc.args.stack.skipPush {
				stdoutText := stdout.String()
				assert.Contains(t, stdoutText, "Skipped pushing branches:")
				if len(tc.args.stack.wantSkippedBranches) > 0 {
					want := "Skipped pushing branches: \n  " +
						strings.Join(tc.args.stack.wantSkippedBranches, ", ")
					assert.Contains(t, stdout.String(), want)
				}
			}
		})
	}
}

func TestCreateMRStreamsFailedHookOutput(t *testing.T) {
	t.Parallel()

	ios, _, stdout, stderr := cmdtest.TestIOStreams()
	opts := &options{
		io:     ios,
		target: glrepo.TestProject("stack_guy", "stackproject"),
	}
	ref := &git.StackRef{SHA: "1", Branch: "feature-branch"}
	hookErr := errors.New("create hook rejected push")

	ctrl := gomock.NewController(t)
	mockGit := git_testing.NewMockGitRunner(ctrl)
	mockGit.EXPECT().
		GitWithIO(
			ios.StdOut,
			ios.StdErr,
			"push",
			"--set-upstream",
			git.DefaultRemote,
			ref.Branch,
		).
		DoAndReturn(func(out, errOut io.Writer, _ ...string) error {
			_, err := io.WriteString(out, "hook stdout: create rejected\n")
			require.NoError(t, err)
			_, err = io.WriteString(errOut, "hook stderr: create rejected\n")
			require.NoError(t, err)
			return hookErr
		})

	_, err := createMR(nil, opts, ref, mockGit)

	require.Error(t, err)
	require.ErrorIs(t, err, hookErr)
	assert.Contains(t, err.Error(), "error pushing branch")
	assert.Contains(t, stdout.String(), "hook stdout: create rejected")
	assert.Contains(t, stderr.String(), "hook stderr: create rejected")
}

func TestForcePushAllWithLeaseStreamsFailedHookOutput(t *testing.T) {
	t.Parallel()

	ios, _, stdout, stderr := cmdtest.TestIOStreams()
	opts := &options{io: ios}
	stack := &git.Stack{
		Title: "test-stack",
		Refs: map[string]git.StackRef{
			"1": {SHA: "1", Branch: "feature-branch"},
		},
	}
	hookErr := errors.New("force hook rejected push")

	ctrl := gomock.NewController(t)
	mockGit := git_testing.NewMockGitRunner(ctrl)
	mockGit.EXPECT().
		GitWithIO(
			ios.StdOut,
			ios.StdErr,
			"push",
			git.DefaultRemote,
			"--force-with-lease",
			"feature-branch",
		).
		DoAndReturn(func(out, errOut io.Writer, _ ...string) error {
			_, err := io.WriteString(out, "hook stdout: force rejected\n")
			require.NoError(t, err)
			_, err = io.WriteString(errOut, "hook stderr: force rejected\n")
			require.NoError(t, err)
			return hookErr
		})

	err := forcePushAllWithLease(opts, stack, mockGit)

	require.Error(t, err)
	require.ErrorIs(t, err, hookErr)
	assert.Contains(t, stdout.String(), "hook stdout: force rejected")
	assert.Contains(t, stderr.String(), "hook stderr: force rejected")
}

func TestForcePushAllWithLeaseStreamsSuccessfulOutputInOrder(t *testing.T) {
	t.Parallel()

	ios, _, stdout, stderr := cmdtest.TestIOStreams()
	opts := &options{io: ios}
	stack := &git.Stack{
		Title: "test-stack",
		Refs: map[string]git.StackRef{
			"1": {SHA: "1", Branch: "feature-branch"},
		},
	}

	ctrl := gomock.NewController(t)
	mockGit := git_testing.NewMockGitRunner(ctrl)
	mockGit.EXPECT().
		GitWithIO(
			ios.StdOut,
			ios.StdErr,
			"push",
			git.DefaultRemote,
			"--force-with-lease",
			"feature-branch",
		).
		DoAndReturn(func(out, errOut io.Writer, _ ...string) error {
			_, err := io.WriteString(out, "hook stdout: force accepted\n")
			require.NoError(t, err)
			_, err = io.WriteString(errOut, "hook stderr: force accepted\n")
			require.NoError(t, err)
			return nil
		})

	err := forcePushAllWithLease(opts, stack, mockGit)

	require.NoError(t, err)

	stdoutText := stdout.String()
	assert.Contains(t, stdoutText, "  feature-branch\nhook stdout: force accepted\n")

	updatingIndex := strings.Index(stdoutText, "Updating branches")
	hookIndex := strings.Index(stdoutText, "hook stdout: force accepted")
	successIndex := strings.Index(stdoutText, "Push succeeded")
	require.GreaterOrEqual(t, updatingIndex, 0)
	require.GreaterOrEqual(t, hookIndex, 0)
	require.GreaterOrEqual(t, successIndex, 0)
	assert.Greater(t, hookIndex, updatingIndex)
	assert.Greater(t, successIndex, hookIndex)

	assert.Equal(t, 1, strings.Count(stdoutText, "Updating branches"))
	assert.Equal(t, 1, strings.Count(stdoutText, "hook stdout: force accepted"))
	assert.Equal(t, 1, strings.Count(stdoutText, "Push succeeded"))
	assert.NotContains(t, stdoutText, "Push succeeded:")
	assert.NotContains(t, stdoutText, "Push succeeded\n\n")

	stderrText := stderr.String()
	assert.Equal(t, 1, strings.Count(stderrText, "hook stderr: force accepted"))
	assert.NotContains(t, stderrText, "Push succeeded")
}

func createStack(t *testing.T, title string, scenario map[string]TestRef) {
	t.Helper()
	_ = git.CheckoutNewBranch("main")

	for _, ref := range scenario {
		err := git.AddStackRefFile(title, ref.ref)
		require.NoError(t, err)

		err = git.CheckoutNewBranch(ref.ref.Branch)
		require.NoError(t, err)
	}
}
