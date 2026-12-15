package analytics

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/analytics/query"
	"gitlab.com/gitlab-org/cli/internal/text"
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "analytics <command> [flags]",
		Short: "View GitLab analytics and metrics. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			View GitLab analytics and metrics, powered by GitLab Query Language (GLQL).

			Use %[1]sglab analytics query%[1]s to run any GLQL query.
		`, "`") + text.ExperimentalString,
	}

	cmd.AddCommand(query.NewCmd(f))
	return cmd
}
