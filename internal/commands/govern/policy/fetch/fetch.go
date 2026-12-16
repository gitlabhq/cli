package fetch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/toolcallmatcher"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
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

const logPrefix = "glab minder policy fetch"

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

			The command does nothing when that folder has no GitLab remote, or glab has no credentials for its host and no policies are saved for its project. The hook then falls back to the snapshot saved for the folder each tool call runs in, which may be old or missing. When glab is not logged in, its login has expired, or GitLab refuses its token, the command tells you to log in with %[1]sglab auth login%[1]s, or to replace the token in the environment variable GitLab refused. As a hook, it tells you only when policies are saved for the project.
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
	host, project, err := gaig.BaseProjectForDir(ctx, o.executor, o.config(), dir)
	if errors.Is(err, gaig.ErrNoRemote) || errors.Is(err, gaig.ErrNotGitLab) {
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
	client, err := o.client(ctx, host)
	if errors.Is(err, gaig.ErrNoCredentials) || errors.Is(err, api.ErrUnauthenticated) || errors.Is(err, api.ErrLoginExpired) {
		return o.loginFailure(&loginError{host: host, project: project, err: err}, path)
	}
	if err != nil {
		return fmt.Errorf("%w; kept the saved policy snapshot of %s, if any", err, text.SanitizeInline(project))
	}

	snapshot, err := policysnapshot.Fetch(ctx, client.Lab(), project)
	if errors.Is(err, policysnapshot.ErrNoSnapshot) {
		o.infof("%s Kept the saved policy snapshot of %s, if any: %v.\n", o.io.Color().WarnIcon(), text.SanitizeInline(project), err)
		return nil
	}
	if gitlab.HasStatusCode(err, http.StatusUnauthorized) {
		_, envToken := config.GetFromEnvWithSource("token")
		return o.loginFailure(&loginError{host: host, project: project, envToken: envToken, err: err}, path)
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

// client returns the API client of host, after renewing its OAuth2 token, so
// a host glab is logged out of, or a login it cannot renew, fails before
// GitLab could answer 401.
func (o *options) client(ctx context.Context, host string) (*api.Client, error) {
	if !gaig.CanAuthenticate(o.config(), host) {
		return nil, fmt.Errorf("%w: %s", gaig.ErrNoCredentials, host)
	}
	client, err := o.apiClient(host)
	if err != nil {
		return nil, err
	}
	if _, err := client.Credential(ctx); err != nil && !errors.Is(err, api.ErrUnsupportedAuthSource) {
		return nil, err
	}
	return client, nil
}

// loginFailure completes a refresh that only logging in fixes, from the
// snapshot saved at path. Like a folder without a GitLab project, a host
// without credentials whose project has no policies saved is no failure.
func (o *options) loginFailure(login *loginError, path string) error {
	login.saved = savedPolicies(path)
	login.enforced = gaig.CanAuthenticate(o.config(), login.host)
	dbg.Debugf("%s: %s: %v", logPrefix, login.host, login.err)
	if login.saved == nil && !login.enforced {
		o.infof("Not refreshing the policy snapshot of %s: %s\n", text.SanitizeInline(login.project), login.cause())
		return nil
	}
	return login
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
	if login, ok := errors.AsType[*loginError](err); ok {
		// The hooks run in every project, and every new glab config has a
		// gitlab.com host without a token, so the hook asks to log in only
		// when the project has policies saved, which proves they apply.
		if login.saved == nil {
			return nil
		}
		return o.io.PrintJSON(hookReply{SystemMessage: login.hookMessage()})
	}
	return o.io.PrintJSON(hookReply{SystemMessage: "glab: could not refresh the AI tool-call policies, so any saved ones are still enforced. Run 'glab minder policy fetch' for details."})
}

// loginError is a refresh that only logging in to host, or replacing the
// token in envToken, can fix.
type loginError struct {
	host    string
	project string
	// saved is the snapshot saved for the project, or nil when it has no
	// policies.
	saved *policysnapshot.Snapshot
	// enforced is whether the pre-tool-use hook enforces saved, which it does
	// on a host glab has credentials for, even refused ones.
	enforced bool
	// envToken is the environment variable of a token GitLab refused.
	envToken string
	err      error
}

// Error leaves out the text of err, which can carry advice of its own, such
// as another glab auth login command than remedy.
func (e *loginError) Error() string {
	return fmt.Sprintf("%s; kept the saved policy snapshot of %s, if any; %s", e.cause(), text.SanitizeInline(e.project), e.remedy())
}

func (e *loginError) Unwrap() error {
	return e.err
}

func (e *loginError) remedy() string {
	if e.envToken != "" {
		return "replace the token in " + e.envToken
	}
	return fmt.Sprintf("run `glab auth login --hostname %s`", text.SanitizeInline(e.host))
}

func (e *loginError) cause() string {
	host := text.SanitizeInline(e.host)
	switch {
	case errors.Is(e.err, gaig.ErrNoCredentials), errors.Is(e.err, api.ErrUnauthenticated):
		return "glab is not logged in to " + host
	case errors.Is(e.err, api.ErrLoginExpired):
		return "glab's login to " + host + " has expired"
	case e.envToken != "":
		return "GitLab refused the token in " + e.envToken
	}
	return "GitLab refused glab's token for " + host
}

func (e *loginError) hookMessage() string {
	host := text.SanitizeInline(e.host)
	saved := fmt.Sprintf("The saved policies from %s are not enforced until you log in.", generatedOn(e.saved))
	if e.enforced {
		saved = fmt.Sprintf("The saved policies from %s are still enforced.", generatedOn(e.saved))
	}
	remedy := fmt.Sprintf("Run 'glab auth login --hostname %s' in a terminal", host)
	if e.envToken != "" {
		remedy = "Replace the token in " + e.envToken
	}
	return fmt.Sprintf("glab: could not refresh the AI tool-call policies of %s: %s. %s %s, then start a new session.", text.SanitizeInline(e.project), e.cause(), saved, remedy)
}

// savedPolicies returns the snapshot saved at path, or nil when it has no
// policies or cannot be read, which the pre-tool-use hook does not enforce.
func savedPolicies(path string) *policysnapshot.Snapshot {
	snapshot, err := policysnapshot.Read(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		dbg.Debugf("%s: not using the saved policy snapshot %s: %v", logPrefix, path, err)
	}
	if err != nil || len(snapshot.Policies) == 0 {
		return nil
	}
	return snapshot
}

func generatedOn(snapshot *policysnapshot.Snapshot) string {
	generated, err := time.Parse(time.RFC3339, snapshot.GeneratedAt)
	if err != nil {
		return "an earlier session"
	}
	return generated.Format(time.DateOnly)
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
