package pip

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/df/dfcmd"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	return dfcmd.NewProxyCmd(f, dfcmd.ProxySpec{
		Manager: pm.Pip,
		Use:     "pip <pip args>",
		Entrypoints: []dfcmd.Entrypoint{
			{Name: "pip3", Manager: pm.Pip3},
			{Name: "python", Manager: func() pm.PackageManager { return pm.PythonPip("python") }},
			{Name: "python3", Manager: func() pm.PackageManager { return pm.PythonPip("python3") }},
		},
		Short: "Run Pip through the GitLab Dependency Firewall.",
		Long: heredoc.Docf(`
			Run the Pip binary through the GitLab Dependency Firewall. The command checks each package download and upload against the policy for the current project, refuses blocked packages, and summarizes the results after the run.

			The command uses your package manager's registry or index configuration, and does not modify it.

			Package names are normalized as described in PEP 503, so %[1]sFlask_Login%[1]s and %[1]sflask-login%[1]s are treated as the same package.

			All arguments are forwarded to %[1]spip%[1]s verbatim, except %[1]s--proxy%[1]s, whose value glab uses as its outbound proxy. With %[1]s--isolated%[1]s, which makes pip skip %[1]sPIP_PROXY%[1]s, glab passes its own proxy and CA to pip as %[1]s--proxy%[1]s and %[1]s--cert%[1]s, in place of yours.

			To run pip as %[1]spip3%[1]s, %[1]spython -m pip%[1]s, or %[1]spython3 -m pip%[1]s, use that name instead of %[1]spip%[1]s, for example %[1]sglab dependency-firewall python3 -m pip install requests%[1]s. The %[1]spython%[1]s and %[1]spython3%[1]s names run only %[1]s-m pip%[1]s.
		`, "`"),
		Example: heredoc.Doc(`
			# Install a package through the Dependency Firewall
			glab dependency-firewall pip install requests

			# Install from a requirements file through the Dependency Firewall
			glab dependency-firewall pip install -r requirements.txt

			# Run pip as a Python module through the Dependency Firewall
			glab dependency-firewall python3 -m pip install -r requirements.txt
		`),
	})
}
