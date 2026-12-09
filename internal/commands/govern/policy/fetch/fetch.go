package fetch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/toolcallmatcher"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

// fetchTimeout bounds the whole command, because Claude Code waits for its
// SessionStart hook before the session starts. A refresh that fails keeps the
// saved snapshot, so waiting longer than a slow GitLab needs gains little.
// It stays well under Claude Code's default hook timeout of 60 seconds, so
// glab reports the failure instead of being killed.
const fetchTimeout = 15 * time.Second

type options struct {
	io        *iostreams.IOStreams
	config    func() config.Config
	executor  cmdutils.Executor
	apiClient func(repoHost string) (*api.Client, error)
	// projectDir is the folder the Claude Code session started in, or "".
	projectDir string
	hook       bool
}

// hookReply is what fetch prints as a Claude Code SessionStart hook. Claude
// Code shows systemMessage to the user, and does not add a JSON reply to the
// session's context the way it adds plain text.
type hookReply struct {
	SystemMessage string `json:"systemMessage"`
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:         f.IO(),
		config:     f.Config,
		executor:   f.Executor(),
		apiClient:  f.ApiClient,
		projectDir: os.Getenv(claudehooks.ProjectDirEnv),
	}

	cmd := &cobra.Command{
		Use:   "fetch",
		Short: "Save the GitLab AI tool-call policy snapshot of the current project. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			Get the AI tool-call policy snapshot of the GitLab project of the folder the Claude Code session started in, or of the current folder outside Claude Code, and save it for %[1]sglab minder policy pre-tool-use%[1]s to match tool calls against. Claude Code runs this command as a %[1]sSessionStart%[1]s hook. The project is resolved from the repository's remotes the way glab resolves it.

			When GitLab answers that no policy applies, the saved snapshot is replaced with an empty one, so the hook stops enforcing the policies that were removed. When GitLab serves no snapshot for the project, or the request fails, the saved snapshot is kept.

			The command does nothing when that folder has no GitLab remote glab has credentials for. The hook then falls back to the snapshot saved for the folder each tool call runs in, which may be old or missing.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Save the policy snapshot of the project in the current folder
			$ glab minder policy fetch
		`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
			"help:environment":     claudehooks.ProjectDirEnv + ": the folder the Claude Code session started in, which Claude Code sets for its hooks. The command takes the project from it before the current folder.\n",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return opts.run(cmd.Context())
		},
	}
	cmd.Flags().BoolVar(&opts.hook, "hook", false, "Reply as a Claude Code SessionStart hook: print only the warnings and a failed refresh, as a message for the user, on standard output.")
	cobra.CheckErr(cmd.Flags().MarkHidden("hook"))

	return cmd
}

func (o *options) run(ctx context.Context) error {
	err := o.refresh(ctx)
	if err != nil && o.hook {
		return o.reportRefreshFailure(err)
	}
	return err
}

// refresh saves the policy snapshot of the session's project, and reports the rules the hook
// will not enforce.
func (o *options) refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	dir := o.projectDir
	if dir == "" {
		var err error
		if dir, err = os.Getwd(); err != nil {
			return err
		}
	}
	host, project, err := gaig.AuthenticatedProjectForDir(ctx, o.executor, o.config(), dir)
	if errors.Is(err, gaig.ErrNoRemote) || errors.Is(err, gaig.ErrNotGitLab) || errors.Is(err, gaig.ErrNoCredentials) {
		o.infof("No GitLab project for %s: %s\n", text.SanitizeInline(dir), text.SanitizeInline(err.Error()))
		return nil
	}
	if err != nil {
		return err
	}
	path, err := policysnapshot.PathFor(gaig.StateDir(), host, project)
	if err != nil {
		return err
	}
	client, err := o.apiClient(host)
	if err != nil {
		return err
	}

	snapshot, err := policysnapshot.Fetch(ctx, client.Lab(), project)
	if errors.Is(err, policysnapshot.ErrNoSnapshot) {
		o.infof("%s Kept the saved policy snapshot of %s, if any: %v.\n", o.io.Color().WarnIcon(), text.SanitizeInline(project), err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w; kept the saved policy snapshot of %s, if any", err, text.SanitizeInline(project))
	}
	if err := policysnapshot.Write(path, snapshot); err != nil {
		return err
	}

	policies := "policies"
	if len(snapshot.Policies) == 1 {
		policies = "policy"
	}
	o.infof("%s Saved the policy snapshot of %s: %d %s.\n", o.io.Color().GreenCheck(), text.SanitizeInline(project), len(snapshot.Policies), policies)
	return o.reportUnenforced(snapshot)
}

// infof reports progress. Claude Code reads a hook's standard output, so a
// hook reports it on standard error, which Claude Code shows only in debug
// output.
func (o *options) infof(format string, a ...any) {
	if o.hook {
		o.io.LogErrorf(format, a...)
		return
	}
	o.io.LogInfof(format, a...)
}

// reportRefreshFailure tells the user, as a hook, that the snapshot was not
// refreshed, and exits 0. Claude Code shows the error of a hook that fails
// only in its debug output, while the saved snapshot is still enforced.
func (o *options) reportRefreshFailure(err error) error {
	o.io.LogErrorf("%s\n", err)
	return o.io.PrintJSON(hookReply{SystemMessage: "glab: could not refresh the AI tool-call policies, so any saved ones are still enforced. Run 'glab minder policy fetch' for details."})
}

// reportUnenforced names the rules that the hook will not enforce: those
// GitLab could not turn into patterns, such as custom Rego rules, and those
// this glab cannot compile.
func (o *options) reportUnenforced(snapshot *policysnapshot.Snapshot) error {
	names := make(map[uint64]string, len(snapshot.Policies))
	for _, policy := range snapshot.Policies {
		names[policy.ID] = policy.Name
	}
	var warnings []string
	for _, rule := range snapshot.SkippedRules {
		warnings = append(warnings, fmt.Sprintf("not enforcing policy %d (%q) rule %d: glab cannot check %s rules on your computer", rule.PolicyID, names[rule.PolicyID], rule.RuleIndex+1, text.SanitizeInline(rule.Type)))
	}
	_, skipped := toolcallmatcher.Compile(snapshot)
	for _, err := range skipped {
		warnings = append(warnings, "not enforcing "+text.SanitizeInline(err.Error()))
	}

	if !o.hook {
		for _, warning := range warnings {
			o.io.LogErrorf("%s %s\n", o.io.Color().WarnIcon(), warning)
		}
		return nil
	}
	if len(warnings) == 0 {
		return nil
	}
	return o.io.PrintJSON(hookReply{SystemMessage: "glab: " + strings.Join(warnings, "\nglab: ")})
}
