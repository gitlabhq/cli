//go:build !integration

package note

import (
	"fmt"
	"net/http"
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

func Test_update_subcommand(t *testing.T) {
	t.Parallel()

	t.Run("update by note ID with message flag", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), nil, nil)

		testClient.MockDiscussions.EXPECT().
			UpdateMergeRequestDiscussionNote(
				"OWNER/REPO",
				int64(1),
				"abc12345deadbeef1234567890abcdef12345678",
				int64(100),
				gomock.Any(),
				gomock.Any(),
			).
			Return(&gitlab.Note{ID: 100}, nil, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		output, err := exec(`update 1 100 -m "Updated body"`)
		require.NoError(t, err)
		assert.Contains(t, output.String(), "https://gitlab.com/OWNER/REPO/merge_requests/1#note_100")
	})

	t.Run("update by note URL", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), nil, nil)

		testClient.MockDiscussions.EXPECT().
			UpdateMergeRequestDiscussionNote(
				"OWNER/REPO",
				int64(1),
				"abc12345deadbeef1234567890abcdef12345678",
				int64(100),
				gomock.Any(),
				gomock.Any(),
			).
			Return(&gitlab.Note{ID: 100}, nil, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		output, err := exec(`update https://gitlab.com/OWNER/REPO/-/merge_requests/1#note_100 -m "Updated body"`)
		require.NoError(t, err)
		assert.Contains(t, output.String(), "https://gitlab.com/OWNER/REPO/merge_requests/1#note_100")
	})

	t.Run("update by note URL on another host", func(t *testing.T) {
		t.Parallel()

		baseClient := gitlabtesting.NewTestClient(t)
		urlClient := gitlabtesting.NewTestClient(t)
		mockMR1InRepo(t, urlClient, "group/project")

		urlClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("group/project", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), nil, nil)

		urlClient.MockDiscussions.EXPECT().
			UpdateMergeRequestDiscussionNote(
				"group/project",
				int64(1),
				"abc12345deadbeef1234567890abcdef12345678",
				int64(100),
				gomock.Any(),
				gomock.Any(),
			).
			Return(&gitlab.Note{ID: 100}, nil, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(baseClient.Client),
			cmdtest.WithApiClientFunc(func(repoHost string) (*api.Client, error) {
				assert.Equal(t, "gitlab.example.com", repoHost)
				return cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(urlClient.Client)), nil
			}),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		output, err := exec(`update https://gitlab.example.com/group/project/-/merge_requests/1#note_100 -m "Updated body"`)
		require.NoError(t, err)
		assert.Contains(t, output.String(), "#note_100")
	})

	t.Run("issue note URL is rejected", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		_, err := exec(`update https://gitlab.com/OWNER/REPO/-/work_items/1#note_100 -m "Updated body"`)
		require.ErrorContains(t, err, "is not a merge request note URL")
	})

	t.Run("merge request URL without a note fragment is rejected", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		_, err := exec(`update https://gitlab.com/OWNER/REPO/-/merge_requests/1 -m "Updated body"`)
		require.ErrorContains(t, err, "has no #note_<id> fragment")
	})

	t.Run("update note in second discussion", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), nil, nil)

		testClient.MockDiscussions.EXPECT().
			UpdateMergeRequestDiscussionNote(
				"OWNER/REPO",
				int64(1),
				"def67890cafebabe1234567890abcdef12345678",
				int64(200),
				gomock.Any(),
				gomock.Any(),
			).
			Return(&gitlab.Note{ID: 200}, nil, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		output, err := exec(`update 1 200 -m "New body"`)
		require.NoError(t, err)
		assert.Contains(t, output.String(), "#note_200")
	})

	t.Run("update note found on second page", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		nextPageResponse := &gitlab.Response{
			Response: &http.Response{StatusCode: http.StatusOK},
			NextPage: 2,
		}
		lastPageResponse := &gitlab.Response{
			Response: &http.Response{StatusCode: http.StatusOK},
		}

		// First page: no match.
		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Discussion{
				{
					ID: "abc12345deadbeef1234567890abcdef12345678",
					Notes: []*gitlab.Note{
						{ID: 100, Body: "First discussion"},
					},
				},
			}, nextPageResponse, nil)

		// Second page: match. No further pages should be requested.
		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Discussion{
				{
					ID: "def67890cafebabe1234567890abcdef12345678",
					Notes: []*gitlab.Note{
						{ID: 200, Body: "Second discussion"},
					},
				},
			}, lastPageResponse, nil)

		testClient.MockDiscussions.EXPECT().
			UpdateMergeRequestDiscussionNote(
				"OWNER/REPO",
				int64(1),
				"def67890cafebabe1234567890abcdef12345678",
				int64(200),
				gomock.Any(),
				gomock.Any(),
			).
			Return(&gitlab.Note{ID: 200}, nil, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		output, err := exec(`update 1 200 -m "New body"`)
		require.NoError(t, err)
		assert.Contains(t, output.String(), "#note_200")
	})

	t.Run("message from stdin", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), nil, nil)

		testClient.MockDiscussions.EXPECT().
			UpdateMergeRequestDiscussionNote(
				"OWNER/REPO",
				int64(1),
				"abc12345deadbeef1234567890abcdef12345678",
				int64(100),
				gomock.Any(),
				gomock.Any(),
			).
			Return(&gitlab.Note{ID: 100}, nil, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, false,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
			cmdtest.WithStdin("body from stdin"),
		)

		output, err := exec(`update 1 100`)
		require.NoError(t, err)
		assert.Contains(t, output.String(), "#note_100")
	})

	t.Run("empty message", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), nil, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, false,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
			cmdtest.WithStdin(""),
		)

		_, err := exec(`update 1 100`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "aborted: note has an empty message")
	})

	t.Run("non-integer identifier", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		_, err := exec(`update 1 abc12345 -m "body"`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid note ID")
		assert.Contains(t, err.Error(), "must be a numeric note ID")
	})

	t.Run("note ID not found", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), &gitlab.Response{Response: &http.Response{StatusCode: http.StatusOK}}, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		_, err := exec(`update 1 999999 -m "body"`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "note 999999 not found in merge request !1")
	})

	t.Run("note ID not found across multiple pages", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		nextPageResponse := &gitlab.Response{
			Response: &http.Response{StatusCode: http.StatusOK},
			NextPage: 2,
		}
		lastPageResponse := &gitlab.Response{
			Response: &http.Response{StatusCode: http.StatusOK},
		}

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), nextPageResponse, nil)

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return([]*gitlab.Discussion{
				{
					ID: "aaaa1111bbbb2222cccc3333dddd4444eeee5555",
					Notes: []*gitlab.Note{
						{ID: 300, Body: "Third discussion"},
					},
				},
			}, lastPageResponse, nil)

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		_, err := exec(`update 1 999999 -m "body"`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "note 999999 not found in merge request !1")
	})

	t.Run("underlying API error during lookup is not masked as not-found", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		forbiddenResponse := &gitlab.Response{
			Response: &http.Response{StatusCode: http.StatusForbidden},
		}
		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(nil, forbiddenResponse, fmt.Errorf("403 Forbidden"))

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		_, err := exec(`update 1 100 -m "body"`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "403 Forbidden")
		assert.NotContains(t, err.Error(), "not found", "a real API failure must not be reported as note-not-found")
	})

	t.Run("API error", func(t *testing.T) {
		t.Parallel()

		testClient := gitlabtesting.NewTestClient(t)
		mockMR1(t, testClient)

		testClient.MockDiscussions.EXPECT().
			ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
			Return(makeDiscussions(), nil, nil)

		testClient.MockDiscussions.EXPECT().
			UpdateMergeRequestDiscussionNote(
				"OWNER/REPO",
				int64(1),
				"abc12345deadbeef1234567890abcdef12345678",
				int64(100),
				gomock.Any(),
				gomock.Any(),
			).
			Return(nil, nil, fmt.Errorf("403 Forbidden"))

		exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
			cmdtest.WithGitLabClient(testClient.Client),
			cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		)

		_, err := exec(`update 1 100 -m "body"`)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update note")
	})
}

func Test_update_subcommand_editorStartsWithCurrentBody(t *testing.T) {
	testClient := gitlabtesting.NewTestClient(t)
	mockMR1(t, testClient)

	testClient.MockDiscussions.EXPECT().
		ListMergeRequestDiscussions("OWNER/REPO", int64(1), gomock.Any(), gomock.Any()).
		Return(makeDiscussions(), nil, nil)

	testClient.MockDiscussions.EXPECT().
		UpdateMergeRequestDiscussionNote(
			"OWNER/REPO",
			int64(1),
			"abc12345deadbeef1234567890abcdef12345678",
			int64(100),
			gomock.Any(),
			gomock.Any(),
		).
		DoAndReturn(func(_ any, _ int64, _ string, _ int64, opts *gitlab.UpdateMergeRequestDiscussionNoteOptions, _ ...gitlab.RequestOptionFunc) (*gitlab.Note, *gitlab.Response, error) {
			assert.Equal(t, "First discussion edited", *opts.Body)
			return &gitlab.Note{ID: 100}, nil, nil
		})

	exec := cmdtest.SetupCmdForTest(t, NewCmdNote, true,
		cmdtest.WithGitLabClient(testClient.Client),
		cmdtest.WithBaseRepo("OWNER", "REPO", ""),
		cmdtest.WithConfig(config.NewFromString(`editor: sh -c 'printf " edited" >> "$0"'`)),
	)

	_, err := exec(`update 1 100`)
	require.NoError(t, err)
}
