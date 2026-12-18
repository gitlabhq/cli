package session

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	sessionAttributionHeadersCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/session/attributionheaders"
	sessionEndCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/session/end"
	sessionStartCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/session/start"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

// NewCmd returns glab minder session. It is hidden, because Claude Code runs
// its subcommands as hooks and headers helpers, not a person.
func NewCmd(f cmdutils.Factory) *cobra.Command {
	sessionCmd := &cobra.Command{
		Use:   "session <command>",
		Short: "Record Claude Code sessions for GitLab AI governance. (EXPERIMENTAL)",
		Long: heredoc.Doc(`
			Record which Claude Code session each Claude Code process runs, so that the commands Claude Code runs without a session ID, such as MCP headers helpers, can find it.
		`) + text.ExperimentalString,
		Hidden: true,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
		},
	}

	sessionCmd.AddCommand(sessionAttributionHeadersCmd.NewCmd(f))
	sessionCmd.AddCommand(sessionStartCmd.NewCmd(f))
	sessionCmd.AddCommand(sessionEndCmd.NewCmd(f))

	return sessionCmd
}
