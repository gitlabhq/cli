package pnpm

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/df/dfcmd"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	return dfcmd.NewProxyCmd(f, dfcmd.ProxySpec{
		Manager:     pm.Pnpm,
		Use:         "pnpm <pnpm args>",
		Entrypoints: []dfcmd.Entrypoint{{Name: "pnpx", Manager: pm.Pnpx}},
		Short:       "Run pnpm through the GitLab Dependency Firewall.",
		Long: heredoc.Docf(`
			Run the pnpm binary through the GitLab Dependency Firewall. The command checks each package download and upload against the policy for the current project, refuses blocked packages, and summarizes the results after the run.

			The command uses your package manager's registry or index configuration, and does not modify it.

			pnpm 10 applies the %[1]shttpsProxy%[1]s, %[1]shttpProxy%[1]s, and %[1]snoProxy%[1]s settings in %[1]spnpm-workspace.yaml%[1]s ahead of the proxy settings the Dependency Firewall sets, so its traffic would not be checked. The command refuses to run pnpm 10 or earlier when the workspace manifest sets any of them. pnpm 11 and later are not affected.

			All arguments are forwarded to %[1]spnpm%[1]s verbatim.

			To run %[1]spnpx%[1]s, which is %[1]spnpm dlx%[1]s, use %[1]sglab dependency-firewall pnpx <pnpx args>%[1]s. It checks the packages %[1]spnpx%[1]s downloads before running them.
		`, "`"),
		Example: heredoc.Doc(`
			# Install dependencies through the Dependency Firewall
			glab dependency-firewall pnpm install

			# Add a package through the Dependency Firewall
			glab dependency-firewall pnpm add left-pad
		`),
	})
}
