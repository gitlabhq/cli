// Package jobproxy implements `glab dependency-firewall job-proxy`: a job-level
// Dependency Firewall proxy that one CI/CD job starts once and routes all of its
// package managers through, instead of wrapping each package-manager command.
package jobproxy

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	cmdServe "gitlab.com/gitlab-org/cli/internal/commands/df/jobproxy/serve"
	cmdStart "gitlab.com/gitlab-org/cli/internal/commands/df/jobproxy/start"
	cmdStop "gitlab.com/gitlab-org/cli/internal/commands/df/jobproxy/stop"
	"gitlab.com/gitlab-org/cli/internal/text"
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "job-proxy <command>",
		Short:   "Run one Dependency Firewall proxy for a whole CI/CD job. (EXPERIMENTAL)",
		Aliases: []string{"session"},
		Long: heredoc.Docf(`
			Run a single Dependency Firewall inspection proxy for the length of a CI/CD job and route the job's package managers through it, instead of wrapping each package-manager command with %[1]sglab dependency-firewall npm%[1]s and the like.

			Start it once at the beginning of the job, in %[1]sbefore_script%[1]s, and evaluate its output with %[1]seval%[1]s. The output sets the environment variables that route the job's package managers through the proxy and make them trust its certificate. The command requires %[1]sgit%[1]s in the job image, unless you set %[1]sGITLAB_REPO%[1]s to %[1]s$CI_PROJECT_PATH%[1]s.

			The proxy checks each package the job downloads or publishes against the policy for the current project, refuses blocked packages, and records blocked and flagged packages in %[1]s.gitlab/df/ci-log.json%[1]s. Run %[1]sglab dependency-firewall ci-summary%[1]s as the last command in %[1]sscript%[1]s, not in %[1]safter_script%[1]s, to fail the job when a package was blocked. GitLab ignores the exit code of %[1]safter_script%[1]s.

			By default, only package managers go through the proxy, so the project's own code and tests reach the network as they would without it. With %[1]sjob-proxy start --scope job%[1]s, the whole job's HTTP and HTTPS traffic goes through the proxy, so it also covers tools that are not package managers, such as a raw %[1]scurl%[1]s of a tarball.

			Traffic that isn't a package download, such as a call to a service container, is forwarded unchanged. Traffic that isn't HTTP, such as gRPC, passes through the proxy without being decrypted.

			The command preserves your existing configuration. It keeps your %[1]sNO_PROXY%[1]s and, when a corporate egress proxy is configured through %[1]sHTTPS_PROXY%[1]s, chains to it. When npm, Yarn, pip, Cargo or Maven has a proxy of its own, set in its proxy variables (such as %[1]sPIP_PROXY%[1]s) or its user and global configuration files (such as %[1]s~/.npmrc%[1]s, %[1]spip.conf%[1]s, or the %[1]sconf/settings.xml%[1]s of the %[1]smvn%[1]s on %[1]sPATH%[1]s), that manager's traffic goes through that proxy instead, as it does with the per-command wrappers, and the command prints which settings it used.

			pip's proxy is read as %[1]spip install%[1]s reads it, from the %[1]s[install]%[1]s or %[1]s[global]%[1]s section. When Yarn 1's settings name no proxy, Yarn traffic uses %[1]shttpsProxy%[1]s from %[1]s~/.yarnrc.yml%[1]s, except for hosts in %[1]sNO_PROXY%[1]s, because the job can run Yarn 2 or later from a subdirectory. Proxy settings in project files are ignored.

			Maven prefers a %[1]s<proxy>%[1]s in its user settings, such as %[1]s~/.m2/settings.xml%[1]s, to the job-level proxy for that proxy's protocol. An active %[1]shttps%[1]s proxy there takes Maven's downloads from https repositories, except for hosts in its %[1]snonProxyHosts%[1]s, and those downloads bypass the firewall. An active %[1]shttp%[1]s proxy, the default protocol, takes only plain-HTTP repositories, and Maven's https traffic goes through the job-level proxy, which then uses the proxy Maven would have picked: an %[1]shttps%[1]s proxy from the user or global settings if there is one, otherwise that %[1]shttp%[1]s proxy. The command warns about the repositories that bypass the firewall.

			It adds the proxy certificate to your trust rather than replacing it: it installs the certificate into the system trust store and, for tools that read a CA bundle instead, writes a bundle that is your existing trust plus the proxy certificate. Maven and Gradle get a truststore of their own instead, so the proxy's connections to registries trust the JVM truststore they would have loaded, as %[1]sglab dependency-firewall maven%[1]s and %[1]sglab dependency-firewall gradle%[1]s do. Like those commands, it warns when a truststore option that Maven or Gradle applies later, such as one in %[1]s_JAVA_OPTIONS%[1]s, would replace the truststore it gives them.

			Gradle applies proxy settings from %[1]sgradle.properties%[1]s over its environment, so for Gradle the command also writes an init script into the %[1]sinit.d%[1]s directory of the Gradle user home, which %[1]sjob-proxy stop%[1]s removes. The script routes Gradle through the proxy whatever %[1]sgradle.properties%[1]s or %[1]s-D%[1]s on the command line sets for %[1]shttp.proxyHost%[1]s, %[1]shttp.proxyPort%[1]s, %[1]shttps.proxyHost%[1]s, %[1]shttps.proxyPort%[1]s and %[1]shttp.nonProxyHosts%[1]s, and applies only to builds run with the variables the command exports. The proxy does not use Gradle's own proxy settings for its outbound connections.

			The Gradle user home is the one %[1]s-Dgradle.user.home%[1]s in %[1]sGRADLE_OPTS%[1]s or %[1]sJAVA_OPTS%[1]s sets, else %[1]sGRADLE_USER_HOME%[1]s, else %[1]s~/.gradle%[1]s. Set it before you run %[1]sjob-proxy start%[1]s. A build that sets another user home with %[1]s-g%[1]s doesn't run the script.
		`, "`") + text.ExperimentalString,
	}
	cmd.AddCommand(cmdStart.NewCmd(f))
	cmd.AddCommand(cmdStop.NewCmd(f))
	cmd.AddCommand(cmdServe.NewCmd(f))
	return cmd
}
