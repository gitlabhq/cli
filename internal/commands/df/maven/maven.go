package maven

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/df/dfcmd"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	return dfcmd.NewProxyCmd(f, dfcmd.ProxySpec{
		Manager: pm.Maven,
		Use:     "maven <mvn args>",
		Aliases: []string{"mvn"},
		Entrypoints: []dfcmd.Entrypoint{
			{Name: "mvnw", Manager: pm.Mvnw},
		},
		Short: "Run Maven through the GitLab Dependency Firewall.",
		Long: heredoc.Docf(`
			Run the Maven binary (%[1]smvn%[1]s) through the GitLab Dependency Firewall. The command checks each package download and upload against the policy for the current project, refuses blocked packages, and summarizes the results after the run.

			The command uses your package manager's registry or index configuration, and does not modify it.

			The command checks %[1]s.jar%[1]s, %[1]s.pom%[1]s, %[1]s.aar%[1]s, %[1]s.war%[1]s, %[1]s.ear%[1]s, %[1]s.zip%[1]s, %[1]s.tar.gz%[1]s, %[1]s.tgz%[1]s, %[1]s.exe%[1]s, %[1]s.klib%[1]s, %[1]s.nar%[1]s, %[1]s.hpi%[1]s, and %[1]s.jpi%[1]s files, including timestamped snapshot files. It does not check checksum and signature files (%[1]s.md5%[1]s, %[1]s.sha1%[1]s, %[1]s.sha256%[1]s, %[1]s.sha512%[1]s, and %[1]s.asc%[1]s).

			The command runs %[1]smvn%[1]s from your %[1]sPATH%[1]s. To run the Maven Wrapper, use %[1]smvnw%[1]s instead of %[1]smaven%[1]s, for example %[1]sglab dependency-firewall mvnw verify%[1]s. It runs the %[1]smvnw%[1]s script (%[1]smvnw.cmd%[1]s on Windows) in the current directory, and never looks for the script on your %[1]sPATH%[1]s or in a parent directory, so run it from the directory that holds the script.

			The Maven Wrapper downloads the Maven distribution it pins on its first run. When the %[1]smvnw%[1]s script downloads it with %[1]scurl%[1]s or %[1]swget%[1]s, the firewall checks it as %[1]sorg.apache.maven:apache-maven%[1]s. When %[1]smaven-wrapper.jar%[1]s downloads it, the download does not go through the firewall. The wrapper must pin Maven 3.9 or later. If it pins an earlier version, the command exits before running the wrapper.

			Maven does not download artifacts already cached in %[1]s~/.m2/repository/%[1]s, so the firewall does not check them. Clear the cache to check them again.

			All arguments are forwarded to %[1]smvn%[1]s or %[1]smvnw%[1]s verbatim.
		`, "`"),
		Example: heredoc.Doc(`
			# Build a project through the Dependency Firewall
			glab dependency-firewall maven verify

			# Resolve dependencies through the Dependency Firewall
			glab dependency-firewall maven dependency:resolve

			# Build a project with the Maven Wrapper through the Dependency Firewall
			glab dependency-firewall mvnw verify

			# Deploy a project through the Dependency Firewall
			glab dependency-firewall maven deploy
		`),
	})
}
