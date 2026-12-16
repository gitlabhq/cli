//go:build !integration

package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/acarl005/stripansi"
	"github.com/google/shlex"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// TODO: test by mocking the appropriate api function
func TestMain(m *testing.M) {
	cmdtest.InitTest(m, "mr_update_test")
}

func TestUpdateMergeRequest(t *testing.T) {
	io, _, stdout, stderr := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(true))
	f := cmdtest.NewTestFactory(io, cmdtest.WithConfig(config.NewFromString(heredoc.Doc(`
		hosts:
		  gitlab.com:
		    username: monalisa
		    token: OTOKEN
	`))))
	oldUpdateMr := api.UpdateMR
	oldGetMR, oldListMRs := api.GetMR, api.ListMRs
	t.Cleanup(func() {
		api.UpdateMR, api.GetMR, api.ListMRs = oldUpdateMr, oldGetMR, oldListMRs
	})
	timer, _ := time.Parse(time.RFC3339, "2014-11-12T11:45:26.371Z")
	toggle := false

	api.UpdateMR = func(client *gitlab.Client, projectID any, mrID int64, opts *gitlab.UpdateMergeRequestOptions) (*gitlab.MergeRequest, error) {
		if projectID == "" || projectID == "WRONG_REPO" || projectID == "expected_err" || mrID == 0 {
			return nil, fmt.Errorf("error expected")
		}
		repo, err := f.BaseRepo()
		if err != nil {
			return nil, err
		}

		// Use provided title and body from opts if available
		title := "mrTitle"
		body := "mrbody"
		if opts.Title != nil {
			title = *opts.Title
		}
		if opts.Description != nil {
			body = *opts.Description
		}

		mr := &gitlab.MergeRequest{
			BasicMergeRequest: gitlab.BasicMergeRequest{
				ID:          mrID,
				IID:         mrID,
				Title:       title,
				Labels:      gitlab.Labels{"bug", "test"},
				State:       "opened",
				Description: body,
				Author: &gitlab.BasicUser{
					ID:       mrID,
					Name:     "John Dev Wick",
					Username: "jdwick",
				},
				WebURL:    "https://" + repo.RepoHost() + "/" + repo.FullName() + "/-/merge_requests/" + fmt.Sprintf("%d", mrID),
				CreatedAt: &timer,
			},
		}

		if opts.RemoveSourceBranch != nil {
			toggle = !toggle
			mr.ForceRemoveSourceBranch = toggle
		}

		return mr, nil
	}

	api.GetMR = func(client *gitlab.Client, projectID any, mrID int64, opts *gitlab.GetMergeRequestsOptions) (*gitlab.MergeRequest, error) {
		if projectID == "" || projectID == "WRONG_REPO" || projectID == "expected_err" {
			return nil, fmt.Errorf("error expected")
		}
		repo, err := f.BaseRepo()
		if err != nil {
			return nil, err
		}
		title := map[int64]string{
			1: "mrTitle",
			2: "Draft: mrTitle",
			3: "Draft: wip: wip: draft: DrAfT: mrTitle",
		}[mrID]
		return &gitlab.MergeRequest{
			BasicMergeRequest: gitlab.BasicMergeRequest{
				ID:                      mrID,
				IID:                     mrID,
				Title:                   title,
				Labels:                  gitlab.Labels{"test", "bug"},
				State:                   "opened",
				Description:             "mrBody",
				ForceRemoveSourceBranch: toggle,
				SourceBranch:            "feature/test-branch",
				TargetBranch:            "main",
				Author: &gitlab.BasicUser{
					ID:       mrID,
					Name:     "John Dev Wick",
					Username: "jdwick",
				},
				WebURL: fmt.Sprintf("https://%s/%s/-/merge_requests/%d", repo.RepoHost(), repo.FullName(), mrID),
			},
		}, nil
	}

	api.ListMRs = func(client *gitlab.Client, projectID any, opts *gitlab.ListProjectMergeRequestsOptions, listOpts ...api.CliListMROption) ([]*gitlab.BasicMergeRequest, error) {
		return []*gitlab.BasicMergeRequest{}, nil
	}

	testCases := []struct {
		Name        string
		Args        string
		ExpectedMsg []string
		wantErr     bool
	}{
		{
			Name:        "Update works",
			Args:        "1",
			ExpectedMsg: []string{"- Updating merge request !1"},
		},
		{
			Name: "Remove source branch",
			Args: "1 --remove-source-branch",
			ExpectedMsg: []string{
				"- Updating merge request !1",
				"✓ enabled removal of source branch on merge",
			},
		},
		{
			Name: "Restore remove source branch",
			Args: "1 --remove-source-branch",
			ExpectedMsg: []string{
				"- Updating merge request !1",
				"✓ disabled removal of source branch on merge",
			},
		},
		{
			Name:        "Issue Does Not Exist",
			Args:        "0",
			ExpectedMsg: []string{"invalid merge request ID provided"},
			wantErr:     true,
		},
		{
			Name:        "Set draft",
			Args:        "1 --draft",
			ExpectedMsg: []string{"marked as Draft", "!1 Draft: mrTitle"},
		},
		{
			Name:        "Don't set draft twice",
			Args:        "2 --draft",
			ExpectedMsg: []string{"✓ already a Draft", "2 Draft: mrTitle"},
		},
		{
			Name:        "Set draft with WIP alias",
			Args:        "1 --wip",
			ExpectedMsg: []string{"marked as Draft", "!1 Draft: mrTitle"},
		},
		{
			Name:        "Don't set draft twice with WIP alias",
			Args:        "2 --wip",
			ExpectedMsg: []string{"✓ already a Draft", "2 Draft: mrTitle"},
		},
		{
			Name:        "Set ready",
			Args:        "2 --ready",
			ExpectedMsg: []string{"✓ marked as ready", "2 mrTitle"},
		},
		{
			Name:        "Set ready with multiple draft prefixes",
			Args:        "3 --ready",
			ExpectedMsg: []string{"✓ marked as ready", "3 mrTitle"},
		},
		{
			Name:        "Fill commit body requires fill flag",
			Args:        "1 --fill-commit-body",
			ExpectedMsg: []string{"--fill-commit-body should be used with --fill"},
			wantErr:     true,
		},
		{
			Name:        "Update with fill flag",
			Args:        "1 --fill --yes",
			ExpectedMsg: []string{"- Updating merge request !1", "updated title with commit info", "updated body with commit info"},
		},
		{
			Name:        "Update with fill and fill-commit-body flags",
			Args:        "1 --fill --fill-commit-body --yes",
			ExpectedMsg: []string{"- Updating merge request !1", "updated title with commit info", "updated body with commit info"},
		},
		{
			Name:        "Title-only fill cannot request commit bodies",
			Args:        "1 --fill-title --fill-commit-body --yes",
			ExpectedMsg: []string{"--fill-commit-body should be used with --fill or --fill-description"},
			wantErr:     true,
		},
		{
			Name:        "Explicitly disabled fill does not authorize commit bodies",
			Args:        "1 --fill=false --fill-commit-body --yes",
			ExpectedMsg: []string{"--fill-commit-body should be used with --fill or --fill-description"},
			wantErr:     true,
		},
		{
			Name:        "Update with yes flag skips confirmation",
			Args:        "1 --fill --yes",
			ExpectedMsg: []string{"- Updating merge request !1"},
		},
		{
			Name:        "Update with fill flag and explicit title",
			Args:        "1 --fill --title 'Custom Title' --yes",
			ExpectedMsg: []string{"- Updating merge request !1", "updated body with commit info"},
		},
		{
			Name:        "Update with fill flag and explicit body",
			Args:        "1 --fill --description 'Custom Description' --yes",
			ExpectedMsg: []string{"- Updating merge request !1", "updated title with commit info"},
		},
		{
			Name:        "Update with fill flag on non-git directory",
			Args:        "1 --fill --yes",
			ExpectedMsg: []string{"- Updating merge request !1"},
		},
		{
			Name:        "Update without fill flag should not use autofill",
			Args:        "1 --yes",
			ExpectedMsg: []string{"- Updating merge request !1"},
		},
	}

	cumulativePreviousOutputLen := 0
	for _, tc := range testCases {
		cmd := NewCmdUpdate(f)
		cmdutils.EnableRepoOverride(cmd, f)
		t.Run(tc.Name, func(t *testing.T) {
			// Handle regular command tests
			argv, err := shlex.Split(tc.Args)
			if err != nil {
				t.Fatal(err)
			}
			cmd.SetArgs(argv)
			_, err = cmd.ExecuteC()
			if err != nil {
				if tc.wantErr {
					require.Error(t, err)
					// For error cases, check if the error message contains expected text
					for _, msg := range tc.ExpectedMsg {
						assert.Contains(t, err.Error(), msg)
					}
					return
				} else {
					t.Fatal(err)
				}
			}

			// For success cases, check stdout output
			out := stripansi.Strip(stdout.String())[cumulativePreviousOutputLen:]
			cumulativePreviousOutputLen += len(out)

			for _, msg := range tc.ExpectedMsg {
				assert.Contains(t, out, msg)
				assert.Empty(t, stderr.String())
			}
		})
	}

	api.UpdateMR = oldUpdateMr
}

// TestUpdateMergeRequest_SelectiveFill validates the actual API payload rather
// than depending on the repository-wide test fixture having commit bodies.
func TestUpdateMergeRequest_SelectiveFill(t *testing.T) {
	oldUpdateMR, oldGetMR := api.UpdateMR, api.GetMR
	t.Cleanup(func() { api.UpdateMR, api.GetMR = oldUpdateMR, oldGetMR })

	tests := []struct {
		name             string
		args             string
		wantTitle        *string
		wantDescription  *string
		wantCommitBodies bool
	}{
		{
			name:            "description only",
			args:            "1 --fill-description --yes",
			wantDescription: new("Generated description"),
		},
		{
			name:      "title only",
			args:      "1 --fill-title --yes",
			wantTitle: new("Generated title"),
		},
		{
			name:             "description and commit bodies",
			args:             "1 --fill-description --fill-commit-body --yes",
			wantDescription:  new("Generated description"),
			wantCommitBodies: true,
		},
		{
			name:            "description and draft",
			args:            "1 --fill-description --draft --yes",
			wantTitle:       new("Draft: Original title"),
			wantDescription: new("Generated description"),
		},
		{
			name:            "description with explicit title",
			args:            "1 --fill-description --title 'Manual title' --yes",
			wantTitle:       new("Manual title"),
			wantDescription: new("Generated description"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotOptions *gitlab.UpdateMergeRequestOptions
			api.GetMR = func(_ *gitlab.Client, _ any, id int64, _ *gitlab.GetMergeRequestsOptions) (*gitlab.MergeRequest, error) {
				return &gitlab.MergeRequest{
					BasicMergeRequest: gitlab.BasicMergeRequest{
						ID:           id,
						IID:          id,
						Title:        "Original title",
						Description:  "Previous description",
						SourceBranch: "feature/test-branch",
						TargetBranch: "main",
						State:        "opened",
					},
				}, nil
			}
			api.UpdateMR = func(_ *gitlab.Client, _ any, id int64, opts *gitlab.UpdateMergeRequestOptions) (*gitlab.MergeRequest, error) {
				gotOptions = opts
				title := "Original title"
				if opts.Title != nil {
					title = *opts.Title
				}
				return &gitlab.MergeRequest{
					BasicMergeRequest: gitlab.BasicMergeRequest{
						ID:    id,
						IID:   id,
						Title: title,
						State: "opened",
					},
				}, nil
			}

			seenBodies := false
			exec := cmdtest.SetupCmdForTest(t, func(f cmdutils.Factory) *cobra.Command {
				return newCmdUpdateWithAutofill(f, func(_, _ string, withBodies, requireHistory bool) (string, string, bool, error) {
					seenBodies = withBodies
					assert.True(t, requireHistory)
					return "Generated title", "Generated description", true, nil
				})
			}, false, cmdtest.WithBaseRepo("OWNER", "REPO", ""))

			_, err := exec(tc.args)
			require.NoError(t, err)
			require.NotNil(t, gotOptions)
			assert.Equal(t, tc.wantTitle, gotOptions.Title)
			assert.Equal(t, tc.wantDescription, gotOptions.Description)
			assert.Equal(t, tc.wantCommitBodies, seenBodies)
		})
	}
}

// TestUpdateMergeRequest_SelectiveFillGuardrails ensures that invalid selective
// autofill fails before prompting or updating the remote merge request.
func TestUpdateMergeRequest_SelectiveFillGuardrails(t *testing.T) {
	oldUpdateMR, oldGetMR := api.UpdateMR, api.GetMR
	t.Cleanup(func() { api.UpdateMR, api.GetMR = oldUpdateMR, oldGetMR })

	tests := []struct {
		name            string
		args            string
		title           string
		body            string
		titleFromCommit bool
		autofillErr     error
		wantErr         string
		plainError      bool
	}{
		{
			name:    "multiple commits cannot overwrite a handwritten title",
			args:    "1 --fill-title --yes",
			title:   "feature branch",
			body:    "- One commit\n- Another commit\n",
			wantErr: "--fill-title requires exactly one commit",
		},
		{
			name:        "git failure identifies the missing source branch",
			args:        "1 --fill-description --yes",
			autofillErr: fmt.Errorf("cannot read commits for source branch %q: branch not found", "feature/test-branch"),
			wantErr:     "cannot read commits for source branch \"feature/test-branch\"",
		},
		{
			name:            "empty description rejects before confirmation",
			args:            "1 --fill-description",
			title:           "Single commit title",
			titleFromCommit: true,
			wantErr:         "no commit content available to fill merge request description",
			plainError:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api.GetMR = func(_ *gitlab.Client, _ any, id int64, _ *gitlab.GetMergeRequestsOptions) (*gitlab.MergeRequest, error) {
				return &gitlab.MergeRequest{BasicMergeRequest: gitlab.BasicMergeRequest{
					ID: id, IID: id, Title: "Original title", Description: "Original description",
					SourceBranch: "feature/test-branch", TargetBranch: "main", State: "opened",
				}}, nil
			}
			updated := false
			api.UpdateMR = func(_ *gitlab.Client, _ any, _ int64, _ *gitlab.UpdateMergeRequestOptions) (*gitlab.MergeRequest, error) {
				updated = true
				return nil, fmt.Errorf("unexpected API update")
			}
			exec := cmdtest.SetupCmdForTest(t, func(f cmdutils.Factory) *cobra.Command {
				return newCmdUpdateWithAutofill(f, func(_, _ string, _, requireHistory bool) (string, string, bool, error) {
					assert.True(t, requireHistory)
					return tc.title, tc.body, tc.titleFromCommit, tc.autofillErr
				})
			}, false, cmdtest.WithBaseRepo("OWNER", "REPO", ""))

			_, err := exec(tc.args)
			require.ErrorContains(t, err, tc.wantErr)
			assert.False(t, updated)
			if tc.plainError {
				var flagErr *cmdutils.FlagError
				assert.NotErrorAs(t, err, &flagErr)
			}
		})
	}
}

func TestUpdateMergeRequest_DescriptionFile(t *testing.T) {
	const body = "# Heading\n\nMulti-line body with \"quotes\", $VARS and `backticks`.\n"

	oldUpdateMR, oldGetMR := api.UpdateMR, api.GetMR
	t.Cleanup(func() { api.UpdateMR, api.GetMR = oldUpdateMR, oldGetMR })

	api.GetMR = func(client *gitlab.Client, projectID any, mrID int64, opts *gitlab.GetMergeRequestsOptions) (*gitlab.MergeRequest, error) {
		return &gitlab.MergeRequest{BasicMergeRequest: gitlab.BasicMergeRequest{ID: mrID, IID: mrID, Title: "mrTitle", State: "opened"}}, nil
	}

	tests := []struct {
		name     string
		useStdin bool
	}{
		{name: "reads the description from a file"},
		{name: "reads the description from standard input", useStdin: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotDescription *string
			api.UpdateMR = func(client *gitlab.Client, projectID any, mrID int64, opts *gitlab.UpdateMergeRequestOptions) (*gitlab.MergeRequest, error) {
				gotDescription = opts.Description
				return &gitlab.MergeRequest{BasicMergeRequest: gitlab.BasicMergeRequest{ID: mrID, IID: mrID, Title: "mrTitle", State: "opened"}}, nil
			}

			factoryOpts := []cmdtest.FactoryOption{
				cmdtest.WithConfig(config.NewFromString(heredoc.Doc(`
					hosts:
					  gitlab.com:
					    username: monalisa
					    token: OTOKEN
				`))),
			}

			path := "-"
			if tt.useStdin {
				factoryOpts = append(factoryOpts, cmdtest.WithStdin(body))
			} else {
				path = filepath.Join(t.TempDir(), "description.md")
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			}

			exec := cmdtest.SetupCmdForTest(t, NewCmdUpdate, false, factoryOpts...)

			_, err := exec(fmt.Sprintf("1 --description-file %q", path))
			require.NoError(t, err)

			require.NotNil(t, gotDescription)
			assert.Equal(t, body, *gotDescription)
		})
	}
}

func TestUpdateMergeRequest_DescriptionFileConflictsWithDescription(t *testing.T) {
	exec := cmdtest.SetupCmdForTest(t, NewCmdUpdate, false)

	_, err := exec(`1 --description inline --description-file some.md`)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "[description description-file]")
}

func TestUpdateMergeRequest_MergeAfter(t *testing.T) {
	tests := []struct {
		name           string
		args           string
		wantMergeAfter *time.Time
		wantOutput     string
	}{
		{
			name:           "--merge-after is sent and reported",
			args:           "1 --merge-after 2026-12-01T09:00:00Z",
			wantMergeAfter: new(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)),
			wantOutput:     "set merge after to 2026-12-01T09:00:00Z",
		},
		{
			name:           "a date means local midnight",
			args:           "1 --merge-after 2026-12-01",
			wantMergeAfter: new(time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local)),
			wantOutput:     "set merge after to " + time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local).Format(time.RFC3339),
		},
		{
			name:           "a relative date in days",
			args:           "1 --merge-after=2d",
			wantMergeAfter: new(localMidnight().AddDate(0, 0, 2)),
			wantOutput:     "set merge after to " + localMidnight().AddDate(0, 0, 2).Format(time.RFC3339),
		},
		{
			name:           "a relative date in weeks",
			args:           "1 --merge-after=1w",
			wantMergeAfter: new(localMidnight().AddDate(0, 0, 7)),
			wantOutput:     "set merge after to " + localMidnight().AddDate(0, 0, 7).Format(time.RFC3339),
		},
		{
			name:           "today",
			args:           "1 --merge-after=0d",
			wantMergeAfter: new(localMidnight().AddDate(0, 0, 0)),
			wantOutput:     "set merge after to " + localMidnight().AddDate(0, 0, 0).Format(time.RFC3339),
		},
		{
			name:           "a past relative date",
			args:           "1 --merge-after=-1d",
			wantMergeAfter: new(localMidnight().AddDate(0, 0, -1)),
			wantOutput:     "set merge after to " + localMidnight().AddDate(0, 0, -1).Format(time.RFC3339),
		},
		{
			name: "without --merge-after nothing is sent",
			args: "1 --title newTitle",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *gitlab.UpdateMergeRequestOptions

			tc := gitlabtesting.NewTestClient(t)
			tc.MockMergeRequests.EXPECT().
				GetMergeRequest("OWNER/REPO", int64(1), gomock.Any()).
				Return(&gitlab.MergeRequest{BasicMergeRequest: gitlab.BasicMergeRequest{IID: 1, Title: "mrTitle", State: "opened"}}, nil, nil)
			tc.MockMergeRequests.EXPECT().
				UpdateMergeRequest("OWNER/REPO", int64(1), gomock.Any()).
				DoAndReturn(func(_ any, _ int64, opts *gitlab.UpdateMergeRequestOptions, _ ...gitlab.RequestOptionFunc) (*gitlab.MergeRequest, *gitlab.Response, error) {
					got = opts
					return &gitlab.MergeRequest{BasicMergeRequest: gitlab.BasicMergeRequest{IID: 1, Title: "mrTitle", State: "opened"}}, nil, nil
				})

			exec := cmdtest.SetupCmdForTest(t, NewCmdUpdate, false,
				cmdtest.WithGitLabClient(tc.Client),
				cmdtest.WithBaseRepo("OWNER", "REPO", glinstance.DefaultHostname),
			)

			output, err := exec(tt.args)
			require.NoError(t, err)

			require.NotNil(t, got)
			if tt.wantMergeAfter == nil {
				assert.Nil(t, got.MergeAfter)
				assert.NotContains(t, output.String(), "set merge after")
				return
			}
			require.NotNil(t, got.MergeAfter)
			assert.WithinDuration(t, *tt.wantMergeAfter, *got.MergeAfter, 0)
			assert.Contains(t, output.String(), tt.wantOutput)
		})
	}
}

func TestUpdateMergeRequest_MergeAfterInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value string
	}{
		{name: "a word", value: "tomorrow"},
		{name: "an empty value", value: ""},
		{name: "an invalid date", value: "2026-13-01"},
		{name: "an unknown unit", value: "2h"},
		{name: "a timestamp without a time zone", value: "2026-12-01T09:00:00"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			exec := cmdtest.SetupCmdForTest(t, NewCmdUpdate, false)

			_, err := exec(fmt.Sprintf("1 --merge-after=%q", tt.value))
			require.Error(t, err)
			assert.Contains(t, err.Error(), fmt.Sprintf("invalid argument %q for \"--merge-after\" flag", tt.value))
		})
	}
}

func TestWriteUpdatePreview(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		title       string
		description string
		want        string
	}{
		{
			name:        "single-line title and description",
			title:       "My title",
			description: "My description",
			want:        "\nProposed changes:\n  Title: My title\n  Description: My description\n\n",
		},
		{
			name:  "multi-line title indents continuation lines",
			title: "First line\nSecond line\nThird line",
			want:  "\nProposed changes:\n  Title: First line\n         Second line\n         Third line\n\n",
		},
		{
			name:        "multi-line description indents continuation lines",
			description: "First line\nSecond line",
			want:        "\nProposed changes:\n  Description: First line\n              Second line\n\n",
		},
		{
			name:        "editor mode placeholder",
			description: "(from editor)",
			want:        "\nProposed changes:\n  Description: (from editor)\n\n",
		},
		{
			name:        "only title shown when description is empty",
			title:       "Just a title",
			description: "",
			want:        "\nProposed changes:\n  Title: Just a title\n\n",
		},
		{
			name:        "only description shown when title is empty",
			title:       "",
			description: "Just a description",
			want:        "\nProposed changes:\n  Description: Just a description\n\n",
		},
		{
			name:        "nothing shown when both are empty",
			title:       "",
			description: "",
			want:        "\nProposed changes:\n\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf strings.Builder
			writeUpdatePreview(&buf, tc.title, tc.description)
			assert.Equal(t, tc.want, buf.String())
		})
	}
}

func localMidnight() time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
}

func TestUpdateMergeRequest_Rereview(t *testing.T) {
	oldUpdateMR, oldGetMR := api.UpdateMR, api.GetMR
	t.Cleanup(func() { api.UpdateMR, api.GetMR = oldUpdateMR, oldGetMR })

	mergeRequest := func(mrID int64) *gitlab.MergeRequest {
		return &gitlab.MergeRequest{BasicMergeRequest: gitlab.BasicMergeRequest{
			ID:     mrID,
			IID:    mrID,
			Title:  "mrTitle",
			State:  "opened",
			WebURL: "https://gitlab.com/OWNER/REPO/-/merge_requests/1",
			Reviewers: []*gitlab.BasicUser{
				{ID: 42, Username: "alice"},
				{ID: 43, Username: "Bob"},
			},
		}}
	}
	api.GetMR = func(client *gitlab.Client, projectID any, mrID int64, opts *gitlab.GetMergeRequestsOptions) (*gitlab.MergeRequest, error) {
		return mergeRequest(mrID), nil
	}

	type rereviewCall struct {
		userID int64
		err    error
	}

	tests := []struct {
		name       string
		args       string
		calls      []rereviewCall
		wantUpdate bool
		wantErr    string
		wantOut    []string
		notWantOut []string
	}{
		{
			name:       "re-requests review from existing reviewers without updating the merge request",
			args:       "1 --re-request-review alice,@bob",
			calls:      []rereviewCall{{userID: 42}, {userID: 43}},
			wantOut:    []string{"re-requested review from @alice", "re-requested review from @Bob", "merge_requests/1"},
			notWantOut: []string{"Updating merge request"},
		},
		{
			name:       "updates the merge request when another field is changed",
			args:       "1 --re-request-review alice --label x",
			calls:      []rereviewCall{{userID: 42}},
			wantUpdate: true,
			wantOut:    []string{"- Updating merge request !1", "added labels x", "re-requested review from @alice"},
		},
		{
			name:       "updates the merge request when the title is changed",
			args:       "1 --re-request-review alice --title New",
			calls:      []rereviewCall{{userID: 42}},
			wantUpdate: true,
			wantOut:    []string{"- Updating merge request !1", "re-requested review from @alice"},
		},
		{
			name:       "skips the update when the title is unchanged",
			args:       "1 --re-request-review alice --title mrTitle",
			calls:      []rereviewCall{{userID: 42}},
			wantOut:    []string{"re-requested review from @alice"},
			notWantOut: []string{"Updating merge request"},
		},
		{
			name:    "rejects blank usernames",
			args:    "1 --re-request-review ,",
			wantErr: "--re-request-review: usernames must not be blank",
		},
		{
			name:    "rejects a bare @",
			args:    "1 --re-request-review @",
			wantErr: "--re-request-review: usernames must not be blank",
		},
		{
			name:    "rejects whitespace-only usernames",
			args:    `1 --re-request-review "alice, "`,
			wantErr: "--re-request-review: usernames must not be blank",
		},
		{
			name:    "trims whitespace around usernames",
			args:    `1 --re-request-review "alice, bob"`,
			calls:   []rereviewCall{{userID: 42}, {userID: 43}},
			wantOut: []string{"re-requested review from @alice", "re-requested review from @Bob"},
		},
		{
			name:    "deduplicates users",
			args:    "1 --re-request-review alice,@Alice",
			calls:   []rereviewCall{{userID: 42}},
			wantOut: []string{"re-requested review from @alice"},
		},
		{
			name:    "rejects users who are not reviewers",
			args:    "1 --re-request-review carol",
			wantErr: "--re-request-review: carol is not a reviewer of this merge request",
		},
		{
			name:    "rejects an empty list",
			args:    `1 --re-request-review ""`,
			wantErr: "--re-request-review requires at least one username",
		},
		{
			name:    "rejects combining with --reviewer",
			args:    "1 --reviewer +carol --re-request-review alice",
			wantErr: "if any flags in the group [reviewer re-request-review] are set none of the others can be",
		},
		{
			name:    "returns API errors",
			args:    "1 --re-request-review alice",
			calls:   []rereviewCall{{userID: 42, err: errors.New("Reviewer not found")}},
			wantErr: "failed to re-request review from @alice: Reviewer not found",
		},
		{
			name: "attempts every user and reports partial failures",
			args: "1 --re-request-review alice,bob",
			calls: []rereviewCall{
				{userID: 42, err: errors.New("Reviewer not found")},
				{userID: 43},
			},
			wantErr: "failed to re-request review from @alice: Reviewer not found",
			wantOut: []string{"re-requested review from @Bob", "merge_requests/1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var updated bool
			api.UpdateMR = func(client *gitlab.Client, projectID any, mrID int64, opts *gitlab.UpdateMergeRequestOptions) (*gitlab.MergeRequest, error) {
				updated = true
				return mergeRequest(mrID), nil
			}

			tc := gitlabtesting.NewTestClient(t)
			expected := make([]any, 0, len(tt.calls))
			for _, call := range tt.calls {
				expected = append(expected, tc.MockMergeRequests.EXPECT().
					ReRequestMergeRequestReview("OWNER/REPO", int64(1), call.userID, gomock.Any()).
					Return(&gitlab.Response{}, call.err))
			}
			gomock.InOrder(expected...)

			exec := cmdtest.SetupCmdForTest(t, NewCmdUpdate, false, cmdtest.WithGitLabClient(tc.Client))

			out, err := exec(tt.args)

			assert.Equal(t, tt.wantUpdate, updated)
			for _, msg := range tt.wantOut {
				assert.Contains(t, out.String(), msg)
			}
			for _, msg := range tt.notWantOut {
				assert.NotContains(t, out.String(), msg)
			}
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
