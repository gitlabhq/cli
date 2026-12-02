package npm

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/df/dfcmd"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	return dfcmd.NewProxyCmd(f, dfcmd.ProxySpec{
		Manager:     pm.NPM,
		Use:         "npm <npm args>",
		Entrypoints: []dfcmd.Entrypoint{{Name: "npx", Manager: pm.Npx}},
		Short:       "Run npm through the GitLab Dependency Firewall.",
		Long: heredoc.Docf(`
			Run the npm binary through the GitLab Dependency Firewall. The command checks each package download and upload against the policy for the current project, refuses blocked packages, and summarizes the results after the run.

			The command uses your package manager's registry or index configuration, and does not modify it.

			All arguments are forwarded to npm verbatim.

			To run %[1]snpx%[1]s, which is %[1]snpm exec%[1]s, use %[1]sglab dependency-firewall npx <npx args>%[1]s. It checks the packages %[1]snpx%[1]s downloads before running them.
		`, "`"),
		Example: heredoc.Doc(`
			# Install dependencies through the Dependency Firewall
			glab dependency-firewall npm install

			# Install a package through the Dependency Firewall
			glab dependency-firewall npm install left-pad

			# Clean install from the lockfile through the Dependency Firewall
			glab dependency-firewall npm ci

			# Publish a package through the Dependency Firewall
			glab dependency-firewall npm publish
		`),
	})
}
