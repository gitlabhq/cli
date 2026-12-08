package note

import (
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/issuable"
	issuableNoteCmd "gitlab.com/gitlab-org/cli/internal/commands/issuable/note"
	updateCmd "gitlab.com/gitlab-org/cli/internal/commands/issue/note/update"
)

func NewCmdNote(f cmdutils.Factory) *cobra.Command {
	cmd := issuableNoteCmd.NewCmdNote(f, issuable.TypeIssue)
	cmd.AddCommand(updateCmd.NewCmd(f))
	return cmd
}
