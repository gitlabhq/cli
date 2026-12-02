package uv

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/df/dfcmd"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	return dfcmd.NewProxyCmd(f, dfcmd.ProxySpec{
		Manager:     pm.Uv,
		Use:         "uv <uv args>",
		Entrypoints: []dfcmd.Entrypoint{{Name: "uvx", Manager: pm.Uvx}},
		Short:       "Run uv through the GitLab Dependency Firewall.",
		Long: heredoc.Docf(`
			Run the uv binary through the GitLab Dependency Firewall. The command checks each package download and upload against the policy for the current project, refuses blocked packages, and summarizes the results after the run.

			The command uses your package manager's registry or index configuration, and does not modify it.

			Package names are normalized as described in PEP 503, so %[1]sFlask_Login%[1]s and %[1]sflask-login%[1]s are treated as the same package.

			All arguments are forwarded to %[1]suv%[1]s verbatim.

			To run %[1]suvx%[1]s, which is %[1]suv tool run%[1]s, use %[1]sglab dependency-firewall uvx <uvx args>%[1]s. It checks the packages %[1]suvx%[1]s downloads before running them.
		`, "`"),
		Example: heredoc.Doc(`
			# Install a package through the Dependency Firewall
			glab dependency-firewall uv pip install requests

			# Sync the project environment through the Dependency Firewall
			glab dependency-firewall uv sync
		`),
	})
}
