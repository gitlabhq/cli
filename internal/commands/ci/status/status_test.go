//go:build !integration

package status

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/ci/ciutils"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func Test_getPipelineWithFallback(t *testing.T) {
	tests := []struct {
		name           string
		setupMocks     func(*gitlabtesting.TestClient)
		branch         string
		wantPipeline   *gitlab.Pipeline
		wantErr        bool
		expectedErrMsg string
	}{
		{
			name:   "successfully gets latest pipeline",
			branch: "main",
			setupMocks: func(tc *gitlabtesting.TestClient) {
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
					Return(&gitlab.Pipeline{ID: 1, Status: "success"}, nil, nil)

				// Mock job check to verify pipeline has jobs
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
					Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil)
			},
			wantPipeline: &gitlab.Pipeline{ID: 1, Status: "success"},
			wantErr:      false,
		},
		{
			name:   "falls back to MR pipeline when branch pipeline has no jobs",
			branch: "feature",
			setupMocks: func(tc *gitlabtesting.TestClient) {
				// Latest pipeline found but has no jobs (e.g., external pipeline)
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("feature")}, gomock.Any()).
					Return(&gitlab.Pipeline{ID: 1, Status: "success"}, nil, nil)

				// Mock job check returns empty list
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
					Return([]*gitlab.Job{}, nil, nil)

				// Find and get MR
				tc.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("OWNER/REPO", gomock.Any()).
					Return([]*gitlab.BasicMergeRequest{{IID: 1}}, nil, nil)

				tc.MockMergeRequests.EXPECT().
					GetMergeRequest("OWNER/REPO", int64(1), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{IID: 1},
						HeadPipeline:      &gitlab.Pipeline{ID: 2, Status: "running"},
					}, nil, nil)

				tc.MockPipelines.EXPECT().
					GetPipeline("OWNER/REPO", int64(2), gomock.Any()).
					Return(&gitlab.Pipeline{
						ID:     2,
						Status: "running",
					}, nil, nil)
			},
			wantPipeline: &gitlab.Pipeline{ID: 2, Status: "running"},
			wantErr:      false,
		},
		{
			name:   "falls back to MR pipeline when latest not found",
			branch: "feature",
			setupMocks: func(tc *gitlabtesting.TestClient) {
				// Latest pipeline not found
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("feature")}, gomock.Any()).
					Return(nil, nil, errors.New("not found"))

				// Find and get MR
				tc.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("OWNER/REPO", gomock.Any()).
					Return([]*gitlab.BasicMergeRequest{{IID: 1}}, nil, nil)

				tc.MockMergeRequests.EXPECT().
					GetMergeRequest("OWNER/REPO", int64(1), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{IID: 1},
						HeadPipeline:      &gitlab.Pipeline{ID: 2, Status: "running"},
					}, nil, nil)

				tc.MockPipelines.EXPECT().
					GetPipeline("OWNER/REPO", int64(2), gomock.Any()).
					Return(&gitlab.Pipeline{
						ID:     2,
						Status: "running",
					}, nil, nil)
			},
			wantPipeline: &gitlab.Pipeline{ID: 2, Status: "running"},
			wantErr:      false,
		},
		{
			name:   "returns error when no pipeline found",
			branch: "feature",
			setupMocks: func(tc *gitlabtesting.TestClient) {
				// Latest pipeline not found
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("feature")}, gomock.Any()).
					Return(nil, nil, errors.New("not found"))

				// No MRs found
				tc.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("OWNER/REPO", gomock.Any()).
					Return([]*gitlab.BasicMergeRequest{}, nil, nil)
			},
			wantPipeline:   nil,
			wantErr:        true,
			expectedErrMsg: "no pipeline found for branch feature and failed to find associated merge request",
		},
		{
			name:   "returns error when MR has no pipeline",
			branch: "feature",
			setupMocks: func(tc *gitlabtesting.TestClient) {
				// Latest pipeline not found
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("feature")}, gomock.Any()).
					Return(nil, nil, errors.New("not found"))

				// Find MR but no pipeline
				tc.MockMergeRequests.EXPECT().
					ListProjectMergeRequests("OWNER/REPO", gomock.Any()).
					Return([]*gitlab.BasicMergeRequest{{IID: 1}}, nil, nil)
				tc.MockMergeRequests.EXPECT().
					GetMergeRequest("OWNER/REPO", int64(1), gomock.Any()).
					Return(&gitlab.MergeRequest{
						BasicMergeRequest: gitlab.BasicMergeRequest{IID: 1},
					}, nil, nil)
			},
			wantPipeline:   nil,
			wantErr:        true,
			expectedErrMsg: "no pipeline found. It might not exist yet",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := gitlabtesting.NewTestClient(t)
			tt.setupMocks(tc)

			// Create test IO streams
			ios, _, _, _ := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(false))

			pipeline, err := ciutils.GetPipelineWithFallback(t.Context(), tc.Client, "OWNER/REPO", tt.branch, ios)

			if tt.wantErr {
				require.Error(t, err)
				if tt.expectedErrMsg != "" {
					assert.Contains(t, err.Error(), tt.expectedErrMsg)
				}
				assert.Nil(t, pipeline)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantPipeline.ID, pipeline.ID)
			assert.Equal(t, tt.wantPipeline.Status, pipeline.Status)
		})
	}
}

func TestCiStatusCommand_NoPrompt(t *testing.T) {
	// Test that the command exits cleanly when NO_PROMPT is enabled
	// and doesn't hang waiting for user input
	tc := gitlabtesting.NewTestClient(t)

	// Mock calls in expected order
	gomock.InOrder(
		// Mock a finished pipeline so the command doesn't loop
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "success"}, nil, nil),

		// Mock job check in GetPipelineWithFallback
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

		// Mock jobs for the pipeline - need to handle pagination
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "success"},
			}, &gitlab.Response{NextPage: 0}, nil),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, true,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
		// Create custom option to disable prompts
		func(f *cmdtest.Factory) {
			f.IOStub.SetPrompt("true")
		},
	)

	// This should complete without hanging
	_, err := exec("")
	require.NoError(t, err)
}

func TestCiStatusCommand_WithPromptsEnabled_FinishedPipeline(t *testing.T) {
	// Test that the command shows pipeline status and exits cleanly
	// when dealing with a finished pipeline (no interactive prompts needed)
	tc := gitlabtesting.NewTestClient(t)

	// Mock calls in expected order
	gomock.InOrder(
		// Mock a finished pipeline
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "success"}, nil, nil),

		// Mock job check in GetPipelineWithFallback
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

		// Mock jobs for the pipeline - need to handle pagination
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "success"},
			}, &gitlab.Response{NextPage: 0}, nil),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	// This should complete without hanging since the pipeline is finished
	_, err := exec("")
	require.NoError(t, err)
}

func TestCiStatusCommand_JSONWithWait_Error(t *testing.T) {
	// Test that providing both `--output json` and `--wait`
	// returns the "--output json cannot be used with --live, --wait, or --compact flags" error.
	t.Parallel()

	tc := gitlabtesting.NewTestClient(t)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	_, err := exec("--output json --wait")
	require.Error(t, err)
	assert.EqualError(t, err, "--output json cannot be used with --live, --wait, or --compact flags")
}

func TestCiStatusCommand_Wait_NoPrompt(t *testing.T) {
	// Test that --wait disables prompting and exits cleanly on a finished pipeline.
	// This is the same as TestCiStatusCommand_NoPrompt, except using the --wait flag.
	tc := gitlabtesting.NewTestClient(t)

	gomock.InOrder(
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "success"}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "success"},
			}, &gitlab.Response{NextPage: 0}, nil),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, true,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	// This should complete without hanging. Unlike TestCiStatusCommand_NoPrompt,
	// prompting is disabled via the --wait flag rather than f.IOStub.SetPrompt.
	_, err := exec("--wait")
	require.NoError(t, err)
}

func Test_isLivePollableStatus(t *testing.T) {
	t.Parallel()

	// Source of truth: gitlab.BuildStateValue constants in client-go (types.go).
	// "manual" is excluded because polling won't progress it; "canceled" is excluded
	// because canceled pipelines don't transition back to running on their own —
	// the canceled-supersede check in the live loop handles the rebase case.
	tests := []struct {
		status string
		want   bool
	}{
		{"created", true},
		{"waiting_for_resource", true},
		{"preparing", true},
		{"pending", true},
		{"running", true},
		{"scheduled", true},
		{"canceling", true},
		{"success", false},
		{"failed", false},
		{"canceled", false},
		{"skipped", false},
		{"manual", false},
		{"", false},
		{"unknown_future_status", false},
	}

	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, isLivePollableStatus(tt.status))
		})
	}
}

func TestCiStatusCommand_Live_CanceledSuperseded(t *testing.T) {
	// Intentionally not t.Parallel(): the live path enters uilive.New(), which
	// writes to package-level globals in github.com/gosuri/uilive that the race
	// detector flags when multiple tests run concurrently.

	// When --live encounters a canceled pipeline AND a newer pipeline exists
	// for the branch (e.g. rebase auto-canceled the previous run), switch to
	// the new pipeline instead of exiting.
	tc := gitlabtesting.NewTestClient(t)

	gomock.InOrder(
		// Initial fetch: returns canceled pipeline ID=1.
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "canceled"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

		// Loop iteration 1: list jobs for the canceled pipeline.
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "canceled"},
			}, &gitlab.Response{NextPage: 0}, nil),

		// Canceled-supersede check: a newer pipeline now exists for the branch.
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 2, Status: "success"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any()).
			Return([]*gitlab.Job{{ID: 2, Name: "test"}}, nil, nil),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	_, err := exec("--live")
	require.NoError(t, err)
	// gomock.InOrder above asserts that the canceled-supersede check re-queried
	// for the latest pipeline after seeing the canceled status.
}

func TestCiStatusCommand_Live_CanceledNoNewerPipeline(t *testing.T) {
	// Intentionally not t.Parallel(): see comment in
	// TestCiStatusCommand_Live_CanceledSuperseded.

	// When --live encounters a canceled pipeline and no newer pipeline exists
	// for the branch, exit cleanly instead of looping forever.
	tc := gitlabtesting.NewTestClient(t)

	gomock.InOrder(
		// Initial fetch: returns canceled pipeline ID=1.
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "canceled"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

		// Loop iteration 1: list jobs.
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "canceled"},
			}, &gitlab.Response{NextPage: 0}, nil),

		// Canceled-supersede check: same ID returned, so we exit.
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "canceled"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	_, err := exec("--live")
	require.NoError(t, err)
}

func TestCiStatusCommand_Live_RefreshesMRPipelineByID(t *testing.T) {
	// Intentionally not t.Parallel(): see comment in
	// TestCiStatusCommand_Live_CanceledSuperseded.

	// The branch has no pipeline, so the first lookup falls back to the merge
	// request. Each refresh after that gets the pipeline by ID only.
	tc := gitlabtesting.NewTestClient(t)

	gomock.InOrder(
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("feature")}, gomock.Any()).
			Return(nil, nil, errors.New("not found")),
		tc.MockMergeRequests.EXPECT().
			ListProjectMergeRequests("OWNER/REPO", gomock.Any()).
			Return([]*gitlab.BasicMergeRequest{{IID: 1}}, nil, nil),
		tc.MockMergeRequests.EXPECT().
			GetMergeRequest("OWNER/REPO", int64(1), gomock.Any()).
			Return(&gitlab.MergeRequest{
				BasicMergeRequest: gitlab.BasicMergeRequest{IID: 1},
				HeadPipeline:      &gitlab.Pipeline{ID: 2, Status: "running"},
			}, nil, nil),
		tc.MockPipelines.EXPECT().
			GetPipeline("OWNER/REPO", int64(2), gomock.Any()).
			Return(&gitlab.Pipeline{ID: 2, Status: "running"}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "running"},
			}, &gitlab.Response{NextPage: 0}, nil),
		tc.MockPipelines.EXPECT().
			GetPipeline("OWNER/REPO", int64(2), gomock.Any()).
			Return(&gitlab.Pipeline{ID: 2, Status: "success"}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "success"},
			}, &gitlab.Response{NextPage: 0}, nil),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("feature"),
	)

	_, err := exec("--live")
	require.NoError(t, err)
}

func TestCiStatusCommand_Live_KeepsWatchingPipelineWhenNewerOneStarts(t *testing.T) {
	tests := []struct {
		name              string
		allowLatestLookup bool
	}{
		{name: "latest pipeline is not looked up after startup", allowLatestLookup: false},
		{name: "newer latest pipeline is ignored", allowLatestLookup: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := gitlabtesting.NewTestClient(t)

			gomock.InOrder(
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
					Return(&gitlab.Pipeline{ID: 1, Status: "running"}, nil, nil),
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
					Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
					Return([]*gitlab.Job{
						{ID: 1, Name: "test", Stage: "test", Status: "running"},
					}, &gitlab.Response{NextPage: 0}, nil),
				tc.MockPipelines.EXPECT().
					GetPipeline("OWNER/REPO", int64(1), gomock.Any()).
					Return(&gitlab.Pipeline{ID: 1, Status: "running"}, nil, nil),

				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
					Return([]*gitlab.Job{
						{ID: 1, Name: "test", Stage: "test", Status: "running"},
					}, &gitlab.Response{NextPage: 0}, nil),
				tc.MockPipelines.EXPECT().
					GetPipeline("OWNER/REPO", int64(1), gomock.Any()).
					Return(&gitlab.Pipeline{ID: 1, Status: "success"}, nil, nil),

				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
					Return([]*gitlab.Job{
						{ID: 1, Name: "test", Stage: "test", Status: "success"},
					}, &gitlab.Response{NextPage: 0}, nil),
			)

			latestLookup := tc.MockPipelines.EXPECT().
				GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
				Return(&gitlab.Pipeline{ID: 2, Status: "running"}, nil, nil)
			if tt.allowLatestLookup {
				latestLookup.AnyTimes()
			} else {
				latestLookup.Times(0)
			}
			tc.MockPipelines.EXPECT().
				GetPipeline("OWNER/REPO", int64(2), gomock.Any()).
				Times(0)

			exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
				cmdtest.WithGitLabClient(tc.Client),
				cmdtest.WithBranch("main"),
			)

			_, err := exec("--live")
			require.NoError(t, err)
		})
	}
}

func TestCiStatusCommand_Live_RefreshError(t *testing.T) {
	// Intentionally not t.Parallel(): see comment in
	// TestCiStatusCommand_Live_CanceledSuperseded.
	tc := gitlabtesting.NewTestClient(t)

	gomock.InOrder(
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "running"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "running"},
			}, &gitlab.Response{NextPage: 0}, nil),
		tc.MockPipelines.EXPECT().
			GetPipeline("OWNER/REPO", int64(1), gomock.Any()).
			Return(nil, nil, errors.New("500 Internal Server Error")),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	_, err := exec("--live")
	require.EqualError(t, err, "500 Internal Server Error")
}

func TestCiStatusCommand_Live_CanceledSupersededRefreshesNewPipeline(t *testing.T) {
	// Intentionally not t.Parallel(): see comment in
	// TestCiStatusCommand_Live_CanceledSuperseded.

	// After switching to the newer pipeline, the refresh must use its ID, not
	// the canceled one's.
	tc := gitlabtesting.NewTestClient(t)

	gomock.InOrder(
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "canceled"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "canceled"},
			}, &gitlab.Response{NextPage: 0}, nil),

		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 2, Status: "running"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any()).
			Return([]*gitlab.Job{{ID: 2, Name: "test"}}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 2, Name: "test", Stage: "test", Status: "running"},
			}, &gitlab.Response{NextPage: 0}, nil),
		tc.MockPipelines.EXPECT().
			GetPipeline("OWNER/REPO", int64(2), gomock.Any()).
			Return(&gitlab.Pipeline{ID: 2, Status: "success"}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 2, Name: "test", Stage: "test", Status: "success"},
			}, &gitlab.Response{NextPage: 0}, nil),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	_, err := exec("--live")
	require.NoError(t, err)
}

func TestCiStatusCommand_Live_CancelingSwitchesToNewerPipelineOnceCanceled(t *testing.T) {
	tc := gitlabtesting.NewTestClient(t)

	gomock.InOrder(
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "canceling"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "canceling"},
			}, &gitlab.Response{NextPage: 0}, nil),
		tc.MockPipelines.EXPECT().
			GetPipeline("OWNER/REPO", int64(1), gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "canceled"}, nil, nil),

		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "canceled"},
			}, &gitlab.Response{NextPage: 0}, nil),
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 2, Status: "success"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any()).
			Return([]*gitlab.Job{{ID: 2, Name: "test"}}, nil, nil),
	)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	_, err := exec("--live")
	require.NoError(t, err)
}

func TestCiStatus_JSON(t *testing.T) {
	t.Parallel()

	tc := gitlabtesting.NewTestClient(t)

	// Mock a finished pipeline
	tc.MockPipelines.EXPECT().
		GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
		Return(&gitlab.Pipeline{ID: 1, Status: "success", Ref: "main"}, nil, nil)

	// Mock job check in GetPipelineWithFallback
	tc.MockJobs.EXPECT().
		ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
		Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil)

	// Mock jobs for the pipeline with pagination
	tc.MockJobs.EXPECT().
		ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
		Return([]*gitlab.Job{
			{ID: 1, Name: "test", Stage: "test", Status: "success"},
		}, &gitlab.Response{NextPage: 0}, nil)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	out, err := exec("--output json")
	require.NoError(t, err)

	assert.Contains(t, out.String(), `"id":1`)
	assert.Contains(t, out.String(), `"status":"success"`)
	assert.Contains(t, out.String(), `"jobs"`)
	assert.Empty(t, out.Stderr())
}

func TestCiStatusCommand_FailOnManual(t *testing.T) {
	// Intentionally not t.Parallel(): the loop uses uilive, which writes to package-level globals.
	blockingJob := &gitlab.Job{ID: 1, Name: "deploy", Stage: "deploy", Status: "manual", AllowFailure: false}
	optionalJob := &gitlab.Job{ID: 2, Name: "qa", Stage: "test", Status: "manual", AllowFailure: true}

	tests := []struct {
		name           string
		flags          string
		pipelineStatus string
		jobs           []*gitlab.Job
		wantErr        error
		wantStderr     []string
		wantNoStderr   bool
		wantNoHeader   bool
	}{
		{
			name:           "flag not set, blocking",
			flags:          "--wait",
			pipelineStatus: "manual",
			jobs:           []*gitlab.Job{blockingJob},
			wantNoStderr:   true,
		},
		{
			name:           "blocking, blocking and optional",
			flags:          "--wait --fail-on-manual blocking",
			pipelineStatus: "manual",
			jobs:           []*gitlab.Job{optionalJob, blockingJob},
			wantErr:        cmdutils.SilentError,
			wantStderr:     []string{"• deploy [deploy] (blocking)", "• qa [test] (optional)"},
		},
		{
			name:           "blocking, optional only",
			flags:          "--wait --fail-on-manual blocking",
			pipelineStatus: "success",
			jobs:           []*gitlab.Job{optionalJob},
			wantStderr:     []string{"• qa [test] (optional)"},
		},
		{
			name:           "blocking, none",
			flags:          "--wait --fail-on-manual blocking",
			pipelineStatus: "success",
			jobs:           []*gitlab.Job{{ID: 3, Name: "build", Stage: "build", Status: "success"}},
			wantNoStderr:   true,
		},
		{
			name:           "all, blocking",
			flags:          "--wait --fail-on-manual all",
			pipelineStatus: "manual",
			jobs:           []*gitlab.Job{blockingJob},
			wantErr:        cmdutils.SilentError,
			wantStderr:     []string{"• deploy [deploy] (blocking)"},
		},
		{
			name:           "all, optional only",
			flags:          "--wait --fail-on-manual all",
			pipelineStatus: "success",
			jobs:           []*gitlab.Job{optionalJob},
			wantErr:        cmdutils.SilentError,
			wantStderr:     []string{"• qa [test] (optional)"},
		},
		{
			name:           "all, none",
			flags:          "--wait --fail-on-manual all",
			pipelineStatus: "success",
			jobs:           []*gitlab.Job{{ID: 3, Name: "build", Stage: "build", Status: "success"}},
			wantNoStderr:   true,
		},
		{
			name:           "all, canceled",
			flags:          "--wait --fail-on-manual all",
			pipelineStatus: "canceled",
			jobs:           []*gitlab.Job{optionalJob},
			wantNoStderr:   true,
		},
		{
			name:           "all, skipped",
			flags:          "--wait --fail-on-manual all",
			pipelineStatus: "skipped",
			jobs:           []*gitlab.Job{optionalJob},
			wantNoStderr:   true,
		},
		{
			name:           "blocking, manual pipeline without listed blocking job",
			flags:          "--wait --fail-on-manual blocking",
			pipelineStatus: "manual",
			jobs:           []*gitlab.Job{optionalJob},
			wantErr:        cmdutils.SilentError,
			wantStderr:     []string{"• qa [test] (optional)", "Pipeline is blocked by an unlisted manual action."},
		},
		{
			name:           "all, manual pipeline without any listed manual job",
			flags:          "--wait --fail-on-manual all",
			pipelineStatus: "manual",
			jobs:           []*gitlab.Job{{ID: 3, Name: "build", Stage: "build", Status: "success"}},
			wantErr:        cmdutils.SilentError,
			wantStderr:     []string{"Pipeline is blocked by an unlisted manual action."},
			wantNoHeader:   true,
		},
		{
			name:           "blocking, one-shot",
			flags:          "--fail-on-manual blocking",
			pipelineStatus: "manual",
			jobs:           []*gitlab.Job{blockingJob},
			wantErr:        cmdutils.SilentError,
			wantStderr:     []string{"• deploy [deploy] (blocking)"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tc := gitlabtesting.NewTestClient(t)

			pipeline := &gitlab.Pipeline{ID: 1, Status: tt.pipelineStatus}
			calls := []any{
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
					Return(pipeline, nil, nil),
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
					Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
					Return(tt.jobs, &gitlab.Response{NextPage: 0}, nil),
			}
			if tt.pipelineStatus == "canceled" {
				calls = append(calls,
					tc.MockPipelines.EXPECT().
						GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
						Return(pipeline, nil, nil),
					tc.MockJobs.EXPECT().
						ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
						Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),
				)
			}
			gomock.InOrder(calls...)

			exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
				cmdtest.WithGitLabClient(tc.Client),
				cmdtest.WithBranch("main"),
			)

			out, err := exec(tt.flags)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			if tt.wantNoStderr {
				assert.Empty(t, out.Stderr())
				return
			}
			if !tt.wantNoHeader {
				assert.Contains(t, out.Stderr(), "Manual jobs that did not run:")
			}
			last := -1
			for _, want := range tt.wantStderr {
				idx := strings.Index(out.Stderr(), want)
				require.GreaterOrEqual(t, idx, 0, "missing %q in %q", want, out.Stderr())
				assert.Greater(t, idx, last, "%q is out of order", want)
				last = idx
			}
		})
	}
}

func setupFailOnManualSuperseded(t *testing.T, finalJobs func(tc *gitlabtesting.TestClient) any) cmdtest.CmdExecFunc {
	t.Helper()

	tc := gitlabtesting.NewTestClient(t)

	gomock.InOrder(
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 1, Status: "canceled"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any()).
			Return([]*gitlab.Job{{ID: 1, Name: "test"}}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 1, Name: "test", Stage: "test", Status: "canceled"},
			}, &gitlab.Response{NextPage: 0}, nil),
		tc.MockPipelines.EXPECT().
			GetLatestPipeline("OWNER/REPO", &gitlab.GetLatestPipelineOptions{Ref: new("main")}, gomock.Any()).
			Return(&gitlab.Pipeline{ID: 2, Status: "manual"}, nil, nil),
		tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any()).
			Return([]*gitlab.Job{{ID: 2, Name: "test"}}, nil, nil),
		finalJobs(tc),
	)

	return cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)
}

func TestCiStatusCommand_FailOnManual_Superseded(t *testing.T) {
	// Intentionally not t.Parallel(): see TestCiStatusCommand_FailOnManual.
	exec := setupFailOnManualSuperseded(t, func(tc *gitlabtesting.TestClient) any {
		return tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Job{
				{ID: 3, Name: "deploy", Stage: "deploy", Status: "manual", AllowFailure: false},
			}, &gitlab.Response{NextPage: 0}, nil)
	})

	out, err := exec("--live --fail-on-manual blocking")
	require.ErrorIs(t, err, cmdutils.SilentError)
	assert.Contains(t, out.Stderr(), "• deploy [deploy] (blocking)")
}

func TestCiStatusCommand_FailOnManual_SupersededFetchError(t *testing.T) {
	// Intentionally not t.Parallel(): see TestCiStatusCommand_FailOnManual.
	fetchErr := errors.New("boom")
	exec := setupFailOnManualSuperseded(t, func(tc *gitlabtesting.TestClient) any {
		return tc.MockJobs.EXPECT().
			ListPipelineJobs("OWNER/REPO", int64(2), gomock.Any(), gomock.Any()).
			Return(nil, nil, fetchErr)
	})

	_, err := exec("--live --fail-on-manual blocking")
	require.ErrorIs(t, err, fetchErr)
}

func TestCiStatusCommand_FailOnManual_InvalidValue(t *testing.T) {
	t.Parallel()

	tc := gitlabtesting.NewTestClient(t)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	_, err := exec("--wait --fail-on-manual later")
	require.ErrorContains(t, err, "must be one of")
}

func TestCiStatusCommand_FailOnManual_JSON_Error(t *testing.T) {
	t.Parallel()

	tc := gitlabtesting.NewTestClient(t)

	exec := cmdtest.SetupCmdForTest(t, NewCmdStatus, false,
		cmdtest.WithGitLabClient(tc.Client),
		cmdtest.WithBranch("main"),
	)

	_, err := exec("--output json --fail-on-manual blocking")
	require.Error(t, err)
	assert.EqualError(t, err, "--output json cannot be used with --fail-on-manual")
}
