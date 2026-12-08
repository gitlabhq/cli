//go:build !integration

package update

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		args           string
		stdin          string
		skipIssueFetch bool
		wantBody       string
		updateErr      error
		wantErr        string
	}{
		{
			name:     "message flag",
			args:     `1 12345 --message "Corrected comment"`,
			wantBody: "Corrected comment",
		},
		{
			name:     "body from stdin",
			args:     `1 12345`,
			stdin:    "Piped comment\n",
			wantBody: "Piped comment",
		},
		{
			name:    "empty body",
			args:    `1 12345`,
			wantErr: "aborted: note is empty",
		},
		{
			name:    "empty message flag",
			args:    `1 12345 --message ""`,
			stdin:   "Piped comment\n",
			wantErr: "aborted: note is empty",
		},
		{
			name:           "non-numeric note ID",
			args:           `1 abc --message "x"`,
			skipIssueFetch: true,
			wantErr:        `invalid note ID: "abc"`,
		},
		{
			name:           "zero note ID",
			args:           `1 0 --message "x"`,
			skipIssueFetch: true,
			wantErr:        `invalid note ID: "0"`,
		},
		{
			name:      "update fails",
			args:      `1 12345 --message "x"`,
			wantBody:  "x",
			updateErr: errors.New("403 Forbidden"),
			wantErr:   "failed to update note 12345 on issue #1: 403 Forbidden",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			testClient := gitlabtesting.NewTestClient(t)

			if !tc.skipIssueFetch {
				testClient.MockIssues.EXPECT().
					GetIssue("OWNER/REPO", int64(1), gomock.Any()).
					Return(&gitlab.Issue{IID: 1, WebURL: "https://gitlab.com/OWNER/REPO/-/issues/1"}, nil, nil)
			}

			if tc.wantBody != "" {
				testClient.MockNotes.EXPECT().
					UpdateIssueNote("OWNER/REPO", int64(1), int64(12345), &gitlab.UpdateIssueNoteOptions{Body: new(tc.wantBody)}, gomock.Any()).
					Return(nil, nil, tc.updateErr)
			}

			exec := cmdtest.SetupCmdForTest(t, NewCmd, false,
				cmdtest.WithGitLabClient(testClient.Client),
				cmdtest.WithApiClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client))),
				cmdtest.WithBaseRepo("OWNER", "REPO", ""),
				cmdtest.WithStdin(tc.stdin),
			)

			output, err := exec(tc.args)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "https://gitlab.com/OWNER/REPO/-/issues/1#note_12345\n", output.String())
		})
	}
}

func TestUpdate_IssueURLOnAnotherHost(t *testing.T) {
	t.Parallel()

	baseClient := gitlabtesting.NewTestClient(t)
	urlClient := gitlabtesting.NewTestClient(t)

	urlClient.MockIssues.EXPECT().
		GetIssue("group/project", int64(7), gomock.Any()).
		Return(&gitlab.Issue{IID: 7, WebURL: "https://gitlab.example.com/group/project/-/issues/7"}, nil, nil)
	urlClient.MockNotes.EXPECT().
		UpdateIssueNote("group/project", int64(7), int64(12345), &gitlab.UpdateIssueNoteOptions{Body: new("Corrected comment")}, gomock.Any()).
		Return(nil, nil, nil)

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false,
		cmdtest.WithGitLabClient(baseClient.Client),
		cmdtest.WithApiClientFunc(func(repoHost string) (*api.Client, error) {
			assert.Equal(t, "gitlab.example.com", repoHost)
			return cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(urlClient.Client)), nil
		}),
		cmdtest.WithBaseRepo("OWNER", "REPO", ""),
	)

	output, err := exec(`https://gitlab.example.com/group/project/-/issues/7 12345 --message "Corrected comment"`)
	require.NoError(t, err)
	assert.Equal(t, "https://gitlab.example.com/group/project/-/issues/7#note_12345\n", output.String())
}
