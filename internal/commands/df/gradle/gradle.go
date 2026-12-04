package gradle

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/df/dfcmd"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	return dfcmd.NewProxyCmd(f, dfcmd.ProxySpec{
		Manager: pm.Gradle,
		Use:     "gradle <gradle args>",
		Entrypoints: []dfcmd.Entrypoint{
			{Name: "gradlew", Manager: pm.Gradlew},
		},
		Short: "Run Gradle through the GitLab Dependency Firewall.",
		Long: heredoc.Docf(`
			Run the Gradle binary through the GitLab Dependency Firewall. The command checks each package download and upload against the policy for the current project, refuses blocked packages, and summarizes the results after the run.

			The command uses your package manager's registry or index configuration, and does not modify it.

			The command runs %[1]sgradle%[1]s from your %[1]sPATH%[1]s. To run the Gradle Wrapper, use %[1]sgradlew%[1]s instead of %[1]sgradle%[1]s, for example %[1]sglab dependency-firewall gradlew build%[1]s. It runs the %[1]sgradlew%[1]s script (%[1]sgradlew.bat%[1]s on Windows) in the current directory, and never looks for the script on your %[1]sPATH%[1]s or in a parent directory, so run it from the directory that holds the script.

			The Gradle Wrapper downloads the Gradle distribution it pins on its first run. The firewall routes that download through the proxy but does not check it, because it is not a package file.

			Gradle does not download artifacts already cached in %[1]s~/.gradle/caches/%[1]s, so the firewall does not check them. Clear the cache to check them again.

			All arguments are forwarded to %[1]sgradle%[1]s or %[1]sgradlew%[1]s verbatim, except %[1]s-D%[1]s options for %[1]shttp.proxyHost%[1]s, %[1]shttp.proxyPort%[1]s, %[1]shttps.proxyHost%[1]s, %[1]shttps.proxyPort%[1]s, and %[1]shttp.nonProxyHosts%[1]s. glab sets these to route Gradle through the firewall, and uses your HTTPS proxy and %[1]shttp.nonProxyHosts%[1]s values as its outbound proxy settings.
		`, "`"),
		Example: heredoc.Doc(`
			# Build a project through the Dependency Firewall
			glab dependency-firewall gradle build

			# List dependencies through the Dependency Firewall
			glab dependency-firewall gradle dependencies

			# Build a project with the Gradle Wrapper through the Dependency Firewall
			glab dependency-firewall gradlew build
		`),
	})
}
