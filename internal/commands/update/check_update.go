package update

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/hashicorp/go-version"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/binarymgr"
	"gitlab.com/gitlab-org/cli/internal/binarymgr/binaries"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/installed"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/remote"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/utils"
)

const (
	defaultProjectURL = "https://gitlab.com/gitlab-org/cli"
	commandUse        = "check-update"
)

var commandAliases = []string{"update"}

type checkUpdateOptions struct {
	installMethodDetector func() InstallMethod
	discoverSkills        SkillDiscoverer
	getRemoteSkill        RemoteSkillGetter
}

func resolveCheckUpdateOptions(opts ...CheckUpdateOption) *checkUpdateOptions {
	options := &checkUpdateOptions{
		installMethodDetector: DetectInstallMethod,
		discoverSkills:        installed.Discover,
		getRemoteSkill:        remote.Get,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(options)
		}
	}
	return options
}

type CheckUpdateOption func(*checkUpdateOptions)

func WithInstallMethodDetector(detector func() InstallMethod) CheckUpdateOption {
	return func(o *checkUpdateOptions) {
		if detector != nil {
			o.installMethodDetector = detector
		}
	}
}

func WithSkillDiscoverer(discoverer SkillDiscoverer) CheckUpdateOption {
	return func(o *checkUpdateOptions) {
		if discoverer != nil {
			o.discoverSkills = discoverer
		}
	}
}

func WithRemoteSkillGetter(getter RemoteSkillGetter) CheckUpdateOption {
	return func(o *checkUpdateOptions) {
		if getter != nil {
			o.getRemoteSkill = getter
		}
	}
}

func NewCheckUpdateCmd(f cmdutils.Factory, opts ...CheckUpdateOption) *cobra.Command {
	cmd := &cobra.Command{
		Use:   commandUse,
		Short: "Check for the latest glab version.",
		Long: heredoc.Docf(`
		Checks for the latest version of glab available on GitLab.com.

		When you run this command explicitly, glab always checks for updates,
		even if the previous check was less than 24 hours ago.

		When glab runs this check automatically after other commands, it
		checks for updates at most once every 24 hours.

		When glab runs under a coding agent, the automatic check also prints a one-line notice if installed agent skills are out of date. It prints at most once every 24 hours, or after every command if glab can't save its configuration, for example in a read-only sandbox. There it lists only skills installed in the project, which the agent can update. The notice follows the %[1]snotify_skill_updates%[1]s setting.

		When you run this command, glab also reports updates for the GitLab Duo CLI, GitLab Orbit CLI, and GitLab Endpoint Agent Platform (Linux only) binaries, if they are installed.

		To turn off the automatic update check, run
		%[1]sglab config set check_update false%[1]s. To turn it back on,
		run %[1]sglab config set check_update true%[1]s.
		`, "`"),
		Example: heredoc.Doc(`
		# Check for the latest glab version
		glab check-update

		# Check for the latest glab version using the alias
		glab update
		`),
		Aliases:           commandAliases,
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return CheckUpdateExplicit(cmd.Context(), f, opts...)
		},
	}

	return cmd
}

func CheckUpdate(f cmdutils.Factory, silentSuccess bool) error {
	return checkUpdate(f, silentSuccess, false, resolveCheckUpdateOptions())
}

// CheckUpdateExplicit performs an update check when explicitly invoked by the user.
// Unlike automatic checks, this bypasses the 24-hour throttle. Managed binaries
// are only checked here because each one already checks for updates when it runs.
func CheckUpdateExplicit(ctx context.Context, f cmdutils.Factory, opts ...CheckUpdateOption) error {
	if err := checkUpdate(f, false, true, resolveCheckUpdateOptions(opts...)); err != nil {
		return err
	}
	for _, spec := range binaries.All() {
		runner := &binarymgr.Runner{IO: f.IO(), Cfg: f.Config(), Spec: spec, Manager: binarymgr.NewManager(f.IO(), spec)}
		if err := runner.ReportUpdate(ctx); err != nil {
			f.IO().LogErrorf("%s %s\n", f.IO().Color().WarnIcon(), err)
		}
	}
	return nil
}

func checkUpdate(f cmdutils.Factory, silentSuccess bool, forceCheck bool, opts *checkUpdateOptions) error {
	isCodingAgent := f.BuildInfo().CodingAgent != ""
	moreThan24hAgo, localOnly, err := checkLastUpdate(f, forceCheck, isCodingAgent)
	if err != nil {
		return err
	}
	// if the last update check was less than 24h ago we skip the version check
	// (unless this is a forced check from explicit command invocation)
	if !moreThan24hAgo {
		return nil
	}

	discover := sync.OnceValues(opts.discoverSkills)
	if localOnly {
		discover = projectSkillsOnly(discover)
	}
	// The throttle can't persist, so automatic network lookups would repeat on every
	// command. Only the local bundled-skill comparison is cheap enough. An
	// explicit check or GLAB_CHECK_UPDATE bypasses the throttle by design, so it
	// still hits the network.
	if localOnly && !forceCheck && !isEnvForcingUpdate() {
		writeAgentSkillUpdateLine(f.IO(), bundledSkillUpdates(f.Config(), discover))
		return nil
	}

	relErr := checkLatestRelease(f, silentSuccess, opts.installMethodDetector)

	// Remote lookups piggyback on the 24h throttle and run only when the
	// release check reached gitlab.com: where it is unreachable, each lookup
	// would wait for its own timeout. Bundled skills are local, so a release
	// failure must not hide them from agents; humans get them from
	// MaybeShowPostUpgradeBanner.
	cfg := f.Config()
	var remoteNames []string
	if relErr == nil {
		remoteNames = remoteSkillUpdates(cfg, discover, opts.getRemoteSkill)
	}
	if isCodingAgent {
		writeAgentSkillUpdateLine(f.IO(), dedupeNames(bundledSkillUpdates(cfg, discover), remoteNames))
	} else {
		writeSkillUpdateBlock(f.IO(), remoteNames)
	}
	return relErr
}

// checkLatestRelease compares the running version against the latest glab
// release and reports an available update.
func checkLatestRelease(f cmdutils.Factory, silentSuccess bool, detectInstallMethod func() InstallMethod) error {
	// Create an unauthenticated API client to check for updates on the public gitlab.com/gitlab-org/cli project.
	// We explicitly avoid using user credentials since:
	// 1. The releases endpoint is public and doesn't require authentication
	// 2. Using user credentials (especially from GITLAB_TOKEN env var) can cause issues
	//    when users have tokens for self-hosted instances that aren't valid for gitlab.com
	apiClient, err := f.GitLabComClient()
	if err != nil {
		return err
	}
	gitlabClient := apiClient.Lab()

	releases, _, err := gitlabClient.Releases.ListReleases(
		"gitlab-org/cli", &gitlab.ListReleasesOptions{ListOptions: gitlab.ListOptions{Page: 1, PerPage: 1}})
	if err != nil {
		// When GitLab is down it answers with an HTML maintenance page, and the API
		// client's error carries the whole page. The status code says enough.
		if errResp, ok := errors.AsType[*gitlab.ErrorResponse](err); ok {
			return fmt.Errorf("failed checking for glab updates: %s responded with HTTP %d", glinstance.DefaultHostname, errResp.StatusCode)
		}
		return fmt.Errorf("failed checking for glab updates: %s", err.Error())
	}
	if len(releases) < 1 {
		return errors.New("no release found for glab")
	}
	latestRelease := releases[0]
	releaseURL := fmt.Sprintf("%s/-/releases/%s", defaultProjectURL, latestRelease.TagName)

	buildInfo := f.BuildInfo()
	version := buildInfo.Version

	if isOlderVersion(latestRelease.Name, version) {
		writeUpdateAvailable(f.IO(), version, latestRelease.TagName, releaseURL, detectInstallMethod(), buildInfo.CodingAgent)
	} else if !silentSuccess {
		c := f.IO().Color()
		f.IO().LogErrorf("%v",
			c.Green("You are using the latest version of glab\n"))
	}
	return nil
}

// writeUpdateAvailable renders the "update available" nudge to stderr. When a
// coding agent is detected it emits a single bracketed line phrased as a
// suggestion the agent can relay; otherwise it emits a multi-line, colored
// notice for humans. When the install method is unknown the upgrade-command
// segments are dropped and only the release-notes URL is shown.
func writeUpdateAvailable(io *iostreams.IOStreams, currentVersion, latestVersion, releaseURL string, method InstallMethod, codingAgent string) {
	if codingAgent != "" {
		writeAgentUpdateLine(io, currentVersion, latestVersion, releaseURL, method)
		return
	}
	writeHumanUpdateBlock(io, currentVersion, latestVersion, releaseURL, method)
}

func writeAgentUpdateLine(io *iostreams.IOStreams, currentVersion, latestVersion, releaseURL string, method InstallMethod) {
	var b strings.Builder
	fmt.Fprintf(&b, "[glab] Update available: %s → %s", currentVersion, latestVersion) //nolint:forbidigo // writing to strings.Builder, not stdout/stderr
	if method.UpgradeCommand != "" {
		fmt.Fprintf(&b, " (installed via %s). Suggested upgrade command: `%s`.", method.Name, method.UpgradeCommand) //nolint:forbidigo // writing to strings.Builder, not stdout/stderr
	} else {
		b.WriteString(".")
	}
	fmt.Fprintf(&b, " Release notes: %s\n", releaseURL) //nolint:forbidigo // writing to strings.Builder, not stdout/stderr
	io.LogErrorf("%s", b.String())
}

func writeHumanUpdateBlock(io *iostreams.IOStreams, currentVersion, latestVersion, releaseURL string, method InstallMethod) {
	c := io.Color()
	// Leading blank line separates the banner from the preceding command
	// output so the nudge doesn't cram against e.g. `glab mr list` results.
	io.LogError("")
	io.LogError(c.Yellow("A new version of glab is available"))
	io.LogErrorf("  %s → %s\n", c.Red(currentVersion), c.Green(latestVersion))
	if method.UpgradeCommand != "" {
		io.LogErrorf("  Run: %s\n", method.UpgradeCommand)
	}
	io.LogErrorf("  Release notes: %s\n", releaseURL)
}

// ShouldSkipUpdate decides whether to suppress the post-command update
// banner, "what's new" nudge, and skill-update check.
//
// previousCommand is the raw first argument from
// `expand.ExpandAlias(cfg, os.Args, nil)`, i.e. `os.Args[1]` after alias
// expansion — not a parsed `cobra.Command.Name()`. That means flag forms
// like `-v` and `--version` arrive verbatim and can be matched here
// (see cmd/glab/main.go where `argCommand := expandedArgs[0]` is the
// value passed in).
//
// Skip reasons:
//   - check-update / update: would re-run the check we just ran, and
//     adds latency to new shells if users set `check_update=false` to
//     avoid it.
//   - completion: same shell-start latency concern.
//   - git-credential / credential-helper: would interfere with Git's
//     credential protocol on stderr.
//   - whatsnew: the user just read the changelog; don't pitch it back.
//   - version / -v / --version: the user just asked "what version do I
//     have?" — trailing the answer with a "what's new" and skill-updates
//     pitch is noise, and also keeps `2>&1`-style automation clean.
func ShouldSkipUpdate(previousCommand string) bool {
	isCheckUpdate := previousCommand == commandUse || utils.PresentInStringSlice(commandAliases, previousCommand)
	isCompletion := previousCommand == "completion"
	isGitCredential := previousCommand == "git-credential"
	isCredentialHelper := previousCommand == "credential-helper"
	isWhatsNew := previousCommand == "whatsnew"
	isVersion := previousCommand == "version" || previousCommand == "-v" || previousCommand == "--version"

	return isCheckUpdate || isCompletion || isGitCredential || isCredentialHelper || isWhatsNew || isVersion
}

func isOlderVersion(latestVersion, appVersion string) bool {
	latestVersion = strings.TrimSpace(latestVersion)
	appVersion = strings.TrimSpace(appVersion)

	vv, ve := version.NewVersion(latestVersion)
	vw, we := version.NewVersion(appVersion)

	return ve == nil && we == nil && vv.GreaterThan(vw)
}

// checkLastUpdate reports whether the 24-hour throttle has elapsed (always true
// when forceCheck is set or GLAB_CHECK_UPDATE forces it) and records the check time.
//
// localOnly is true when a coding agent could not save the check timestamp, so
// the caller must not make network requests.
func checkLastUpdate(f cmdutils.Factory, forceCheck bool, isCodingAgent bool) (bool, bool, error) {
	const updateCheckInterval = 24 * time.Hour
	cfg := f.Config()

	// We don't care when the command was run if the environment variable is forcing an update
	// or if this is an explicit command invocation (forceCheck = true)
	if isEnvForcingUpdate() || forceCheck {
		localOnly, err := updateLastCheckTimestamp(cfg, isCodingAgent)
		return err == nil, localOnly, err
	}

	last_update, err := cfg.Get("", "last_update_check_timestamp")
	if err != nil {
		return false, false, err
	}

	// this might be the first time running the command, so last_update might be empty
	// we want to save the current time and check for an update
	if last_update == "" {
		localOnly, err := updateLastCheckTimestamp(cfg, isCodingAgent)
		return err == nil, localOnly, err
	}

	last_update_time, err := time.Parse(time.RFC3339, last_update)
	if err != nil {
		return false, false, err
	}

	// if the last check was more than 24h ago we check for an update
	if time.Since(last_update_time) <= updateCheckInterval {
		return false, false, nil
	}
	localOnly, err := updateLastCheckTimestamp(cfg, isCodingAgent)
	return err == nil, localOnly, err
}

// isEnvForcingUpdate - returns true if the environment variable `GLAB_CHECK_UPDATE` is set to true
func isEnvForcingUpdate() bool {
	if envVal, ok := os.LookupEnv("GLAB_CHECK_UPDATE"); ok {
		switch strings.ToUpper(envVal) {
		case "TRUE", "YES", "Y", "1":
			return true
		case "FALSE", "NO", "N", "0":
			return false
		}
	}
	// if the value is not set or is not a valid value
	return false
}

// updateLastCheckTimestamp - saves the current time as last_update_check_timestamp to config.yml
//
// Coding agents often run in sandboxes where the config directory is read-only.
// For them a failed save is logged at debug level and reported as localOnly
// instead of an error. The 24h throttle can't persist there, so callers skip
// the network lookups it would otherwise limit.
func updateLastCheckTimestamp(cfg config.Config, isCodingAgent bool) (bool, error) {
	err := cfg.Set("", "last_update_check_timestamp", time.Now().Format(time.RFC3339))
	if err == nil {
		err = cfg.Write()
	}
	if err != nil && isCodingAgent {
		dbg.Debugf("update check: could not save last check timestamp: %s", err)
		return true, nil
	}
	return false, err
}

// PrintUpdateError prints update check errors with helpful formatting and context.
// This is specifically for errors that occur during background update checks,
// not main command execution errors.
func PrintUpdateError(streams *iostreams.IOStreams, err error, cmd *cobra.Command, debug bool) {
	color := streams.Color()

	var dnsError *net.DNSError
	if errors.As(err, &dnsError) {
		streams.LogErrorf("%s error connecting to %s\n", color.FailedIcon(), dnsError.Name)
		if debug {
			streams.LogError(color.FailedIcon(), dnsError)
		}
		streams.LogInfof("%s Check your internet connection and status.gitlab.com. If on GitLab Self-Managed, run 'sudo gitlab-ctl status' on your server.\n", color.DotWarnIcon())
	} else {
		var exitError *cmdutils.ExitError
		if errors.As(err, &exitError) {
			streams.LogErrorf("%s %s %s=%s\n", color.FailedIcon(), color.Bold(exitError.Details), color.Red("error"), exitError.Err)
		} else {
			streams.LogError("ERROR:", err)

			var flagError *cmdutils.FlagError
			if errors.As(err, &flagError) || strings.HasPrefix(err.Error(), "unknown command ") {
				if cmd != nil {
					streams.LogInfof("Try '%s --help' for more information.", cmd.CommandPath())
				} else {
					streams.LogInfof("Try --help for more information.")
				}
			}
		}
	}

	if cmd != nil {
		streams.LogError()
	}
}
