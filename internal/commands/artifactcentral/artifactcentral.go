package artifactcentral

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	getTokenCmd "gitlab.com/gitlab-org/cli/internal/commands/artifactcentral/gettoken"
	goAuthCmd "gitlab.com/gitlab-org/cli/internal/commands/artifactcentral/goauth"
	loginCmd "gitlab.com/gitlab-org/cli/internal/commands/artifactcentral/login"
	publishCmd "gitlab.com/gitlab-org/cli/internal/commands/artifactcentral/publish"
	statusCmd "gitlab.com/gitlab-org/cli/internal/commands/artifactcentral/status"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

// NewCmd returns the `glab artifact-central` command.
func NewCmd(f cmdutils.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "artifact-central <command>",
		Short:   "Authenticate with and publish to GitLab Artifact Central. (EXPERIMENTAL)",
		Aliases: []string{"ac"},
		Long: heredoc.Docf(`
			Exchange a GitLab credential for a short-lived Artifact Central access
			token, either to check your access, to hand the token to a caller, or to
			configure a package manager to authenticate against Artifact Central.
			Publish packages to Artifact Central.

			This command was previously named %[1]sglab artifact-registry%[1]s. The old
			name still works, but it is deprecated and prints a warning.
		`, "`") + text.ExperimentalString,
	}

	cmd.AddCommand(statusCmd.NewCmd(f))
	cmd.AddCommand(getTokenCmd.NewCmd(f))
	cmd.AddCommand(loginCmd.NewCmd(f))
	cmd.AddCommand(goAuthCmd.NewCmd(f))
	cmd.AddCommand(publishCmd.NewCmd(f))

	return cmd
}

// NewLegacyCmd returns the hidden, deprecated `glab artifact-registry`
// command. Scripts and the apt systemd units printed before the rename call
// it, and installed units don't rewrite themselves. The MCP server skips it,
// so that it does not list each tool twice.
func NewLegacyCmd(f cmdutils.Factory) *cobra.Command {
	cmd := NewCmd(f)
	cmd.Use = "artifact-registry <command>"
	cmd.Aliases = []string{"ar"}
	cmd.Hidden = true
	cmd.PersistentPreRun = func(cmd *cobra.Command, args []string) {
		f.IO().LogErrorf("%s 'glab artifact-registry' is deprecated and will be removed in a future release. Use 'glab artifact-central' instead.\n",
			f.IO().Color().WarnIcon())
	}
	excludeFromMCP(cmd)
	return cmd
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
