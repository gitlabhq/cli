//go:build !integration

package list

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestCiList(t *testing.T) {
	t.Parallel()

	// GIVEN
	testClient := gitlabtesting.NewTestClient(t)

	createdAt1, _ := time.Parse(time.RFC3339, "2020-12-01T01:15:50.559Z")
	updatedAt1, _ := time.Parse(time.RFC3339, "2020-12-01T01:36:41.737Z")
	createdAt2, _ := time.Parse(time.RFC3339, "2020-11-30T18:20:47.571Z")
	updatedAt2, _ := time.Parse(time.RFC3339, "2020-11-30T18:39:40.092Z")

	testClient.MockPipelines.EXPECT().
		ListProjectPipelines("OWNER/REPO", gomock.Any()).
		Return([]*gitlab.PipelineInfo{
			{
				ID:        1,
				IID:       3,
				ProjectID: 5,
				SHA:       "c366255c71600e17519e802850ddcf7105d3cf66",
				Ref:       "refs/merge-requests/1107/merge",
				Status:    "success",
				Source:    "merge_request_event",
				CreatedAt: &createdAt1,
				UpdatedAt: &updatedAt1,
				WebURL:    "https://gitlab.com/OWNER/REPO/-/pipelines/710046436",
			},
			{
				ID:        2,
				IID:       4,
				ProjectID: 5,
				SHA:       "c9a7c0d9351cd1e71d1c2ad8277f3bc7e3c47d1f",
				Ref:       "main",
				Status:    "success",
				Source:    "push",
				CreatedAt: &createdAt2,
				UpdatedAt: &updatedAt2,
				WebURL:    "https://gitlab.com/OWNER/REPO/-/pipelines/709793838",
			},
		}, nil, nil)

	exec := cmdtest.SetupCmdForTest(
		t,
		NewCmdList,
		false,
		cmdtest.WithGitLabClient(testClient.Client),
	)

	// WHEN
	output, err := exec("")

	// THEN
	require.NoError(t, err)

	out := cmdtest.NormalizeRelativeYears(output.String())

	assert.Equal(t, heredoc.Doc(`
		Showing 2 pipelines on OWNER/REPO. (Page 1)

		State	IID	Ref	Created
		(success) • #1	(#3)	refs/merge-requests/1107/merge	(about X years ago)
		(success) • #2	(#4)	main	(about X years ago)

		`), out)
	assert.Empty(t, output.Stderr())
}

func TestCiListHeaderTotal(t *testing.T) {
	t.Parallel()

	pipes := []*gitlab.PipelineInfo{
		{ID: 1, IID: 3, Status: "success", Ref: "main"},
	}

	tests := []struct {
		name       string
		cli        string
		resp       *gitlab.Response
		wantHeader string
	}{
		{
			name:       "shows the total from the API",
			cli:        "--per-page 20 --page 17",
			resp:       &gitlab.Response{CurrentPage: 17, TotalPages: 17, TotalItems: 326},
			wantHeader: "Showing 1 of 326 pipelines on OWNER/REPO. (Page 17)\n",
		},
		{
			name:       "status filter shows the total from the API",
			cli:        "--status failed",
			resp:       &gitlab.Response{CurrentPage: 1, NextPage: 2, TotalPages: 4, TotalItems: 61},
			wantHeader: "Showing 1 of 61 failed pipelines on OWNER/REPO. (Page 1)\n",
		},
		{
			name:       "without a total from the API",
			cli:        "",
			resp:       &gitlab.Response{CurrentPage: 1, NextPage: 2},
			wantHeader: "Showing 1 pipeline on OWNER/REPO. (Page 1)\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			testClient := gitlabtesting.NewTestClient(t)
			testClient.MockPipelines.EXPECT().
				ListProjectPipelines("OWNER/REPO", gomock.Any()).
				Return(pipes, tt.resp, nil)

			exec := cmdtest.SetupCmdForTest(
				t,
				NewCmdList,
				false,
				cmdtest.WithGitLabClient(testClient.Client),
			)

			output, err := exec(tt.cli)
			require.NoError(t, err)

			assert.True(t, strings.HasPrefix(output.String(), tt.wantHeader), "got %q", output.String())
			assert.Empty(t, output.Stderr())
		})
	}
}

func TestCiListUpdatedDates(t *testing.T) {
	t.Parallel()

	daysFromNow := func(days int) func(time.Time) time.Time {
		return func(now time.Time) time.Time {
			return time.Date(now.Year(), now.Month(), now.Day()+days, 0, 0, 0, 0, time.Local)
		}
	}
	fixed := func(want time.Time) func(time.Time) time.Time {
		return func(time.Time) time.Time { return want }
	}

	tests := []struct {
		name       string
		cli        string
		wantAfter  func(time.Time) time.Time
		wantBefore func(time.Time) time.Time
	}{
		{
			name: "no date flags",
			cli:  "",
		},
		{
			name: "empty values mean no filter",
			cli:  `--updated-after "" --updated-before ""`,
		},
		{
			name:       "RFC 3339",
			cli:        "--updated-after 2019-03-15T08:00:00Z --updated-before 2019-03-16T08:00:00Z",
			wantAfter:  fixed(time.Date(2019, 3, 15, 8, 0, 0, 0, time.UTC)),
			wantBefore: fixed(time.Date(2019, 3, 16, 8, 0, 0, 0, time.UTC)),
		},
		{
			name:       "date without a time",
			cli:        "--updated-after 2026-10-01 --updated-before 2026-10-02",
			wantAfter:  fixed(time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local)),
			wantBefore: fixed(time.Date(2026, 10, 2, 0, 0, 0, 0, time.Local)),
		},
		{
			name:       "relative date with an equals sign",
			cli:        "--updated-after=-7d --updated-before=2w",
			wantAfter:  daysFromNow(-7),
			wantBefore: daysFromNow(14),
		},
		{
			name:       "relative date with a space",
			cli:        "--updated-after -7d --updated-before 2w",
			wantAfter:  daysFromNow(-7),
			wantBefore: daysFromNow(14),
		},
		{
			name:       "relative date with the shorthand flags",
			cli:        "-a -7d -b 2w",
			wantAfter:  daysFromNow(-7),
			wantBefore: daysFromNow(14),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				now := time.Now()

				testClient := gitlabtesting.NewTestClient(t)
				testClient.MockPipelines.EXPECT().
					ListProjectPipelines("OWNER/REPO", gomock.Any()).
					DoAndReturn(func(pid any, opts *gitlab.ListProjectPipelinesOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.PipelineInfo, *gitlab.Response, error) {
						if tt.wantAfter == nil {
							assert.Nil(t, opts.UpdatedAfter)
						} else {
							require.NotNil(t, opts.UpdatedAfter)
							assert.Equal(t, tt.wantAfter(now), *opts.UpdatedAfter)
						}
						if tt.wantBefore == nil {
							assert.Nil(t, opts.UpdatedBefore)
						} else {
							require.NotNil(t, opts.UpdatedBefore)
							assert.Equal(t, tt.wantBefore(now), *opts.UpdatedBefore)
						}
						return []*gitlab.PipelineInfo{}, &gitlab.Response{}, nil
					})

				exec := cmdtest.SetupCmdForTest(
					t,
					NewCmdList,
					false,
					cmdtest.WithGitLabClient(testClient.Client),
				)

				_, err := exec(tt.cli)
				require.NoError(t, err)
			})
		})
	}
}

func TestCiListUpdatedDates_invalidValue(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cli     string
		wantErr string
	}{
		{
			name:    "word",
			cli:     "--updated-after yesterday",
			wantErr: `invalid argument "yesterday" for "-a, --updated-after" flag: must be a date (YYYY-MM-DD), an RFC 3339 timestamp, or a relative date such as -7d, 2w, -1m, or 1y`,
		},
		{
			name:    "only spaces",
			cli:     `--updated-after "  "`,
			wantErr: `invalid argument "  " for "-a, --updated-after" flag: must be a date (YYYY-MM-DD), an RFC 3339 timestamp, or a relative date such as -7d, 2w, -1m, or 1y`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			exec := cmdtest.SetupCmdForTest(
				t,
				NewCmdList,
				false,
				cmdtest.WithGitLabClient(gitlabtesting.NewTestClient(t).Client),
			)

			_, err := exec(tt.cli)

			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCiListJSON(t *testing.T) {
	t.Parallel()

	// GIVEN
	testClient := gitlabtesting.NewTestClient(t)

	createdAt1, _ := time.Parse(time.RFC3339, "2024-02-11T18:55:08.793Z")
	updatedAt1, _ := time.Parse(time.RFC3339, "2024-02-11T18:56:07.777Z")
	createdAt2, _ := time.Parse(time.RFC3339, "2024-02-10T18:55:16.722Z")
	updatedAt2, _ := time.Parse(time.RFC3339, "2024-02-10T18:56:13.972Z")

	testClient.MockPipelines.EXPECT().
		ListProjectPipelines("OWNER/REPO", gomock.Any()).
		Return([]*gitlab.PipelineInfo{
			{
				ID:        1172622998,
				IID:       338,
				ProjectID: 37777023,
				Status:    "success",
				Source:    "schedule",
				Name:      "foo",
				Ref:       "#test#",
				SHA:       "3c890c11d784329052aa4ff63526dde2fa65b320",
				WebURL:    "https://gitlab.com/jay_mccure/test2target/-/pipelines/1172622998",
				UpdatedAt: &updatedAt1,
				CreatedAt: &createdAt1,
			},
			{
				ID:        1172086480,
				IID:       337,
				ProjectID: 37777023,
				Status:    "success",
				Source:    "schedule",
				Name:      "bar",
				Ref:       "#test#",
				SHA:       "3c890c11d784329052aa4ff63526dde2fa65b320",
				WebURL:    "https://gitlab.com/jay_mccure/test2target/-/pipelines/1172086480",
				UpdatedAt: &updatedAt2,
				CreatedAt: &createdAt2,
			},
		}, nil, nil)

	exec := cmdtest.SetupCmdForTest(
		t,
		NewCmdList,
		false,
		cmdtest.WithGitLabClient(testClient.Client),
	)

	// WHEN
	output, err := exec("-F json")

	// THEN
	require.NoError(t, err)

	expectedOut := `[
  {
    "id": 1172622998,
    "iid": 338,
    "project_id": 37777023,
    "status": "success",
    "source": "schedule",
    "name": "foo",
    "ref": "#test#",
    "sha": "3c890c11d784329052aa4ff63526dde2fa65b320",
    "web_url": "https://gitlab.com/jay_mccure/test2target/-/pipelines/1172622998",
    "updated_at": "2024-02-11T18:56:07.777Z",
    "created_at": "2024-02-11T18:55:08.793Z"
  },
  {
    "id": 1172086480,
    "iid": 337,
    "project_id": 37777023,
    "status": "success",
    "source": "schedule",
    "name": "bar",
    "ref": "#test#",
    "sha": "3c890c11d784329052aa4ff63526dde2fa65b320",
    "web_url": "https://gitlab.com/jay_mccure/test2target/-/pipelines/1172086480",
    "updated_at": "2024-02-10T18:56:13.972Z",
    "created_at": "2024-02-10T18:55:16.722Z"
  }
]`

	assert.JSONEq(t, expectedOut, output.String())
	assert.Empty(t, output.Stderr())
}
