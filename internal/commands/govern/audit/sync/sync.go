package sync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/fallbacksync"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policydecisions"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/redact"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/syncstate"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

type options struct {
	io        *iostreams.IOStreams
	apiClient func(repoHost string) (*api.Client, error)
	baseRepo  func() (glrepo.Interface, error)
	executor  cmdutils.Executor
	config    func() config.Config
	silent    bool
	complete  bool
	agentType string
	all       bool
	// hook is the agent whose hook passes the session on stdin.
	hook      string
	buildInfo api.BuildInfo
	// rateLimitWaited is how long this run has waited out GitLab's rate limit.
	rateLimitWaited time.Duration
	wait            cmdutils.WaitFunc
	// refusedRetries is how many requests this run has made to find the
	// events GitLab refused in a batch.
	refusedRetries int
	// startDetached, when set, replaces starting glab in the background, for tests.
	startDetached func(dir string, env []string, args ...string) error
}

const (
	// idleCompleteAfter is how long a session must be inactive before
	// `--all` marks it completed on behalf of a SessionEnd hook that never ran.
	idleCompleteAfter = 24 * time.Hour
	// forgetUnfoundAfter is how long --all keeps reporting a session the
	// agent says it does not have, and keeps a completed session it cannot
	// check, before forgetting it.
	forgetUnfoundAfter = 30 * 24 * time.Hour
	maxStatusErrors    = 20
)

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:        f.IO(),
		apiClient: f.ApiClient,
		baseRepo:  f.BaseRepo,
		executor:  f.Executor(),
		config:    f.Config,
		buildInfo: f.BuildInfo(),
		wait:      f.Wait(),
	}

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync agent session data to GitLab. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			Read new entries from the local agent transcript since the last sync and POST them to GitLab as audit events.

			The audit events contain the prompts you type, each tool call with its arguments (such as commands, file paths, and edits, replaced with a marker when over 8 KiB), each tool call's outcome, duration, output (such as command output and the contents of files the agent reads), and error message, and the text, model, token usage, and finish reason of each response. The agent's thinking is not sent. For Claude Code, they also contain each GitLab policy that the glab PreToolUse hook matched to a tool call: the policy, its decision, the tool, and the command or file path, cut to 1 KiB.

			A tool output or response text over 16 KiB keeps only its first and last 8 KiB, less if the event would otherwise exceed the GitLab limit of 32 KiB per event, and its full size is sent with it. GitLab before 19.6 accepts 10 KiB per event, so less of the content is kept there.

			When a top-level group turns off audit event content for external agents (GitLab 19.7 and later), GitLab keeps only the metadata of these events, such as tool names, outcomes, durations, sizes, and token counts.

			Before anything is sent, glab replaces common secret formats with a marker such as %[1]s[REDACTED:gitlab_token]%[1]s: GitLab, GitHub, Slack, npm and PyPI tokens, AWS, Google, Stripe, OpenAI and Anthropic API keys, JWTs, private keys, credentials in Authorization and token headers or under credential-like keys, and passwords in URLs. This is best effort: other secrets in prompts, commands, or file contents are sent as they are.

			When glab creates a session on GitLab, it also sends the glab version and the agent's version. A session that has never synced and has had no activity in the last 89 days is not uploaded, because GitLab does not accept events that old. Activity from before an agent was set up with %[1]sglab minder setup%[1]s is not uploaded either, unless setup was run with %[1]s--include-history%[1]s.

			Some agents record less:

			- OpenCode: prompts and responses are not sent, and a tool call's outcome and output are sent only if the call had finished when it was first synced.
			- Codex: a tool call's outcome is "completed", because Codex does not record whether it succeeded, and responses have no finish reason. The text of a response is sent with its token count, which Codex records later, so it is not sent if a sync reads the response but not yet its token count.
			- Cursor: only prompts, tool calls, and the text of responses are sent, timed by the transcript's last modification, because Cursor records no tool results, token usage, models, timestamps, or version. For a Cursor session that started before Cursor was set up, only what was added after setup is uploaded. A Cursor session is not synced if the files its tool calls read or write are outside the workspace glab finds, or if several directories match the workspace's name and those files don't show which, so that it is not uploaded to the wrong project.

			If a GitLab instance does not accept an agent's sessions yet, they are not uploaded, then or after the instance is upgraded. Sessions from after the upgrade are.

			Called by the Claude Code Stop hook after every agent turn. Also used by its SessionEnd hook (with %[1]s--complete%[1]s) to mark the session as complete. While policy decisions of the session wait to be uploaded, the session is not marked as complete, so that the fallback sync can upload them first. Without the fallback sync, the SessionEnd hook marks it as complete anyway, and the decisions it could not post are not uploaded. The hooks also record the session's project, host, folder, and transcript location so that %[1]s--all%[1]s can sync it later.

			With %[1]s--hook codex%[1]s or %[1]s--hook cursor%[1]s, reads the session from the JSON that a Codex Stop hook, or a Cursor stop or sessionEnd hook, gets on stdin, and syncs it with a glab started in the background, so the agent does not wait for the upload. It prints nothing, because the agent reads a hook's output as a reason to continue. The project is resolved from the session's directory, or for Cursor from the workspace folder that the transcript belongs to.

			In a Cursor workspace with several folders, glab uses the folder the workspace is named after, unless the session's tool calls point elsewhere, or otherwise the one folder the tool calls used. Until a turn shows which, the session is not synced. Cursor's sessionEnd hook does not mark a session as complete. A Cursor session is completed once it has been inactive for 24 hours.

			A session that works in several GitLab projects becomes one GitLab session in each of them, and each holds only the activity from its project. glab sends each prompt, tool call, and response to the project of the folder the agent was working in when it recorded it:

			- Claude Code records the folder of every entry, and follows a %[1]scd%[1]s. Codex records it for every turn and shell call. OpenCode and Cursor record one folder for a session, so their sessions go to one project.
			- The folder is where the agent's shell was, not always the project it acted on. A command such as %[1]scd ../other && git push%[1]s, %[1]sgit -C%[1]s, an absolute path, or an API call counts towards the project of the folder the shell was in.
			- A folder the hooks ran in, and its subfolders in the same Git repository, go to the project the hooks resolved for it. Another folder goes to the project glab resolves for its repository: the remote chosen with %[1]sglab repo set-default%[1]s, then %[1]supstream%[1]s before %[1]sorigin%[1]s, on a GitLab host glab has credentials for. A discovered Codex or Cursor session follows the current remotes of its folder. Activity that records no folder goes to the project of the folder the hooks last ran in, or of %[1]s-R/--repo%[1]s.
			- A policy match goes to the project whose policies the PreToolUse hook matched, or, when an earlier glab recorded it without one, to the first project the session was recorded with.
			- Activity goes only to projects on the same GitLab host and in the same top-level group as the first project the session was recorded with, which does not change. Activity in other projects is not uploaded, so a session does not upload to another organization's project because the agent worked in a clone of it, even if its hooks ran there.
			- Activity in a folder without a GitLab project, such as your home folder, is not uploaded, then or later.
			- Activity in a project where AI Governance or external agent capture is off is not uploaded, unless the session is still being retried for another of its projects when they are turned on. If a project refuses the session for another reason, such as a role that is too low, while another project accepts it, the activity in that project is not uploaded, then or later. If no project accepts the session, it is retried.

			With %[1]s--all%[1]s, syncs every session the hooks have recorded, each to the projects of the folders it worked in. Sessions inactive for 24 hours are marked completed. A completed session that its agent resumes syncs again, and is marked completed again in the same way. Sessions from agents that use hooks are skipped while the glab hooks are missing, so removing the hooks pauses them, including an agent session that was already open and still runs them. The fallback periodic sync installed by %[1]sglab minder setup%[1]s runs this, and %[1]sglab minder doctor%[1]s shows the result of its last run.

			Supports Claude Code, OpenCode, Codex, and Cursor sessions. OpenCode sessions are read with %[1]sopencode session export%[1]s, or %[1]sopencode export%[1]s before OpenCode 2. With %[1]s--all%[1]s, it also finds and syncs the sessions of Codex and Cursor, when they are enabled with %[1]sglab minder setup --agents%[1]s, by scanning their transcripts, for repositories on GitLab hosts glab is logged in to.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Sync the current agent session to GitLab
			$ glab minder audit sync

			# Sync and mark the session as completed
			$ glab minder audit sync --complete

			# Sync against a specific project
			$ glab minder audit sync -R my-group/my-project

			# Sync every recorded session that has unsynced activity
			$ glab minder audit sync --all
		`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Destructive: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSync(cmd.Context(), opts)
		},
	}

	fl := cmd.Flags()
	fl.BoolVar(&opts.silent, "silent", false, "Suppress all output. Used when invoked from hooks.")
	fl.BoolVar(&opts.complete, "complete", false, "Mark the session as completed. Used by the SessionEnd hook.")
	fl.BoolVar(&opts.all, "all", false, "Sync all sessions recorded by the hooks. Used by the fallback periodic sync.")
	fl.Var(cmdutils.NewEnumValue(hookAgents, "", &opts.hook), "hook", fmt.Sprintf("Read the session from the stdin of this agent's hook, and sync it in the background: %s. Used by the Codex and Cursor hooks.", strings.Join(hookAgents, ", ")))

	cmdutils.EnableRepoOverride(cmd, f)
	cmd.MarkFlagsMutuallyExclusive("all", "repo")
	cmd.MarkFlagsMutuallyExclusive("all", "complete")
	for _, other := range []string{"all", "complete", "repo"} {
		cmd.MarkFlagsMutuallyExclusive("hook", other)
	}

	return cmd
}

func runSync(ctx context.Context, opts *options) error {
	if opts.hook != "" {
		return runHook(opts)
	}
	if opts.all {
		return syncAllSessions(ctx, opts)
	}

	ag, sessionID := detectAgent(supportedAgents(opts.executor))

	var src transcript
	if ag != nil {
		// A session that started before the hooks were removed still runs
		// them, so the pause that --all and --hook honour applies here too.
		reason, err := ag.pausedReason()
		if err != nil {
			return fmt.Errorf("not syncing the %s session: could not check whether syncing is paused: %w", ag.name(), err)
		}
		if reason != "" {
			if !opts.silent {
				opts.io.LogInfof("Not syncing the %s session: %s.\n", ag.name(), reason)
			}
			return nil
		}
		opts.agentType = ag.name()
		var locator string
		src, locator, err = ag.current(sessionID)
		if err != nil {
			return err
		}
		// Written before ResolveProject so a failed project lookup still
		// leaves enough context for --all to retry this session later, or to
		// report it when the folder has no GitLab project.
		err = recordSessionMeta(ctx, opts, ag, sessionID, locator)
		if errors.Is(err, errEarlierActivityNotSkipped) {
			return err
		}
		if err != nil && !opts.silent {
			opts.io.LogErrorf("warning: could not record session metadata: %v\n", err)
		}
	}

	var repo glrepo.Interface
	project, client, err := gaig.ResolveProject(func() (glrepo.Interface, error) {
		var err error
		repo, err = opts.baseRepo()
		return repo, err
	}, opts.apiClient)
	if err != nil {
		if !opts.silent {
			opts.io.LogErrorf("error: could not resolve project: %v\n", err)
		}
		return err
	}

	if !opts.silent {
		opts.io.LogInfof("Project: %s (ID: %d)\n", project.PathWithNamespace, project.ID)
	}

	if sessionID == "" {
		if !opts.silent {
			opts.io.LogInfo("No active agent session detected.")
		}
		return nil
	}

	s := newSyncer(opts)
	resolved := projectRef{Host: repo.RepoHost(), PathWithNamespace: repo.FullName()}
	s.targets[resolved.key()] = targetLookup{target: target{client: client, project: project}}
	return syncSession(ctx, s, sessionID, src, resolved)
}

// withoutRemoteReason is the not-synced reason for an agent's sessions that ran
// in a folder without a GitLab project.
func withoutRemoteReason(agentType string) string {
	return agentType + " sessions in a folder where glab could not identify a GitLab project"
}

var errEarlierActivityNotSkipped = errors.New("could not skip activity from before the session had a GitLab project")

// recordSessionMeta records the session for --all. A session recorded without a
// project skips its earlier activity before it is recorded with one, so a
// failed skip leaves it without a project for the next hook call to retry.
// The record written is not completed, because a hook runs only in a session
// the agent is running, such as one it resumed. --complete completes it again.
func recordSessionMeta(ctx context.Context, opts *options, ag agent, sessionID, locator string) error {
	if opts.baseRepo == nil {
		return nil
	}
	meta, readErr := readSessionMeta(sessionID)
	recordedWithoutProject := readErr == nil && meta.PathWithNamespace == ""
	repo, err := opts.baseRepo()
	if err != nil {
		// ResolveProject reports err. Recording the session lets --all report
		// it as not synced, and every hook call rewrites the record, which
		// --all reads as the session's last activity.
		return withSessionMetaLock(func() error {
			latest, err := readSessionMeta(sessionID)
			switch {
			case errors.Is(err, errNoSessionMeta):
			case err != nil:
				return err
			case latest.PathWithNamespace != "":
				return nil
			}
			return writeSessionMeta(sessionID, sessionMeta{AgentType: opts.agentType, Transcript: locator})
		})
	}
	if recordedWithoutProject {
		// The recorded transcript, not the hook's: the hook's path follows its
		// working directory, which changes if the agent changed directory.
		src, _, err := ag.recorded(sessionID, cmp.Or(meta.Transcript, locator))
		if err == nil {
			err = skipToEnd(ctx, sessionID, src)
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errEarlierActivityNotSkipped, err)
		}
	}
	cwd, cwdErr := currentCWD()
	if cwdErr != nil {
		dbg.Debugf("not recording the folder of session %s: %v", sessionID, cwdErr)
	}
	return withSessionMetaLock(func() error {
		recorded := sessionMeta{
			AgentType:         opts.agentType,
			PathWithNamespace: repo.FullName(),
			Host:              repo.RepoHost(),
			Transcript:        locator,
		}
		recorded.FirstProject = recorded.project()
		latest, err := readSessionMeta(sessionID)
		switch {
		case err == nil:
			recorded.Parts, recorded.Folders, recorded.PendingCalls = latest.Parts, latest.Folders, latest.PendingCalls
			if anchor := latest.anchor(); anchor.PathWithNamespace != "" {
				recorded.FirstProject = anchor
			}
		case !errors.Is(err, errNoSessionMeta):
			// Nothing in a record that cannot be read can be kept.
			dbg.Debugf("replacing the unreadable record of session %s: %v", sessionID, err)
		}
		if cwdErr == nil {
			recorded.recordFolder(cwd, recorded.project())
		}
		return writeSessionMeta(sessionID, recorded)
	})
}

// skipToEnd moves the session's sync position past what the transcript holds
// now. The user agreed to upload sessions in a GitLab repository, so a session
// that only now has a GitLab remote uploads its activity from this point, not
// what it did before in another folder or repository.
func skipToEnd(ctx context.Context, sessionID string, src transcript) error {
	if src == nil {
		return nil
	}
	position, err := syncstate.ReadPosition(sessionID)
	if err != nil {
		return err
	}
	_, end, err := src.read(ctx, position)
	if err != nil {
		return err
	}
	return syncstate.StartAt(sessionID, end)
}

// target is the project a session is synced to.
type target struct {
	client     *api.Client
	project    *gitlab.Project
	identityID int
}

// syncer uploads sessions, and looks up each project, agent identity and
// folder once per run.
type syncer struct {
	opts       *options
	targets    map[string]targetLookup
	identities map[string]identityLookup
	folders    *folderProjects
	// detailsLimits holds each host's auditEventPoster.detailsLimit.
	detailsLimits map[string]int
}

func newSyncer(opts *options) *syncer {
	return &syncer{
		opts:          opts,
		targets:       map[string]targetLookup{},
		identities:    map[string]identityLookup{},
		folders:       newFolderProjects(opts.executor, opts.config),
		detailsLimits: map[string]int{},
	}
}

// syncSession syncs a single session transcript to GitLab. Entries that
// record no folder go to project.
func syncSession(ctx context.Context, s *syncer, sessionID string, src transcript, project projectRef) error {
	opts := s.opts
	since, err := uploadsFrom(opts.agentType)
	if err != nil {
		return err
	}
	meta, err := readSessionMeta(sessionID)
	switch {
	case errors.Is(err, errNoSessionMeta):
		meta = &sessionMeta{}
	case err != nil:
		// The record holds the session's GitLab sessions and their keys, so
		// syncing without it would create them again.
		return fmt.Errorf("could not read session metadata: %w", err)
	}
	p, err := readPending(ctx, sessionID, src, since)
	if errors.Is(err, errTranscriptNotFound) {
		if !opts.silent {
			opts.io.LogInfof("No transcript found at %s\n", src)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not read the session: %w", err)
	}

	if p.data.empty() && (!opts.complete || !p.uploadedTo(meta)) && !hasPolicyDecisions(opts.agentType, sessionID) {
		if !opts.silent {
			opts.io.LogInfo("No new entries to sync.")
		}
		return nil
	}

	if opts.agentType == "" {
		if !opts.silent {
			opts.io.LogInfo("No agent type detected -- skipping session sync.")
		}
		return nil
	}

	res := s.pushSession(ctx, sessionID, opts.agentType, src, p.data, p.next, opts.complete, project, meta)
	if opts.silent {
		return nil
	}
	if res.dropped > 0 {
		opts.io.LogInfo("Not syncing the activity in folders without a GitLab project in the session's top-level groups.")
	}
	if res.decisionsDropped > 0 {
		opts.io.LogInfo("Not syncing the policy decisions made in projects outside the session's top-level group.")
	}
	for _, part := range res.parts {
		switch part.outcome {
		case partNotEnabled:
			opts.io.LogInfof("%s: %s\n", part.project, governanceNotEnabled)
		case partProjectNotFound:
			opts.io.LogErrorf("warning: project %s was not found or is not accessible\n", part.project)
		case partRefused, partFailed, partUnsupported:
			opts.io.LogErrorf("warning: %v\n", part.err)
		}
	}
	return nil
}

// partOutcome is how syncing one part of a session ended.
type partOutcome int

const (
	partSynced partOutcome = iota
	// partNotEnabled: AI agent governance is off for the project, which only
	// the governance gate's 404 says. Any other 404 is a partFailed.
	partNotEnabled
	// partRefused: the project refused to create the session, for example
	// because the user's role there is too low.
	partRefused
	// partUnsupported: the GitLab instance does not accept the agent type.
	partUnsupported
	// partProjectNotFound: the project lookup answered 404.
	partProjectNotFound
	// partFailed: the part is retried.
	partFailed
)

type partResult struct {
	project        projectRef
	outcome        partOutcome
	err            error
	eventsPosted   int
	eventsTooLarge int
	client         *api.Client
	projectID      int64
	glSessionID    int
	// reused is set when the part used the GitLab session recorded for it,
	// without creating it.
	reused bool
	// decisionsForbidden is set when GitLab answered the part's policy
	// decisions with a 403, after which the part shows nothing about the
	// account, though it may have posted before.
	decisionsForbidden bool
	// data is the part's activity in this read.
	data *sessionData
	// recorded is the part to keep in the session record, once its GitLab
	// session exists or its instance does not accept the agent type.
	recorded *sessionPart
	// reportOnce, when set, names a failure that is shared by every session in
	// the project, such as a failed lookup, so --all reports it once.
	reportOnce string
}

type pushResult struct {
	parts []partResult
	// dropped counts the entries from folders without a GitLab project.
	dropped int
	// decisionsDropped counts the policy decisions made outside the
	// session's top-level group.
	decisionsDropped int
	// completed reports that every part was completed, or refused by its
	// project.
	completed bool
}

func (r pushResult) eventsPosted() int {
	n := 0
	for _, p := range r.parts {
		n += p.eventsPosted
	}
	return n
}

func (r pushResult) eventsTooLarge() int {
	n := 0
	for _, p := range r.parts {
		n += p.eventsTooLarge
	}
	return n
}

// unsupportedOnly reports whether every part was refused for an agent type the
// GitLab instance does not accept.
func (r pushResult) unsupportedOnly() bool {
	return len(r.parts) > 0 && !slices.ContainsFunc(r.parts, func(p partResult) bool { return p.outcome != partUnsupported })
}

// refuseForbidden treats a 403 for a project as the project refusing its
// part, once another part on the same host was posted. GitLab also answers
// 403 for problems with the user's account, such as terms not accepted, but a
// part posted with the same account shows that the account is fine, and that
// this project does not let the user sync there: their role is too low, or
// it has no license for AI governance.
func (r *pushResult) refuseForbidden() {
	for i, p := range r.parts {
		if p.outcome == partFailed && gitlab.HasStatusCode(p.err, http.StatusForbidden) && r.otherPartSyncedOnHost(i) {
			r.parts[i].outcome = partRefused
		}
	}
}

// otherPartSyncedOnHost reports whether a part other than part i, on the same
// host, reached GitLab with the same account in this run. A part that reused
// its GitLab session and had nothing to post sent no request, so it shows
// nothing about the account.
func (r pushResult) otherPartSyncedOnHost(i int) bool {
	for j, other := range r.parts {
		reached := (!other.reused || other.eventsPosted > 0) && !other.decisionsForbidden
		if j != i && other.outcome == partSynced && reached && strings.EqualFold(other.project.Host, r.parts[i].project.Host) {
			return true
		}
	}
	return false
}

// settled reports whether the cursor can move past the events read for the
// parts, project being the session's own project.
//
// A project with AI agent governance off does not hold the cursor. GitLab
// collects nothing from it while it is off, so its events are dropped. The
// cursor is shared by all parts, though: while another part holds it, the
// events are read again, and upload if governance is turned on meanwhile.
//
// A project that refuses its part holds the cursor only while no other part
// is posted, so that a session whose only project refuses uploads once the
// refusal is gone, but a project that refuses does not make the others post
// the same events again on every run.
//
// A 404 for the session's own project holds the cursor, because a missing
// token causes it too. Another project is one the agent named in a folder's
// remote, which may not exist, so its events are dropped rather than uploaded
// once a project of that name is created.
func (r pushResult) settled(project projectRef) bool {
	posted := slices.ContainsFunc(r.parts, func(p partResult) bool { return p.outcome == partSynced })
	for _, p := range r.parts {
		switch p.outcome {
		case partRefused:
			if !posted {
				return false
			}
		case partProjectNotFound:
			if p.project.key() == project.key() {
				return false
			}
		case partFailed:
			return false
		}
	}
	return true
}

// pushSession uploads each project's part of data to its GitLab session,
// advances the cursor to newCursor once every part's events are posted or
// refused, and marks the session completed if requested. Entries that record
// no folder go to project.
func (s *syncer) pushSession(ctx context.Context, sessionID, agentType string, src transcript, data *sessionData, newCursor int64, complete bool, project projectRef, meta *sessionMeta) pushResult {
	redactSessionData(data)
	router := sessionRouter{
		known:   meta.Folders,
		session: project,
		lookup: func(dir string) projectRef {
			if dir == unknownFolder {
				return projectRef{}
			}
			return s.folders.lookup(ctx, dir)
		},
		topLevel: func(dir string) string { return s.folders.topLevel(ctx, dir) },
	}
	// Every entry stays in the top-level group of the session's first project,
	// so that an agent that changes to a clone of another organization's
	// project, where its hooks then run too, does not upload the session there.
	anchor := meta.anchor()
	if anchor.PathWithNamespace == "" {
		anchor = project
	}
	projectOf := func(dir string) projectRef {
		p := router.project(dir)
		if p.PathWithNamespace != "" && p.group() != anchor.group() {
			dbg.Debugf("not syncing the activity in %q: %s is outside the top-level group of %s", dir, p, anchor)
			return projectRef{}
		}
		return p
	}
	split := splitByProject(data, projectOf, meta.PendingCalls)
	parts := split.parts
	var decisions decisionSplit
	if hasPolicyDecisions(agentType, sessionID) {
		decisions = s.claimPolicyDecisions(sessionID, anchor)
	}
	for _, p := range decisions.projects {
		if !slices.ContainsFunc(parts, func(part projectData) bool { return part.project.key() == p.key() }) {
			parts = append(parts, projectData{project: p, data: &sessionData{SessionID: data.SessionID, AgentVersion: data.AgentVersion}})
		}
	}
	if complete {
		for _, recorded := range meta.Parts {
			if !slices.ContainsFunc(parts, func(p projectData) bool { return p.project.key() == recorded.key() }) {
				parts = append(parts, projectData{project: recorded.projectRef, data: &sessionData{}})
			}
		}
	}
	res := pushResult{dropped: split.dropped, decisionsDropped: decisions.dropped}
	for _, part := range parts {
		if recorded, ok := meta.part(part.project); ok && recorded.Unsupported {
			continue
		}
		res.parts = append(res.parts, s.pushPart(ctx, sessionID, agentType, part, meta))
	}
	res.refuseForbidden()

	settled := res.settled(project)
	err := updateSessionMeta(sessionID, func(m *sessionMeta) {
		for _, part := range res.parts {
			if part.recorded != nil {
				m.recordPart(*part.recorded)
			}
		}
		if res.eventsPosted() > 0 {
			m.Reopened = false
		}
		if !settled {
			return
		}
		// Another run may have recorded calls since this one read the record.
		pending := maps.Clone(m.PendingCalls)
		if pending == nil {
			pending = map[string]projectRef{}
		}
		for id := range split.answered {
			delete(pending, id)
		}
		maps.Copy(pending, split.pending)
		m.PendingCalls = pending
	})
	if err != nil && !s.opts.silent {
		s.opts.io.LogErrorf("warning: could not record the session's GitLab sessions: %v\n", err)
	}
	if !settled {
		s.keepPolicyDecisions(sessionID, decisions, decisions.waiting())
		return res
	}
	if err := syncstate.WritePosition(sessionID, newCursor); err != nil && !s.opts.silent {
		s.opts.io.LogErrorf("warning: could not update the sync position: %v\n", err)
	}
	postedBeforeDecisions := res.eventsPosted()
	s.pushPolicyDecisions(ctx, &res, sessionID, agentType, decisions, meta)
	if res.eventsPosted() > postedBeforeDecisions {
		err := updateSessionMeta(sessionID, func(m *sessionMeta) { m.Reopened = false })
		if err != nil && !s.opts.silent {
			s.opts.io.LogErrorf("warning: could not record the session's GitLab sessions: %v\n", err)
		}
	}
	if complete {
		decisionsWaiting := decisions.claimErr != nil || hasPolicyDecisions(agentType, sessionID)
		s.completeParts(ctx, &res, src, sessionID, agentType, meta, decisionsWaiting)
		if res.completed {
			if err := markSessionCompleted(sessionID, time.Now()); err != nil && !s.opts.silent {
				s.opts.io.LogErrorf("warning: could not record session completion: %v\n", err)
			}
		}
	}
	return res
}

// completeParts marks the GitLab session of every synced part completed. The
// parts include every project the session synced to, not only those in the
// last read.
//
// A 404 for a session the part reused can mean that GitLab no longer has it.
// The part then creates it again under its key and completes the new session.
// The governance gate's 404 means governance is off, and activity from while it
// is off is not collected, so the part counts as completed without being
// created again. Any other failure, including another 404 when creating it,
// leaves the session open. A project that is gone or refuses the session ends
// the part, as it does when the part is pushed.
func (s *syncer) completeParts(ctx context.Context, res *pushResult, src transcript, sessionID, agentType string, meta *sessionMeta, decisionsWaiting bool) {
	sum, err := src.checksum(ctx)
	if err != nil && !s.opts.silent {
		s.opts.io.LogErrorf("warning: could not compute transcript checksum: %v\n", err)
	}
	// --all skips a completed session, so it would never post the waiting
	// decisions. A hook still completes the session when the fallback sync is
	// not installed, because nothing else would, and leaves the decisions to
	// be deleted with the session's local state.
	if decisionsWaiting && (syncTypeFor(s.opts) != "hook" || fallbackSyncInstalled()) {
		if !s.opts.silent {
			s.opts.io.LogInfo("Not completing the session until its policy decisions are posted.")
		}
		return
	}
	res.completed = true
	for i := range res.parts {
		part := &res.parts[i]
		if part.outcome != partSynced {
			// Only creating a part again for its policy decisions fails it
			// after the push.
			res.completed = res.completed && part.outcome != partFailed
			continue
		}
		err := completeSession(ctx, part.client, part.projectID, part.glSessionID, sum)
		if err != nil && part.reused && gitlab.HasStatusCode(err, http.StatusNotFound) && !governanceOff(err) {
			if !s.recreatePart(ctx, part, sessionID, agentType, meta) {
				res.completed = res.completed && part.outcome != partFailed
				continue
			}
			err = completeSession(ctx, part.client, part.projectID, part.glSessionID, sum)
		}
		if err != nil {
			part.outcome, part.err = partFailure(part.project, fmt.Errorf("could not complete session: %w", err), false)
			res.completed = res.completed && part.outcome == partNotEnabled
			continue
		}
		if !s.opts.silent {
			s.opts.io.LogInfof("Session in %s marked as completed.\n", part.project)
		}
	}
}

// recreatePart creates the GitLab session of part again under its key and
// records it, and reports whether it now exists.
func (s *syncer) recreatePart(ctx context.Context, part *partResult, sessionID, agentType string, meta *sessionMeta) bool {
	// Only what describes the session, as its events are already posted.
	described := &sessionData{}
	if part.data != nil {
		described = &sessionData{
			SessionID: part.data.SessionID, Goal: part.data.Goal,
			StartedAt: part.data.StartedAt, AgentVersion: part.data.AgentVersion,
		}
	}
	fresh := s.createPart(ctx, sessionID, agentType, projectData{project: part.project, data: described}, meta)
	fresh.eventsPosted, fresh.eventsTooLarge, fresh.data = part.eventsPosted, part.eventsTooLarge, part.data
	*part = fresh
	if fresh.recorded != nil {
		err := updateSessionMeta(sessionID, func(m *sessionMeta) { m.recordPart(*fresh.recorded) })
		if err != nil && !s.opts.silent {
			s.opts.io.LogErrorf("warning: could not record the session's GitLab sessions: %v\n", err)
		}
	}
	return fresh.outcome == partSynced
}

// pushPart uploads one project's part of a session.
func (s *syncer) pushPart(ctx context.Context, sessionID, agentType string, part projectData, meta *sessionMeta) partResult {
	res := partResult{project: part.project, data: part.data}
	if recorded, ok := meta.part(part.project); ok && recorded.SessionID > 0 {
		client, err := s.opts.apiClient(part.project.Host)
		if err != nil {
			res.outcome, res.err = partFailed, fmt.Errorf("could not create client for %s: %w", part.project.Host, err)
			res.reportOnce = "client " + part.project.Host
			return res
		}
		res.client, res.projectID, res.glSessionID = client, recorded.ProjectID, recorded.SessionID
		res.reused = true
		s.postEvents(ctx, &res, agentType, part.data)
		if !gitlab.HasStatusCode(res.err, http.StatusNotFound) || governanceOff(res.err) {
			return res
		}
		// GitLab answers 404 for a session it no longer has, for example past
		// its retention. Creating it again under its key brings it back.
	}
	return s.createPart(ctx, sessionID, agentType, part, meta)
}

// createPart creates, or finds under its key, the GitLab session of part and
// posts its events.
func (s *syncer) createPart(ctx context.Context, sessionID, agentType string, part projectData, meta *sessionMeta) partResult {
	res := partResult{project: part.project, data: part.data}
	t, err := s.target(part.project)
	switch {
	case errors.Is(err, gitlab.ErrNotFound):
		res.outcome = partProjectNotFound
		return res
	case err != nil:
		res.outcome, res.err, res.reportOnce = partFailed, err, "project "+part.project.key()
		return res
	}
	t.identityID, err = s.identity(ctx, t, part.project, agentType)
	if err != nil {
		res.outcome, res.err = partFailure(part.project, err, false)
		res.reportOnce = "identity " + part.project.key() + " " + agentType
		if res.outcome == partUnsupported {
			res.recorded = &sessionPart{projectRef: part.project, Unsupported: true}
		}
		return res
	}

	key := fmt.Sprintf("%s-%d", sessionID, t.project.ID)
	if recorded, ok := meta.part(part.project); ok {
		key = recorded.Key
	}
	req := newSessionRequest(agentType, syncTypeFor(s.opts), s.opts.buildInfo.Version, t.identityID, key, sessionID, part.data)
	glSessionID, err := ensureSession(ctx, t.client, t.project.ID, req)
	if err == nil && glSessionID <= 0 {
		err = errors.New("could not create session: GitLab returned no session ID")
	}
	if err != nil {
		res.outcome, res.err = partFailure(part.project, err, true)
		if res.outcome == partUnsupported {
			res.recorded = &sessionPart{projectRef: part.project, Unsupported: true}
		}
		return res
	}
	res.recorded = &sessionPart{projectRef: part.project, Key: key, ProjectID: t.project.ID, SessionID: glSessionID}
	res.client, res.projectID, res.glSessionID = t.client, t.project.ID, glSessionID
	if !s.opts.silent {
		s.opts.io.LogInfof("Session: %d (%s)\n", glSessionID, part.project)
	}
	s.postEvents(ctx, &res, agentType, part.data)
	return res
}

// postEvents posts data to the GitLab session of res.
func (s *syncer) postEvents(ctx context.Context, res *partResult, agentType string, data *sessionData) {
	events := auditEvents(agentType, data, time.Now())
	if len(events) == 0 {
		return
	}
	poster := auditEventPoster{
		client: res.client, projectID: res.projectID, sessionID: res.glSessionID, opts: s.opts,
		detailsLimit: s.detailsLimits[res.project.Host],
	}
	tooLarge, err := poster.post(ctx, events)
	s.detailsLimits[res.project.Host] = poster.detailsLimit
	res.eventsTooLarge = tooLarge
	if err != nil {
		res.outcome, res.err = partFailure(res.project, fmt.Errorf("could not post audit events: %w", err), false)
		return
	}
	res.eventsPosted = len(events) - tooLarge
	if !s.opts.silent {
		s.opts.io.LogInfof("Posted %d audit events to %s\n", res.eventsPosted, res.project)
		if tooLarge > 0 {
			s.opts.io.LogErrorf("warning: skipped %d audit events too large for GitLab to accept\n", tooLarge)
		}
	}
}

// target returns the GitLab project p, looking it up once per run.
func (s *syncer) target(p projectRef) (target, error) {
	lookup, ok := s.targets[p.key()]
	if !ok {
		lookup = resolveTarget(p, s.opts)
		s.targets[p.key()] = lookup
	}
	return lookup.target, lookup.err
}

// identity returns the ID of the agent identity in project p, registering it
// once per run.
func (s *syncer) identity(ctx context.Context, t target, p projectRef, agentType string) (int, error) {
	key := p.key() + " " + agentType
	lookup, ok := s.identities[key]
	if !ok {
		registered, err := gaig.RegisterIdentity(ctx, t.client, t.project.ID, agentType)
		switch {
		case registered != nil && err != nil:
			// The identity was registered, but could not be cached.
			dbg.Debugf("agent identity %d in %s: %v", registered.ID, p, err)
			lookup.id = registered.ID
		case err != nil:
			lookup.err = err
		default:
			lookup.id = registered.ID
		}
		s.identities[key] = lookup
	}
	return lookup.id, lookup.err
}

// governanceOff reports whether err is the 404 that the governance endpoints
// answer, with "AI agent governance" in its message, while AI agent governance
// or external agent capture is off for the project. Another 404, such as an
// agent identity that is revoked or belongs to another user, is not that.
func governanceOff(err error) bool {
	resp, ok := errors.AsType[*gitlab.ErrorResponse](err)
	return ok && resp.HasStatusCode(http.StatusNotFound) &&
		strings.Contains(resp.Message, "AI agent governance")
}

// partFailure returns how a part ends when a governance endpoint of project p
// answers err, and the error to report. Only the governance gate's 404 means
// AI agent governance is off, see governanceOff. Any other 404, such as an
// agent identity that is gone, is retried. A 403 also comes from the user's
// account or the group's rules, such as terms not accepted, SAML or an IP
// allowlist, so it is retried, except when creating the session after the
// agent identity was registered, where it means that the project does not let
// the user create sessions.
func partFailure(p projectRef, err error, creatingSession bool) (partOutcome, error) {
	switch {
	case unsupportedAgentType(err):
		return partUnsupported, err
	case governanceOff(err):
		return partNotEnabled, err
	case creatingSession && gitlab.HasStatusCode(err, http.StatusForbidden):
		return partRefused, fmt.Errorf("project %s refused the session: %w", p, err)
	default:
		return partFailed, fmt.Errorf("%w (project %s)", err, p)
	}
}

// decisionSplit is the policy decisions claimed for a session, divided by
// the project they were made in.
type decisionSplit struct {
	claimed  policydecisions.Claimed
	claimErr error
	// records maps a project's key to its decisions.
	records  map[string][]policydecisions.Record
	projects []projectRef
	// dropped counts the decisions outside the session's top-level group.
	dropped int
}

// claimPolicyDecisions claims the session's policy decisions, and divides
// them by project under the rules for transcript entries: a decision made
// outside the host and top-level group of anchor, the session's first
// project, is left out. A decision that records no project, which an
// earlier glab spooled, goes to anchor.
func (s *syncer) claimPolicyDecisions(sessionID string, anchor projectRef) decisionSplit {
	claimed, err := policydecisions.Claim(gaig.StateDir(), sessionID)
	if err != nil {
		s.warn("could not read the policy decisions: %v", err)
	}
	split := decisionSplit{claimed: claimed, claimErr: err, records: map[string][]policydecisions.Record{}}
	for _, r := range claimed.Records {
		p := projectRef{Host: r.Host, PathWithNamespace: r.PathWithNamespace}
		switch {
		case p.PathWithNamespace == "":
			p = anchor
		case p.group() != anchor.group():
			dbg.Debugf("not syncing policy decision %s: %s is outside the top-level group of %s", r.EventID, p, anchor)
			split.dropped++
			continue
		}
		if _, ok := split.records[p.key()]; !ok {
			split.projects = append(split.projects, p)
		}
		split.records[p.key()] = append(split.records[p.key()], r)
	}
	return split
}

// pushPolicyDecisions posts each synced part's policy decisions to its
// GitLab session, after the transcript, so that GitLab refusing a decision
// cannot hold back the transcript. A part's decisions are removed once they
// are posted, refused by GitLab for good, or bound for a part that is not
// synced, as that part's transcript entries are. The decisions of a part
// whose post can pass later go back to the spool for the next sync, apart
// from those GitLab accepted, so that streaming does not get them twice. If
// they cannot, the claim stays, and a sync posts it again once it is stale,
// which GitLab deduplicates.
func (s *syncer) pushPolicyDecisions(ctx context.Context, res *pushResult, sessionID, agentType string, decisions decisionSplit, meta *sessionMeta) {
	now := time.Now()
	var kept []policydecisions.Record
	// A 403 is judged once every part has posted, since a part that posts
	// its decisions shows that the account works.
	type failedPost struct {
		part    int
		err     error
		records []policydecisions.Record
	}
	var failed []failedPost
	for i := range res.parts {
		part := &res.parts[i]
		records := decisions.records[part.project.key()]
		events := policyDecisionEvents(agentType, records, now)
		if part.outcome != partSynced || len(events) == 0 {
			continue
		}
		poster := auditEventPoster{
			client: part.client, projectID: part.projectID, sessionID: part.glSessionID, opts: s.opts,
			detailsLimit: s.detailsLimits[part.project.Host],
		}
		counts, err := poster.postSkippingRefused(ctx, events)
		// A part with no transcript entries posts nothing before its
		// decisions, so a session GitLab no longer has shows up only here.
		// Only completing the session would create it again otherwise, and
		// that waits for the decisions.
		if err != nil && part.reused && gitlab.HasStatusCode(err, http.StatusNotFound) && !governanceOff(err) {
			if !s.recreatePart(ctx, part, sessionID, agentType, meta) {
				// Removed like the decisions of any part that is not synced,
				// unless creating it can pass later.
				if part.outcome == partFailed {
					s.warn("could not post the policy decisions to %s, keeping them for the next sync: %v", part.project, part.err)
					kept = append(kept, records...)
				}
				continue
			}
			poster.client, poster.projectID, poster.sessionID = part.client, part.projectID, part.glSessionID
			counts, err = poster.postSkippingRefused(ctx, events)
		}
		s.detailsLimits[part.project.Host] = poster.detailsLimit
		part.eventsPosted += len(poster.posted)
		if err != nil {
			unposted := slices.DeleteFunc(slices.Clone(records), func(r policydecisions.Record) bool {
				_, posted := poster.posted[r.EventID]
				return posted
			})
			part.decisionsForbidden = gitlab.HasStatusCode(err, http.StatusForbidden)
			failed = append(failed, failedPost{part: i, err: err, records: unposted})
			continue
		}
		// Counted only once posting succeeds, since a failed post keeps the
		// too-large decisions and the next sync skips them again.
		part.eventsTooLarge += counts.tooLarge
		if counts.refused > 0 {
			s.warn("GitLab refused %d policy decision events in %s, removing them", counts.refused, part.project)
		}
		if !s.opts.silent {
			s.opts.io.LogInfof("Posted %d policy decision events (%s)\n", len(poster.posted), part.project)
		}
	}
	for _, f := range failed {
		project := res.parts[f.part].project
		if res.refusedBy(f.part, f.err) {
			s.warn("project %s refused the policy decisions, removing them: %v", project, f.err)
			continue
		}
		s.warn("could not post the policy decisions to %s, keeping them for the next sync: %v", project, f.err)
		kept = append(kept, f.records...)
	}
	s.keepPolicyDecisions(sessionID, decisions, kept)
}

// keepPolicyDecisions puts kept back in the session's spool for the next sync
// and gives up the claim, which another sync takes over only once it is
// stale. If kept cannot be put back, the claim stays, so that no decision is
// lost.
func (s *syncer) keepPolicyDecisions(sessionID string, decisions decisionSplit, kept []policydecisions.Record) {
	if len(kept) > 0 {
		if err := policydecisions.Append(gaig.StateDir(), sessionID, kept); err != nil {
			s.warn("could not keep the policy decisions that were not posted apart, keeping them all: %v", err)
			return
		}
	}
	if err := decisions.claimed.Release(); err != nil {
		s.warn("could not remove the policy decisions: %v", err)
	}
}

// waiting returns the claimed decisions that a sync can still post, without
// those outside the session's top-level group.
func (d decisionSplit) waiting() []policydecisions.Record {
	var records []policydecisions.Record
	for _, p := range d.projects {
		records = append(records, d.records[p.key()]...)
	}
	return records
}

// refusedBy reports whether err, from posting to part i, is the part's
// project refusing it, as refuseForbidden decides for a part's session.
func (r pushResult) refusedBy(i int, err error) bool {
	return gitlab.HasStatusCode(err, http.StatusForbidden) && r.otherPartSyncedOnHost(i)
}

func (s *syncer) warn(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	dbg.Debug(message)
	if !s.opts.silent {
		s.opts.io.LogErrorf("warning: %s\n", message)
	}
}

// permanentRejection reports whether GitLab refused events for a reason that
// posting them again cannot fix. A rate limit, a timeout, a failed sign in,
// and a request too large, which a sync with --all splits, can pass later. So
// can a 404 other than the governance gate's, such as for a session GitLab no
// longer has, which completing the session creates again.
func permanentRejection(err error) bool {
	var resp *gitlab.ErrorResponse
	if !errors.As(err, &resp) || resp.StatusCode < http.StatusBadRequest || resp.StatusCode >= http.StatusInternalServerError {
		return false
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	case http.StatusNotFound:
		return governanceOff(err)
	}
	return !requestTooLarge(err)
}

// hasPolicyDecisions reports whether a session has policy matches to upload,
// which only the Claude Code hook records.
func hasPolicyDecisions(agentType, sessionID string) bool {
	return agentType == (claudeCode{}).name() && policydecisions.Pending(gaig.StateDir(), sessionID)
}

// redactSessionData replaces the secrets in the prompts, tool output, error
// messages and responses that glab sends from data. Text is redacted whole,
// before it is cut to fit an event, so that a secret split by the cut cannot
// slip past the patterns, and so that the sizes sent are those of the redacted
// text. The goal is redacted when it is read, because it is shortened then, and
// tool arguments when their size is checked, because a marker can be longer
// than the secret it replaces.
func redactSessionData(data *sessionData) {
	for i := range data.Prompts {
		data.Prompts[i].Text = redact.Secrets(data.Prompts[i].Text)
	}
	for i := range data.ToolResults {
		data.ToolResults[i].Error = redact.Secrets(data.ToolResults[i].Error)
		data.ToolResults[i].Output = redact.Secrets(data.ToolResults[i].Output)
	}
	for i := range data.Responses {
		data.Responses[i].Text = redact.Secrets(data.Responses[i].Text)
	}
}

func syncAllSessions(ctx context.Context, opts *options) error {
	now := time.Now()
	status := fallbacksync.Status{StartedAt: now}
	defer func() {
		status.FinishedAt = time.Now()
		if err := fallbacksync.WriteStatus(status); err != nil && !opts.silent {
			opts.io.LogErrorf("warning: could not record sync status: %v\n", err)
		}
	}()
	recordRunErr := func(err error) {
		if !opts.silent {
			opts.io.LogErrorf("warning: %v\n", err)
		}
		if len(status.Errors) < maxStatusErrors {
			status.Errors = append(status.Errors, err.Error())
		}
	}
	recordErr := func(sessionID string, err error) {
		recordRunErr(fmt.Errorf("session %s: %w", sessionID, err))
	}

	sessionIDs, err := listSessionMetas()
	if err != nil {
		status.Errors = append(status.Errors, err.Error())
		return err
	}
	setups, err := fallbacksync.ReadAgentSetups()
	if err != nil {
		err = fmt.Errorf("could not tell which activity to upload: %w", err)
		status.Errors = append(status.Errors, err.Error())
		return err
	}

	agents := supportedAgents(opts.executor)
	known := make(map[string]struct{}, len(sessionIDs))
	for _, id := range sessionIDs {
		known[id] = struct{}{}
	}
	// forgetSession removes the policy decisions of a recorded session. Those
	// of a session no hook recorded are removed once they are as old as a
	// session the agent no longer has.
	if err := policydecisions.RemoveStale(gaig.StateDir(), now.Add(-forgetUnfoundAfter), func(sessionID string) bool {
		_, ok := known[sessionID]
		return ok
	}); err != nil {
		recordRunErr(fmt.Errorf("could not remove old policy decisions: %w", err))
	}
	recordSkip := func(reason string) {
		if !slices.Contains(status.Skipped, reason) {
			status.Skipped = append(status.Skipped, reason)
		}
		if !opts.silent {
			opts.io.LogInfof("Not syncing: %s.\n", reason)
		}
	}
	s := newSyncer(opts)
	sessionIDs = append(sessionIDs, discoverSessions(ctx, agents, known, opts.config(), s.folders, recordRunErr, recordSkip)...)
	// paused caches each agent's pause check for the run. A failed check
	// pauses the agent, because uploading is not safe when it is unclear
	// whether the user turned syncing off.
	paused := map[string]bool{}
	isPaused := func(a agent) bool {
		if p, ok := paused[a.name()]; ok {
			return p
		}
		reason, err := a.pausedReason()
		if err != nil {
			reason = fmt.Sprintf("could not check whether syncing is paused: %v", err)
		}
		paused[a.name()] = reason != ""
		if reason != "" {
			status.Paused = append(status.Paused, a.name()+": "+reason)
			if !opts.silent {
				opts.io.LogInfof("Skipping %s sessions: %s.\n", a.name(), reason)
			}
		}
		return reason != ""
	}

	reported := map[string]struct{}{}
	recordOnce := func(key, sessionID string, err error) {
		if _, ok := reported[key]; ok {
			return
		}
		reported[key] = struct{}{}
		recordErr(sessionID, err)
	}
	// A GitLab version that does not accept an agent type rejects all its
	// sessions. They are not retried, so they are not uploaded in a burst
	// after an upgrade, long after the user agreed to syncing: the session's
	// part on that instance is recorded as unsupported, and a session with no
	// other part is marked completed locally.
	recordUnsupported := func(agentType, host string) {
		entry := agentType + " on " + host
		if !slices.Contains(status.AgentTypeNotSupported, entry) {
			status.AgentTypeNotSupported = append(status.AgentTypeNotSupported, entry)
		}
	}
	// The governance endpoints answer 404 when the feature is off for a
	// project that was found, which is expected rather than an error.
	recordNotEnabled := func(projectKey string) {
		if !slices.Contains(status.GovernanceNotEnabled, projectKey) {
			status.GovernanceNotEnabled = append(status.GovernanceNotEnabled, projectKey)
		}
	}
	// A project lookup answers 404 for a deleted project, one the user cannot
	// see, and any private project when no token is found, which the job can
	// hit when it runs without the user's shell environment. The session is
	// kept for a later run rather than dropped.
	recordProjectNotFound := func(projectKey string) {
		if !slices.Contains(status.ProjectNotFound, projectKey) {
			status.ProjectNotFound = append(status.ProjectNotFound, projectKey)
		}
	}
	// A host is only reported when something there failed, because a host
	// without a token still syncs if every lookup and upload succeeds.
	tokenChecked := map[string]struct{}{}
	failedWithoutToken := func(host string) {
		if _, ok := tokenChecked[host]; ok {
			return
		}
		tokenChecked[host] = struct{}{}
		// A token that cannot be read, such as from a locked keyring, fails
		// the client and is recorded as an error instead.
		cfg := opts.config()
		if token, _, err := cfg.GetWithSource(host, "token", true); err != nil || token != "" {
			return
		}
		if jobToken, err := cfg.Get(host, "job_token"); err == nil && jobToken == "" {
			status.NoToken = append(status.NoToken, host)
		}
	}
	for _, sessionID := range sessionIDs {
		meta, err := readSessionMeta(sessionID)
		if err != nil {
			recordErr(sessionID, err)
			continue
		}

		ag := agentByName(agents, meta.AgentType)
		if ag == nil {
			recordErr(sessionID, fmt.Errorf("unsupported agent %q", meta.AgentType))
			continue
		}

		src, locator, err := ag.recorded(sessionID, meta.Transcript)
		if err != nil {
			recordErr(sessionID, err)
			continue
		}
		if locator != meta.Transcript {
			meta.Transcript = locator
			err := updateSessionMeta(sessionID, func(m *sessionMeta) { m.Transcript = locator })
			if err != nil {
				recordErr(sessionID, err)
			}
		}

		if meta.CompletedAt != nil {
			reopened, err := handleCompleted(ctx, ag, src, sessionID, *meta.CompletedAt, isPaused)
			if err != nil {
				recordErr(sessionID, err)
			}
			if !reopened {
				continue
			}
			meta.CompletedAt, meta.Reopened = nil, true
		}

		if isPaused(ag) {
			continue
		}
		if meta.PathWithNamespace == "" {
			recordSkip(withoutRemoteReason(meta.AgentType))
			last, err := sessionMetaModTime(sessionID)
			if err != nil {
				recordErr(sessionID, err)
			} else if now.Sub(last) > idleCompleteAfter {
				// Completed rather than forgotten: if the session resumes in a
				// GitLab project, the record is what makes it skip its earlier
				// activity. canForget deletes it once the agent cannot resume it.
				if err := markSessionCompleted(sessionID, now); err != nil {
					recordErr(sessionID, err)
				}
			}
			continue
		}
		p, err := readPending(ctx, sessionID, src, setups.UploadsFrom(meta.AgentType))
		if errors.Is(err, errTranscriptNotFound) {
			// The agent has deleted the transcript, so there is nothing left
			// to sync. Forgetting the session stops later runs searching for it.
			if err := forgetSession(sessionID); err != nil {
				recordErr(sessionID, err)
			}
			continue
		}
		if errors.Is(err, errAgentSessionNotFound) {
			if recorded, statErr := sessionMetaModTime(sessionID); statErr == nil && now.Sub(recorded) > forgetUnfoundAfter {
				if err := forgetSession(sessionID); err != nil {
					recordErr(sessionID, err)
				}
				continue
			}
		}
		if err != nil {
			recordErr(sessionID, err)
			continue
		}

		last, err := src.lastActivity(ctx)
		if err != nil {
			recordErr(sessionID, err)
			continue
		}
		if !p.uploadedTo(meta) && now.Sub(last) > gaig.MaxEventAge {
			// GitLab accepts no events this old, so a session with nothing
			// uploaded would arrive empty. It is marked completed locally so it
			// is not checked again. A session that has synced still goes
			// through idle completion, so it is completed on GitLab.
			if err := markSessionCompleted(sessionID, now); err != nil {
				recordErr(sessionID, err)
			}
			continue
		}
		idle := now.Sub(last) > idleCompleteAfter
		if p.data.empty() && idle && meta.Reopened && !hasPolicyDecisions(meta.AgentType, sessionID) {
			// Completing its GitLab sessions again would recreate, empty, one
			// that GitLab no longer has.
			if err := markSessionCompleted(sessionID, now); err != nil {
				recordErr(sessionID, err)
			}
			continue
		}
		if p.data.empty() && (!idle || !p.uploadedTo(meta)) && !hasPolicyDecisions(meta.AgentType, sessionID) {
			continue
		}

		res := s.pushSession(ctx, sessionID, meta.AgentType, src, p.data, p.next, idle, meta.project(), meta)
		status.EventsPosted += res.eventsPosted()
		status.EventsTooLarge += res.eventsTooLarge()
		if res.eventsPosted() > 0 {
			status.SessionsSynced++
		}
		if res.completed {
			status.SessionsCompleted++
		}
		if res.unsupportedOnly() {
			if err := markSessionCompleted(sessionID, now); err != nil {
				recordErr(sessionID, err)
			}
		}
		if res.dropped > 0 {
			recordSkip(meta.AgentType + " activity in folders without a GitLab project in the session's top-level groups")
		}
		if res.decisionsDropped > 0 {
			recordSkip(meta.AgentType + " policy decisions made in projects outside the session's top-level group")
		}
		// Lookups are cached per project for the run, and a failure shared by
		// the project's sessions is recorded once, so one unreachable project
		// cannot fill the error list with a copy for each of its sessions.
		for _, part := range res.parts {
			projectKey := part.project.String()
			switch part.outcome {
			case partNotEnabled:
				recordNotEnabled(projectKey)
			case partProjectNotFound:
				failedWithoutToken(part.project.Host)
				recordProjectNotFound(projectKey)
			case partUnsupported:
				recordUnsupported(meta.AgentType, part.project.Host)
			case partRefused:
				if part.reportOnce != "" {
					recordOnce(part.reportOnce, sessionID, part.err)
				} else {
					recordErr(sessionID, part.err)
				}
			case partFailed:
				failedWithoutToken(part.project.Host)
				if part.reportOnce != "" {
					recordOnce(part.reportOnce, sessionID, part.err)
				} else {
					recordErr(sessionID, part.err)
				}
			}
		}
	}
	return nil
}

// handleCompleted handles a session completed locally at completedAt. It
// forgets the session once the agent can no longer resume it, and otherwise
// reopens it if the agent has resumed it since, so that it syncs again, unless
// syncing the agent is paused. It reports whether it reopened the session.
func handleCompleted(ctx context.Context, ag agent, src transcript, sessionID string, completedAt time.Time, paused func(agent) bool) (bool, error) {
	forget, err := ag.canForget(src, completedAt)
	if err != nil {
		return false, err
	}
	if forget {
		return false, forgetSession(sessionID)
	}
	resumed, err := ag.resumedSince(ctx, src, completedAt)
	if err != nil || !resumed || paused(ag) {
		return false, err
	}
	return reopenSession(sessionID, completedAt)
}

type targetLookup struct {
	target target
	err    error
}

type identityLookup struct {
	id  int
	err error
}

// unsupportedAgentType reports whether GitLab rejected a request because it
// does not accept the session's agent type, as GitLab versions from before
// an agent was added do.
func unsupportedAgentType(err error) bool {
	var resp *gitlab.ErrorResponse
	return errors.As(err, &resp) && resp.StatusCode == http.StatusBadRequest && strings.Contains(resp.Message, "agent_type")
}

func resolveTarget(p projectRef, opts *options) targetLookup {
	client, err := opts.apiClient(p.Host)
	if err != nil {
		return targetLookup{err: fmt.Errorf("could not create client for %s: %w", p.Host, err)}
	}
	project, err := api.GetProject(client.Lab(), p.PathWithNamespace)
	if err != nil {
		return targetLookup{err: fmt.Errorf("could not resolve project %s on %s: %w", p.PathWithNamespace, p.Host, err)}
	}
	return targetLookup{target: target{client: client, project: project}}
}

// sessionRequest is the body for POST /ai_agent/sessions.
type sessionRequest struct {
	AgentType       string `json:"agent_type"`
	AgentIdentityID int    `json:"agent_identity_id,omitempty"`
	SyncType        string `json:"sync_type"`
	Goal            string `json:"goal,omitempty"`
	IdempotencyKey  string `json:"idempotency_key"`
	// ParentIdempotencyKey is the agent session's ID, which the GitLab
	// sessions of its parts share.
	ParentIdempotencyKey string `json:"parent_idempotency_key,omitempty"`
	StartedAt            string `json:"started_at,omitempty"`
	GlabVersion          string `json:"glab_version,omitempty"`
	AgentVersion         string `json:"agent_version,omitempty"`
}

// sessionResponse is the response from POST /ai_agent/sessions.
type sessionResponse struct {
	ID int `json:"id"`
}

const governanceNotEnabled = "AI Governance or external agent capture is not turned on for this project, " +
	"so activity from while they are off is not uploaded. " +
	"Ask a group Owner or administrator to turn them on. AI Governance is not available for personal projects on GitLab.com."

// syncTypeFor reports which path is syncing the session. GitLab keeps the value
// sent when it creates the session. The hooks are the only callers that pass
// --silent without --all.
func syncTypeFor(opts *options) string {
	switch {
	case opts.all:
		return "fallback"
	case opts.silent:
		return "hook"
	default:
		return "manual"
	}
}

// newSessionRequest returns the request that creates the GitLab session for
// data, a part of agent session sessionID, under the idempotency key given.
func newSessionRequest(agentType, syncType, glabVersion string, identityID int, key, sessionID string, data *sessionData) sessionRequest {
	if agentType == "" {
		agentType = "unknown"
	}
	req := sessionRequest{
		AgentType:            agentType,
		AgentIdentityID:      identityID,
		SyncType:             syncType,
		Goal:                 data.Goal,
		IdempotencyKey:       key,
		ParentIdempotencyKey: sessionID,
		GlabVersion:          sessionVersion(strings.TrimPrefix(glabVersion, "v")),
		AgentVersion:         sessionVersion(data.AgentVersion),
	}
	if !data.StartedAt.IsZero() && time.Since(data.StartedAt) < 30*24*time.Hour {
		req.StartedAt = data.StartedAt.UTC().Format(time.RFC3339)
	}
	return req
}

// ensureSession creates a session on GitLab or returns the existing one via idempotency key.
func ensureSession(ctx context.Context, client *api.Client, projectID int64, reqBody sessionRequest) (int, error) {
	req, err := client.Lab().NewRequest(
		http.MethodPost,
		fmt.Sprintf("projects/%d/ai_agent/sessions", projectID),
		reqBody,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx), api.WithSafeRetries()},
	)
	if err != nil {
		return 0, fmt.Errorf("could not create session request: %w", err)
	}

	var resp sessionResponse
	if err := gaig.Do(client, req, &resp); err != nil {
		return 0, fmt.Errorf("could not create session: %w", err)
	}

	return resp.ID, nil
}

// maxVersionLength is the longest version GitLab accepts.
const maxVersionLength = 255

// sessionVersion returns v as GitLab accepts it, or "" to leave it out. GitLab
// rejects the whole session over a version it does not accept, and the
// versions are only informational.
func sessionVersion(v string) string {
	v = strings.TrimSpace(v)
	if utf8.RuneCountInString(v) > maxVersionLength {
		return ""
	}
	return v
}

// auditEventRequest is a single audit event.
type auditEventRequest struct {
	EventName    string         `json:"event_name"`
	CloudEventID string         `json:"cloud_event_id"`
	OccurredAt   string         `json:"occurred_at"`
	Details      map[string]any `json:"details"`
	// responseContent is the full text that Details["response_content"] is
	// cut from, kept to fit the event again to a smaller limit.
	responseContent *string
}

// auditEventsRequest is the body for POST /ai_agent/audit_events.
type auditEventsRequest struct {
	SessionID int                 `json:"session_id"`
	Events    []auditEventRequest `json:"events"`
}

const (
	// maxEventsPerRequest is the most events GitLab accepts in one request.
	maxEventsPerRequest = 500
	// maxElementsPerRequest keeps a request under the 5,000 JSON elements that
	// older GitLab versions accept for audit events, with some margin.
	maxElementsPerRequest = 4500
	// maxBytesPerRequest keeps a request under the 5 MB body that GitLab
	// accepts for audit events, with some margin.
	maxBytesPerRequest = 4 * 1024 * 1024
)

// jsonLimitErrors are the errors GitLab's JSON validation returns for a
// request over one of its limits, and detailsTooLargeError.
var jsonLimitErrors = []string{
	"Too many total parameters",
	"JSON body too large",
	"Array parameter too large",
	"Hash parameter too large",
	"Parameters nested too deeply",
	detailsTooLargeError,
}

// detailsTooLargeError is the error GitLab returns for an event whose details
// are too large, which GitLab before 19.6 does from 10 KiB rather than 32 KiB.
const detailsTooLargeError = "details payload too large"

// detailsLimitMessage matches the limit that detailsTooLargeError states, such
// as "(max 10 KB per event)", in KB of 1,024 bytes.
var detailsLimitMessage = regexp.MustCompile(`details payload too large \(max (\d{1,6}) KB per event\)`)

// olderMaxDetailsBytes is maxDetailsBytes for GitLab before 19.6, for an error
// that does not state its limit.
const olderMaxDetailsBytes = 10*1024 - detailsMargin

// auditEventPoster posts a session's audit events to GitLab.
type auditEventPoster struct {
	client    *api.Client
	projectID int64
	sessionID int
	opts      *options
	// detailsLimit is the encoded details limit of each event that GitLab
	// stated, or 0 until it rejects an event for its details.
	detailsLimit int
	// posted, when set, collects the IDs of the events GitLab accepted.
	posted map[string]struct{}
}

// post posts events in batches GitLab accepts, and returns how many events
// were too large for GitLab to accept. If a batch fails, earlier batches stay
// posted; GitLab deduplicates them by cloud_event_id when they are retried.
func (p *auditEventPoster) post(ctx context.Context, events []auditEventRequest) (int, error) {
	tooLarge := 0
	for _, batch := range auditEventBatches(events) {
		n, err := p.postFitted(ctx, batch, false)
		tooLarge += n
		if err != nil {
			return tooLarge, err
		}
	}
	return tooLarge, nil
}

// auditEventBatches splits events into batches of at most maxEventsPerRequest
// events, maxElementsPerRequest JSON elements and maxBytesPerRequest bytes.
func auditEventBatches(events []auditEventRequest) [][]auditEventRequest {
	var batches [][]auditEventRequest
	var batch []auditEventRequest
	elements, size := auditEventsRequestElements, auditEventsRequestBytes
	for _, event := range events {
		n := auditEventElements(event)
		// Counts a comma for every event, one more than the request has.
		b := encodedLen(event) + 1
		full := elements+n > maxElementsPerRequest || size+b > maxBytesPerRequest
		if len(batch) == maxEventsPerRequest || (len(batch) > 0 && full) {
			batches = append(batches, batch)
			batch, elements, size = nil, auditEventsRequestElements, auditEventsRequestBytes
		}
		batch = append(batch, event)
		elements += n
		size += b
	}
	if len(batch) > 0 {
		batches = append(batches, batch)
	}
	return batches
}

// postFitted posts events fitted to the details limit GitLab stated, if it
// has, without the events that cannot fit. A hook that leaves them to the
// fallback sync returns an error instead, so that the fallback sync records
// them in the status file that glab minder doctor reads.
func (p *auditEventPoster) postFitted(ctx context.Context, events []auditEventRequest, refitted bool) (int, error) {
	if p.detailsLimit == 0 {
		return p.postSplitting(ctx, events, refitted)
	}
	fit, _ := fitEvents(events, p.detailsLimit)
	tooLarge := len(events) - len(fit)
	if tooLarge > 0 && p.leavesToFallbackSync() {
		return 0, fmt.Errorf("%d audit events are over GitLab's limit of %d bytes of details", tooLarge, p.detailsLimit)
	}
	if len(fit) == 0 {
		return tooLarge, nil
	}
	n, err := p.postSplitting(ctx, fit, refitted)
	return tooLarge + n, err
}

// postSplitting posts events. If GitLab rejects an event's details and states
// its limit, the poster keeps the limit for the rest of the run and, if that
// fits or drops any of the events, posts them once more fitted to it, from a
// hook too. Each batch is refitted at most once, so a GitLab that states
// another limit each time does not make it retry without end.
//
// Otherwise it posts each half separately if GitLab finds the request over one
// of its JSON limits. When GitLab does not state its details limit, an event
// whose details are too large on their own is posted again fitted to the
// limit of GitLab before 19.6. An event that is still over a limit can never
// be posted, so it is skipped and counted rather than blocking the rest of the
// session.
//
// A hook does not split when the fallback sync is installed, and returns the
// error. It leaves the cursor where it is, so the fallback sync splits the
// batch and records any skipped events in the status file that glab minder
// doctor reads, without the hook using up the rate limit.
func (p *auditEventPoster) postSplitting(ctx context.Context, events []auditEventRequest, refitted bool) (int, error) {
	err := p.postBatch(ctx, events)
	if err == nil {
		p.markPosted(events)
	}
	if limit, ok := statedDetailsLimit(err); ok && !refitted {
		p.detailsLimit = limit
		if _, changed := fitEvents(events, limit); changed {
			return p.postFitted(ctx, events, true)
		}
	}
	if !requestTooLarge(err) || p.leavesToFallbackSync() {
		return 0, err
	}
	if len(events) == 1 {
		if p.detailsLimit == 0 && badRequestWith(err, detailsTooLargeError) {
			if event, ok := fitted(events[0], olderMaxDetailsBytes); ok {
				if err = p.postBatch(ctx, []auditEventRequest{event}); !requestTooLarge(err) {
					if err == nil {
						p.markPosted(events)
					}
					return 0, err
				}
			}
		}
		dbg.Debugf("skipping audit event %s that is too large for GitLab: %v", events[0].CloudEventID, err)
		return 1, nil
	}
	half := len(events) / 2
	tooLarge, err := p.postFitted(ctx, events[:half], refitted)
	if err != nil {
		return tooLarge, err
	}
	n, err := p.postFitted(ctx, events[half:], refitted)
	return tooLarge + n, err
}

// leavesToFallbackSync reports whether this sync is a hook that leaves
// splitting and skipping events to the fallback sync.
func (p *auditEventPoster) leavesToFallbackSync() bool {
	return syncTypeFor(p.opts) == "hook" && fallbackSyncInstalled()
}

// postCounts counts the events of a post that GitLab did not accept. The
// poster collects those it accepted.
type postCounts struct {
	tooLarge int
	// refused counts the events GitLab refused for good for another reason.
	refused int
}

func (c postCounts) plus(other postCounts) postCounts {
	return postCounts{tooLarge: c.tooLarge + other.tooLarge, refused: c.refused + other.refused}
}

func (p *auditEventPoster) markPosted(events []auditEventRequest) {
	if p.posted == nil {
		return
	}
	for _, e := range events {
		p.posted[e.CloudEventID] = struct{}{}
	}
}

// postSkippingRefused posts events in batches, and stops at the first failure
// that can pass. It collects the IDs of the events GitLab accepted in
// p.posted, so that a later sync posts only the rest again.
func (p *auditEventPoster) postSkippingRefused(ctx context.Context, events []auditEventRequest) (postCounts, error) {
	p.posted = map[string]struct{}{}
	var total postCounts
	for _, batch := range auditEventBatches(events) {
		counts, err := p.postRefusedApart(ctx, batch, true)
		total = total.plus(counts)
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// maxRefusedRetries bounds the requests a run makes to find the events
// GitLab refused in a batch, so that a GitLab that refuses every request
// cannot cost a request for each event.
const maxRefusedRetries = 20

// postRefusedApart posts each half of events again when GitLab refuses them
// for good, down to the single events it refuses, so that one event GitLab
// refuses does not drop the others. GitLab stores no event of a request it
// refuses. It refuses the whole batch when GitLab also refuses its first and
// last events on their own, which it checks for a whole batch only, and the
// rest of the batch once the run has made maxRefusedRetries requests for this.
func (p *auditEventPoster) postRefusedApart(ctx context.Context, events []auditEventRequest, wholeBatch bool) (postCounts, error) {
	tooLarge, err := p.postFitted(ctx, events, false)
	switch {
	case err == nil:
		return postCounts{tooLarge: tooLarge}, nil
	case !permanentRejection(err):
		return postCounts{}, err
	}
	// A request over GitLab's JSON limits is split, and GitLab may have
	// accepted a half before refusing the other.
	events = p.unposted(events)
	if len(events) <= 1 || wholeBatch && p.refusesEach(ctx, events, err) {
		return refused(events, err), nil
	}
	half := len(events) / 2
	first, err := p.retryRefusedApart(ctx, events[:half])
	if err != nil {
		return first, err
	}
	second, err := p.retryRefusedApart(ctx, events[half:])
	return first.plus(second), err
}

// retryRefusedApart posts events again, without those GitLab accepted when
// refusesEach posted them on their own, so that GitLab does not get them twice.
func (p *auditEventPoster) retryRefusedApart(ctx context.Context, events []auditEventRequest) (postCounts, error) {
	events = p.unposted(events)
	if len(events) == 0 {
		return postCounts{}, nil
	}
	if !p.spendRetry() {
		return refused(events, errors.New("too many requests to find the events GitLab refused")), nil
	}
	return p.postRefusedApart(ctx, events, false)
}

func (p *auditEventPoster) spendRetry() bool {
	if p.opts.refusedRetries >= maxRefusedRetries {
		return false
	}
	p.opts.refusedRetries++
	return true
}

func refused(events []auditEventRequest, err error) postCounts {
	dbg.Debugf("skipping %d audit events that GitLab refused: %v", len(events), err)
	return postCounts{refused: len(events)}
}

func (p *auditEventPoster) unposted(events []auditEventRequest) []auditEventRequest {
	return slices.DeleteFunc(slices.Clone(events), func(e auditEventRequest) bool {
		_, posted := p.posted[e.CloudEventID]
		return posted
	})
}

// refusesEach reports whether GitLab refuses the first and the last of
// events on their own as it refused them together, as it does a request it
// refuses whatever its events, such as one with an event name it does not
// accept. Without the requests left to check, it reports true.
func (p *auditEventPoster) refusesEach(ctx context.Context, events []auditEventRequest, refusal error) bool {
	var refused *gitlab.ErrorResponse
	if !errors.As(refusal, &refused) {
		return false
	}
	for _, event := range []auditEventRequest{events[0], events[len(events)-1]} {
		if !p.spendRetry() {
			return true
		}
		_, err := p.postFitted(ctx, []auditEventRequest{event}, false)
		var resp *gitlab.ErrorResponse
		if !errors.As(err, &resp) || resp.StatusCode != refused.StatusCode {
			return false
		}
	}
	return true
}

// fallbackSyncInstalled reports whether the fallback sync job is installed for
// this user. A job whose files exist but cannot be read counts as installed.
func fallbackSyncInstalled() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	_, err = fallbacksync.InstalledBinary(runtime.GOOS, home)
	return !errors.Is(err, fallbacksync.ErrNotInstalled) && !errors.Is(err, fallbacksync.ErrUnsupportedOS)
}

// statedDetailsLimit returns the encoded details limit of each event that err
// states, if it is GitLab rejecting an event for its details.
func statedDetailsLimit(err error) (int, bool) {
	var resp *gitlab.ErrorResponse
	if !badRequestWith(err, detailsTooLargeError) || !errors.As(err, &resp) {
		return 0, false
	}
	match := detailsLimitMessage.FindStringSubmatch(resp.Message)
	if match == nil {
		dbg.Debugf("GitLab does not state its audit event details limit: %v", err)
		return 0, false
	}
	kb, _ := strconv.Atoi(match[1])
	return kb * 1024, kb > 0
}

// fitEvents fits the details of events to detailsMargin under limit, and drops
// the events whose details are still over limit. It reports whether it fitted
// or dropped any.
func fitEvents(events []auditEventRequest, limit int) ([]auditEventRequest, bool) {
	fit := make([]auditEventRequest, 0, len(events))
	changed := false
	for _, event := range events {
		event, smaller := fitted(event, limit-detailsMargin)
		changed = changed || smaller
		if encodedLen(event.Details) > limit {
			dbg.Debugf("audit event %s is over GitLab's limit of %d bytes of details", event.CloudEventID, limit)
			continue
		}
		fit = append(fit, event)
	}
	return fit, changed || len(fit) < len(events)
}

// fitted returns event with its details fitted to limit, and whether that
// made them smaller.
func fitted(event auditEventRequest, limit int) (auditEventRequest, bool) {
	if encodedLen(event.Details) <= limit {
		return event, false
	}
	details := maps.Clone(event.Details)
	fitDetails(details, event.responseContent, limit)
	if encodedLen(details) >= encodedLen(event.Details) {
		return event, false
	}
	event.Details = details
	return event, true
}

func requestTooLarge(err error) bool {
	return badRequestWith(err, jsonLimitErrors...)
}

// badRequestWith reports whether err is a 400 from GitLab whose message
// contains one of msgs.
func badRequestWith(err error, msgs ...string) bool {
	var resp *gitlab.ErrorResponse
	if !errors.As(err, &resp) || resp.StatusCode != http.StatusBadRequest {
		return false
	}
	return slices.ContainsFunc(msgs, func(msg string) bool {
		return strings.Contains(resp.Message, msg)
	})
}

const (
	// maxRateLimitWaits is how many times one request waits out GitLab's rate
	// limit before the sync gives up until its next run.
	maxRateLimitWaits = 5
	// maxRateLimitWait caps a single wait. GitLab asks for 60 seconds.
	maxRateLimitWait = 90 * time.Second
	// maxRateLimitWaitPerRun keeps one large session from holding up a run,
	// and the other sessions in it, for long.
	maxRateLimitWaitPerRun = 20 * time.Minute
)

// postBatch posts events in one request. The API client returns GitLab's
// rate limit without waiting, so a sync other than a hook, which must finish
// quickly, waits as GitLab asks.
func (p *auditEventPoster) postBatch(ctx context.Context, events []auditEventRequest) error {
	for waits := 0; ; waits++ {
		err := p.postBatchOnce(ctx, events)
		wait, limited := rateLimitWait(err)
		if !limited || waits == maxRateLimitWaits || syncTypeFor(p.opts) == "hook" ||
			p.opts.rateLimitWaited+wait > maxRateLimitWaitPerRun {
			return err
		}
		p.opts.rateLimitWaited += wait
		if !p.opts.silent {
			p.opts.io.LogInfof("GitLab rate limit reached, retrying in %s\n", wait)
		}
		if err := p.opts.wait(ctx, wait); err != nil {
			return err
		}
	}
}

// rateLimitWait reports whether err is GitLab's rate limit, and how long it
// asks the client to wait.
func rateLimitWait(err error) (time.Duration, bool) {
	var resp *gitlab.ErrorResponse
	if !errors.As(err, &resp) || resp.StatusCode != http.StatusTooManyRequests {
		return 0, false
	}
	wait := time.Minute
	if resp.Response != nil {
		if seconds, err := strconv.Atoi(resp.Response.Header.Get("Retry-After")); err == nil && seconds >= 0 {
			wait = min(time.Duration(seconds)*time.Second, maxRateLimitWait)
		}
	}
	return wait, true
}

func (p *auditEventPoster) postBatchOnce(ctx context.Context, events []auditEventRequest) error {
	reqBody := auditEventsRequest{
		SessionID: p.sessionID,
		Events:    events,
	}

	req, err := p.client.Lab().NewRequest(
		http.MethodPost,
		fmt.Sprintf("projects/%d/ai_agent/audit_events", p.projectID),
		reqBody,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx), api.WithSafeRetries()},
	)
	if err != nil {
		return fmt.Errorf("could not create audit events request: %w", err)
	}

	return gaig.Do(p.client, req, nil)
}

// completeRequest is the body for PATCH /ai_agent/sessions/:id.
type completeRequest struct {
	Status      string `json:"status"`
	Jsonlsha256 string `json:"jsonl_sha256,omitempty"`
}

// completeSession marks a session as completed on GitLab.
func completeSession(ctx context.Context, client *api.Client, projectID int64, sessionID int, sha256 string) error {
	reqBody := completeRequest{
		Status:      "completed",
		Jsonlsha256: sha256,
	}

	req, err := client.Lab().NewRequest(
		http.MethodPatch,
		fmt.Sprintf("projects/%d/ai_agent/sessions/%d", projectID, sessionID),
		reqBody,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx), api.WithSafeRetries()},
	)
	if err != nil {
		return fmt.Errorf("could not create complete request: %w", err)
	}

	if err := gaig.Do(client, req, nil); err != nil {
		return fmt.Errorf("could not complete session: %w", err)
	}

	return nil
}
