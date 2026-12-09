package policy

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	governPolicyFetchCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/policy/fetch"
	governPreToolUseCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/policy/pretooluse"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

// NewCmd returns the command group for GitLab AI tool-call policies. It is
// not named hook, because glab minder forwards `glab minder hook` to the
// agent-client binary, and a glab subcommand of that name would shadow it.
func NewCmd(f cmdutils.Factory) *cobra.Command {
	policyCmd := &cobra.Command{
		Use:   "policy <command>",
		Short: "Enforce GitLab AI tool-call policies in coding agents. (EXPERIMENTAL)",
		Long: heredoc.Doc(`
			Commands that a coding agent runs as hooks to apply the AI tool-call policies of a GitLab project to its tool calls on your computer.
		`) + text.ExperimentalString,
		Hidden: true,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
		},
	}
	policyCmd.AddCommand(governPolicyFetchCmd.NewCmd(f))
	policyCmd.AddCommand(governPreToolUseCmd.NewCmd(f))
	return policyCmd
}
