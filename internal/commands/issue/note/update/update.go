package update

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/issue/issueutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

type options struct {
	io              *iostreams.IOStreams
	gitlabClient    func() (*gitlab.Client, error)
	apiClient       func(repoHost string) (*api.Client, error)
	baseRepo        func() (glrepo.Interface, error)
	config          func() config.Config
	defaultHostname func() string

	message string

	client *gitlab.Client
	issue  *gitlab.Issue
	repo   glrepo.Interface
	noteID int64
	body   string
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:              f.IO(),
		gitlabClient:    f.GitLabClient,
		apiClient:       f.ApiClient,
		baseRepo:        f.BaseRepo,
		config:          f.Config,
		defaultHostname: f.DefaultHostname,
	}

	cmd := &cobra.Command{
		Use:   "update {<issue-id> <note-id> | <note-url>}",
		Short: "Update the body of a comment on an issue. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			%[1]s<note-id>%[1]s is the numeric ID at the end of the comment's URL, such as %[1]s12345%[1]s in %[1]s.../-/work_items/1#note_12345%[1]s. You can also pass the comment's URL in place of both arguments.

			Without %[1]s--message%[1]s, opens an editor with the current body at a terminal, and otherwise reads the new body from standard input, such as when input is piped or redirected.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Replace the body of comment 12345 on issue 1
			glab issue note update 1 12345 --message "Corrected comment"

			# Compose the new body in an editor
			glab issue note update 1 12345

			# Read the new body from a file
			glab issue note update 1 12345 < comment.md

			# Update a comment by its URL
			glab issue note update https://gitlab.com/group/project/-/work_items/1#note_12345 --message "Corrected comment"
		`),
		Args: cobra.RangeArgs(1, 2),
		Annotations: map[string]string{
			mcpannotations.Destructive: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.complete(cmd, args); err != nil {
				return err
			}
			if err := opts.validate(); err != nil {
				return err
			}
			return opts.run(cmd.Context())
		},
	}

	cmd.Flags().StringVarP(&opts.message, "message", "m", "", "New comment body.")

	return cmd
}

func (o *options) complete(cmd *cobra.Command, args []string) error {
	var noteID int64
	var err error
	switch {
	case len(args) == 2:
		noteID, err = cmdutils.ParseID(args[1], "note ID")
	// Without a slash the single argument is an issue ID, not a URL.
	case !strings.Contains(args[0], "/"):
		return errors.New("missing note ID: pass <issue-id> <note-id>, or the comment's URL")
	default:
		noteID, err = cmdutils.ParseNoteFromURL(args[0])
	}
	if err != nil {
		return err
	}
	o.noteID = noteID

	client, err := o.gitlabClient()
	if err != nil {
		return err
	}

	o.issue, o.repo, err = issueutils.IssueFromArg(o.apiClient, client, o.baseRepo, o.defaultHostname(), o.config(), args[0])
	if err != nil {
		return err
	}

	hostClient, err := o.apiClient(o.repo.RepoHost())
	if err != nil {
		return err
	}
	o.client = hostClient.Lab()

	o.body = o.message
	if !cmd.Flags().Changed("message") {
		var current string
		if o.io.IsInTTY {
			note, _, err := o.client.Notes.GetIssueNote(o.repo.FullName(), o.issue.IID, o.noteID, gitlab.WithContext(cmd.Context()))
			if err != nil {
				return fmt.Errorf("failed to get note %d on issue #%d: %w", o.noteID, o.issue.IID, err)
			}
			current = note.Body
		}

		o.body, err = cmdutils.NoteBodyFromStdinOrEditor(cmd.Context(), o.io, o.config, "Message:", "Enter the new comment body.", current)
		if err != nil {
			return err
		}
	}

	return nil
}

func (o *options) validate() error {
	if strings.TrimSpace(o.body) == "" {
		return errors.New("aborted: note is empty")
	}
	return nil
}

func (o *options) run(ctx context.Context) error {
	_, _, err := o.client.Notes.UpdateIssueNote(o.repo.FullName(), o.issue.IID, o.noteID, &gitlab.UpdateIssueNoteOptions{Body: &o.body}, gitlab.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("failed to update note %d on issue #%d: %w", o.noteID, o.issue.IID, err)
	}

	o.io.LogInfof("%s#note_%d\n", o.issue.WebURL, o.noteID)
	return nil
}
