// Package govern holds the AI governance commands of glab minder: setup,
// audit, doctor, and policy. They change other tools' configuration, upload
// those tools' session transcripts, and block agents' tool calls, so they keep
// to these rules:
//
//   - Nothing installs, upgrades, or re-enables them without setup, and only
//     a person at an interactive terminal is meant to start setup: by running
//     glab minder setup, or by answering Yes when glab offers to run it after
//     another command. No other glab command or upgrade runs setup. Setup
//     refuses to run for a detected coding agent, and glab never offers it to
//     one. Detection reads the environment variables agents set, so it misses
//     an agent that sets none or removes them.
//   - Setup never writes trust or approval state into an agent's
//     configuration, such as Codex's hooks.state or trusted_hash.
//   - Hooks and plugins never inject instructions or context into an agent's
//     session, with one exception: when the policy hook blocks a tool call,
//     the agent is told why, with the names, or IDs, of the deciding policies
//     and the messages their authors wrote in GitLab. Both are put on one
//     line, with only characters that render visibly, and each message is cut at
//     500 characters. The audit hooks and plugins only start a sync in the
//     background, and the policy fetch hook only saves the project's policy
//     snapshot. Its standard output is at most a JSON reply whose warnings
//     Claude Code shows to the user, not the agent.
package govern

import (
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	governAuditCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/audit"
	governDoctorCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/doctor"
	governPolicyCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/policy"
	governSetupCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/setup"
	setupPromptCheckCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/setupprompt/check"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
)

// AddSubcommands adds the audit, doctor, policy and setup subcommands of glab
// minder to cmd, and the hidden setup-prompt-check.
func AddSubcommands(cmd *cobra.Command, f cmdutils.Factory) {
	addLegacySubcommands(cmd, f)
	cmd.AddCommand(governPolicyCmd.NewCmd(f))
	cmd.AddCommand(setupPromptCheckCmd.NewCmd(f))
}

// addLegacySubcommands adds the subcommands that glab govern had, which the
// hooks and jobs earlier glab versions installed still run.
func addLegacySubcommands(cmd *cobra.Command, f cmdutils.Factory) {
	cmd.AddCommand(governAuditCmd.NewCmd(f))
	cmd.AddCommand(governDoctorCmd.NewCmd(f))
	cmd.AddCommand(governSetupCmd.NewCmd(f))
}

// NewLegacyCmd returns glab govern, the name glab minder had before. It is
// hidden, and kept so that the hooks, OpenCode plugin and fallback periodic
// sync that earlier glab versions installed keep working. The MCP server
// skips it, so that it does not list each tool twice.
func NewLegacyCmd(f cmdutils.Factory) *cobra.Command {
	governCmd := &cobra.Command{
		Use:    "govern <command>",
		Short:  "Manage AI governance. (EXPERIMENTAL)",
		Hidden: true,
	}
	addLegacySubcommands(governCmd, f)
	excludeFromMCP(governCmd)
	return governCmd
}

// excludeFromMCP marks cmd and every command under it, because the MCP server
// reads the annotation on each command, not on its parents.
func excludeFromMCP(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[mcpannotations.Exclude] = "true"
	for _, sub := range cmd.Commands() {
		excludeFromMCP(sub)
	}
}
