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
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		args           string
		stdin          string
		tty            bool
		skipIssueFetch bool
		fetchNote      bool
		getNoteErr     error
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
			name:       "note not found at a terminal",
			args:       `1 12345`,
			tty:        true,
			fetchNote:  true,
			getNoteErr: errors.New("404 Not Found"),
			wantErr:    "failed to get note 12345 on issue #1: 404 Not Found",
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
			name:     "note URL",
			args:     `https://gitlab.com/OWNER/REPO/-/work_items/1#note_12345 --message "Corrected comment"`,
			wantBody: "Corrected comment",
		},
		{
			name:           "issue ID without a note ID",
			args:           `1 --message "x"`,
			skipIssueFetch: true,
			wantErr:        "missing note ID: pass <issue-id> <note-id>, or the comment's URL",
		},
		{
			name:           "URL without a note fragment",
			args:           `https://gitlab.com/OWNER/REPO/-/work_items/1 --message "x"`,
			skipIssueFetch: true,
			wantErr:        "has no #note_<id> fragment",
		},
		{
			name:           "merge request note URL",
			args:           `https://gitlab.com/OWNER/REPO/-/merge_requests/1#note_12345 --message "x"`,
			skipIssueFetch: true,
			wantErr:        "invalid issue format",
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

			if tc.fetchNote {
				testClient.MockNotes.EXPECT().
					GetIssueNote("OWNER/REPO", int64(1), int64(12345), gomock.Any()).
					Return(&gitlab.Note{Body: "Original comment"}, nil, tc.getNoteErr)
			}

			if tc.wantBody != "" {
				testClient.MockNotes.EXPECT().
					UpdateIssueNote("OWNER/REPO", int64(1), int64(12345), &gitlab.UpdateIssueNoteOptions{Body: new(tc.wantBody)}, gomock.Any()).
					Return(nil, nil, tc.updateErr)
			}

			exec := cmdtest.SetupCmdForTest(t, NewCmd, tc.tty,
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

func TestUpdate_EditorStartsWithCurrentBody(t *testing.T) {
	testClient := gitlabtesting.NewTestClient(t)
	testClient.MockIssues.EXPECT().
		GetIssue("OWNER/REPO", int64(1), gomock.Any()).
		Return(&gitlab.Issue{IID: 1}, nil, nil)
	testClient.MockNotes.EXPECT().
		GetIssueNote("OWNER/REPO", int64(1), int64(12345), gomock.Any()).
		Return(&gitlab.Note{Body: "Original comment"}, nil, nil)
	testClient.MockNotes.EXPECT().
		UpdateIssueNote("OWNER/REPO", int64(1), int64(12345), &gitlab.UpdateIssueNoteOptions{Body: new("Original comment edited")}, gomock.Any()).
		Return(nil, nil, nil)

	exec := cmdtest.SetupCmdForTest(t, NewCmd, true,
		cmdtest.WithGitLabClient(testClient.Client),
		cmdtest.WithApiClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client))),
		cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		cmdtest.WithConfig(config.NewFromString(`editor: sh -c 'printf " edited" >> "$0"'`)),
	)

	_, err := exec(`1 12345`)
	require.NoError(t, err)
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
