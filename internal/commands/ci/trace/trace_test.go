//go:build !integration

package trace

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestCiTrace(t *testing.T) {
	t.Parallel()

	// Response indicating last page
	lastPageResponse := &gitlab.Response{
		Response: &http.Response{StatusCode: http.StatusOK},
		NextPage: 0,
	}

	type testCase struct {
		name          string
		args          string
		expectedOut   string
		expectedError string
		setupMock     func(tc *gitlabtesting.TestClient)
	}

	tests := []testCase{
		{
			name:        "when trace for job-id is requested",
			args:        "1122",
			expectedOut: "\nGetting job trace...\nShowing logs for lint job #1122.\nLorem ipsum",
			setupMock: func(tc *gitlabtesting.TestClient) {
				tc.MockJobs.EXPECT().
					GetJob("OWNER/REPO", int64(1122), gomock.Any()).
					Return(&gitlab.Job{
						ID:     1122,
						Name:   "lint",
						Status: "success",
					}, nil, nil)

				tc.MockJobs.EXPECT().
					GetTraceFile("OWNER/REPO", int64(1122), gomock.Any()).
					Return(bytes.NewReader([]byte("Lorem ipsum")), nil, nil)
			},
		},
		{
			name:          "when trace for job-id is requested and getTrace throws error",
			args:          "1122",
			expectedError: "failed to find job",
			expectedOut:   "\nGetting job trace...\nShowing logs for lint job #1122.\n",
			setupMock: func(tc *gitlabtesting.TestClient) {
				tc.MockJobs.EXPECT().
					GetJob("OWNER/REPO", int64(1122), gomock.Any()).
					Return(&gitlab.Job{
						ID:     1122,
						Name:   "lint",
						Status: "success",
					}, nil, nil)

				forbiddenResponse := &gitlab.Response{Response: &http.Response{StatusCode: http.StatusForbidden}}
				tc.MockJobs.EXPECT().
					GetTraceFile("OWNER/REPO", int64(1122), gomock.Any()).
					Return(nil, forbiddenResponse, fmt.Errorf("GET https://gitlab.com/api/v4/projects/OWNER%%2FREPO/jobs/1122/trace: 403"))
			},
		},
		{
			name:          "when trace for job-id is requested and getJob throws error",
			args:          "1122",
			expectedError: "failed to find job",
			expectedOut:   "\nGetting job trace...\n",
			setupMock: func(tc *gitlabtesting.TestClient) {
				forbiddenResponse := &gitlab.Response{Response: &http.Response{StatusCode: http.StatusForbidden}}
				tc.MockJobs.EXPECT().
					GetJob("OWNER/REPO", int64(1122), gomock.Any()).
					Return(nil, forbiddenResponse, fmt.Errorf("GET https://gitlab.com/api/v4/projects/OWNER%%2FREPO/jobs/1122: 403"))
			},
		},
		{
			name:        "when trace for job-name is requested",
			args:        "lint -b main -p 123",
			expectedOut: "\nGetting job trace...\nShowing logs for lint job #1122.\nLorem ipsum",
			setupMock: func(tc *gitlabtesting.TestClient) {
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(123), gomock.Any(), gomock.Any()).
					Return([]*gitlab.Job{
						{
							ID:     1122,
							Name:   "lint",
							Status: "failed",
						},
						{
							ID:     1124,
							Name:   "publish",
							Status: "failed",
						},
					}, lastPageResponse, nil)

				tc.MockJobs.EXPECT().
					GetJob("OWNER/REPO", int64(1122), gomock.Any()).
					Return(&gitlab.Job{
						ID:     1122,
						Name:   "lint",
						Status: "success",
					}, nil, nil)

				tc.MockJobs.EXPECT().
					GetTraceFile("OWNER/REPO", int64(1122), gomock.Any()).
					Return(bytes.NewReader([]byte("Lorem ipsum")), nil, nil)
			},
		},
		{
			name:        "when trace for job-name and last pipeline is requested",
			args:        "lint -b main",
			expectedOut: "\nGetting job trace...\nShowing logs for lint job #1122.\nLorem ipsum",
			setupMock: func(tc *gitlabtesting.TestClient) {
				// GetPipelineWithFallback tries GetLatestPipeline first
				tc.MockPipelines.EXPECT().
					GetLatestPipeline("OWNER/REPO", gomock.Any(), gomock.Any()).
					Return(&gitlab.Pipeline{
						ID: 123,
					}, nil, nil)
				// Check if pipeline has jobs
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(123), gomock.Any()).
					Return([]*gitlab.Job{
						{ID: 1, Name: "test"},
					}, nil, nil)

				// GetJobId lists all jobs for the pipeline
				tc.MockJobs.EXPECT().
					ListPipelineJobs("OWNER/REPO", int64(123), gomock.Any(), gomock.Any()).
					Return([]*gitlab.Job{
						{
							ID:     1122,
							Name:   "lint",
							Status: "failed",
						},
						{
							ID:     1124,
							Name:   "publish",
							Status: "failed",
						},
					}, lastPageResponse, nil)

				tc.MockJobs.EXPECT().
					GetJob("OWNER/REPO", int64(1122), gomock.Any()).
					Return(&gitlab.Job{
						ID:     1122,
						Name:   "lint",
						Status: "success",
					}, nil, nil)

				tc.MockJobs.EXPECT().
					GetTraceFile("OWNER/REPO", int64(1122), gomock.Any()).
					Return(bytes.NewReader([]byte("Lorem ipsum")), nil, nil)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// GIVEN
			testClient := gitlabtesting.NewTestClient(t)
			tc.setupMock(testClient)

			exec := cmdtest.SetupCmdForTest(
				t,
				NewCmdTrace,
				false,
				cmdtest.WithGitLabClient(testClient.Client),
			)

			// WHEN
			output, err := exec(tc.args)

			// THEN
			if tc.expectedError == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedError)
			}

			assert.Equal(t, tc.expectedOut, output.String())
			assert.Empty(t, output.Stderr())
		})
	}
}

func TestCiTrace_JobURL(t *testing.T) {
	t.Parallel()

	for _, host := range []string{"gitlab.com", "gitlab.example.com:8443"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			tc := gitlabtesting.NewTestClient(t)
			gomock.InOrder(
				tc.MockJobs.EXPECT().GetJob("group/subgroup/project", int64(1122), gomock.Any()).
					Return(&gitlab.Job{ID: 1122, Name: "lint", Status: "success"}, nil, nil),
				tc.MockJobs.EXPECT().GetTraceFile("group/subgroup/project", int64(1122), gomock.Any()).
					Return(bytes.NewReader([]byte("job output")), nil, nil),
			)
			exec := cmdtest.SetupCmdForTest(t, NewCmdTrace, false,
				cmdtest.WithBaseRepoError(errors.New("not a git repository")),
				cmdtest.WithGitLabClientError(errors.New("wrong host")),
				cmdtest.WithBranchError(errors.New("detached HEAD")),
				cmdtest.WithApiClientFunc(func(gotHost string) (*api.Client, error) {
					require.Equal(t, host, gotHost)
					return cmdtest.NewTestApiClient(t, nil, "", host, api.WithGitLabClient(tc.Client)), nil
				}),
			)
			out, err := exec("https://" + host + "/group/subgroup/project/-/jobs/1122?tab=trace#L10")
			require.NoError(t, err)
			assert.Equal(t, "\nGetting job trace...\nShowing logs for lint job #1122.\njob output", out.String())
			assert.Empty(t, out.Stderr())
		})
	}
}

func TestCiTrace_InvalidJobURL(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{
		"https://gitlab.com/group/project/-/pipelines/42",
		"https://gitlab.com/group/project/-/jobs/0",
		"https://gitlab.com/group/project/-/jobs/",
		"ftp://gitlab.com/group/project/-/jobs/42",
		"//gitlab.com/group/project/-/jobs/",
	} {
		t.Run(arg, func(t *testing.T) {
			t.Parallel()
			exec := cmdtest.SetupCmdForTest(t, NewCmdTrace, false)
			_, err := exec(arg)
			require.ErrorContains(t, err, "invalid job URL")
		})
	}
}

func TestCiTrace_JobURL_ConflictingFlags(t *testing.T) {
	t.Parallel()
	for _, args := range []string{
		"https://gitlab.com/group/project/-/jobs/42 --pipeline-id 42",
		"https://gitlab.com/group/project/-/jobs/42 --branch main",
	} {
		t.Run(args, func(t *testing.T) {
			t.Parallel()
			exec := cmdtest.SetupCmdForTest(t, NewCmdTrace, false)
			_, err := exec(args)
			require.ErrorContains(t, err, "cannot be used with")
		})
	}
}

func TestCiTrace_JobURL_ClientError(t *testing.T) {
	t.Parallel()
	wantErr := errors.New("cannot connect to URL host")
	exec := cmdtest.SetupCmdForTest(t, NewCmdTrace, false,
		cmdtest.WithApiClientFunc(func(string) (*api.Client, error) { return nil, wantErr }),
	)
	_, err := exec("https://gitlab.example.com/group/project/-/jobs/42")
	require.ErrorIs(t, err, wantErr)
	require.EqualError(t, err, "failed to connect to GitLab instance gitlab.example.com from URL (https://gitlab.example.com/group/project/-/jobs/42): cannot connect to URL host")
}
