package pretooluse

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policydecisions"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/redact"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/toolcallmatcher"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

const (
	logPrefix      = "glab minder policy pre-tool-use"
	eventName      = "PreToolUse"
	bashTool       = "Bash"
	powerShellTool = "PowerShell"
	monitorTool    = "Monitor"
	mcpPrefix      = "mcp__"
	staleAfter     = 24 * time.Hour
	gitTimeout     = 5 * time.Second

	agentClaudeCode = "claude-code"
	agentOpenCode   = "opencode"

	// maxInputBytes keeps the command or file path recorded with a match
	// short, because the audit event of the tool call itself carries its
	// arguments.
	maxInputBytes = 1024
	// maxRedactedBytes bounds the text the hook redacts, so that a long
	// command does not slow the call. It is far enough past maxInputBytes
	// that a secret it cuts in half stays out of the record.
	maxRedactedBytes = 32 * 1024
)

var fileOperations = map[string]string{
	"Grep":         toolcallmatcher.OperationRead,
	"Read":         toolcallmatcher.OperationRead,
	"Write":        toolcallmatcher.OperationWrite,
	"Edit":         toolcallmatcher.OperationEdit,
	"MultiEdit":    toolcallmatcher.OperationEdit,
	"NotebookEdit": toolcallmatcher.OperationEdit,
}

type options struct {
	io         *iostreams.IOStreams
	config     func() config.Config
	executor   cmdutils.Executor
	projectDir string
	agent      string
}

// request is a tool call read from an agent's hook event. toolName is the
// agent's own name for the tool, for the messages. Only a Claude Code
// request has event and input, which the hook records with each match.
type request struct {
	cwd        string
	projectDir string
	toolName   string
	calls      []toolcallmatcher.Call
	event      *hookEvent
	input      string
}

// gitlabProject is the project whose policy snapshot the hook matched a call
// against.
type gitlabProject struct {
	host string
	path string
}

func (p gitlabProject) String() string {
	return p.path
}

type decision struct {
	req     *request
	project gitlabProject
	verdict toolcallmatcher.Verdict
}

type hookEvent struct {
	SessionID     string          `json:"session_id"`
	ToolUseID     string          `json:"tool_use_id"`
	CWD           string          `json:"cwd"`
	HookEventName string          `json:"hook_event_name"`
	ToolName      string          `json:"tool_name"`
	ToolInput     json.RawMessage `json:"tool_input"`
}

// toolCall is a call as the matcher reads it, with the command or file path
// that the agent sent, which glab records with each match.
type toolCall struct {
	toolcallmatcher.Call
	input string
}

type toolInput struct {
	Command      string `json:"command"`
	FilePath     string `json:"file_path"`
	NotebookPath string `json:"notebook_path"`
	Path         string `json:"path"`
}

type hookOutput struct {
	SystemMessage      string              `json:"systemMessage,omitempty"`
	HookSpecificOutput *hookSpecificOutput `json:"hookSpecificOutput,omitempty"`
}

type hookSpecificOutput struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:         f.IO(),
		config:     f.Config,
		executor:   f.Executor(),
		projectDir: os.Getenv(claudehooks.ProjectDirEnv),
	}

	cmd := &cobra.Command{
		Use:   "pre-tool-use",
		Short: "Match a coding agent's tool call against the GitLab policy snapshot of its project. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			Read a Claude Code %[1]sPreToolUse%[1]s hook event from standard input, match the tool call against the AI tool-call policies in the snapshot that glab stores for the GitLab project, and print the decision in the format Claude Code reads. It makes no network call. The project is that of the folder the Claude Code session started in, so changing into another repository does not change the policies. When that folder has no GitLab project, or none of its remotes is on the host set by an environment variable such as %[1]sGITLAB_HOST%[1]s, the project is that of the event's working directory.

			It records each policy that matches a Claude Code tool call, with the command or file path, secrets redacted and cut to 1 KB, in glab's configuration directory. %[1]sglab minder audit sync%[1]s uploads the records to GitLab as audit events.

			- %[1]sPowerShell%[1]s calls are matched on the command as sent.
			- %[1]sBash%[1]s and %[1]sMonitor%[1]s calls are matched on the command and on each simple command in it, with shell wrappers such as %[1]ssudo%[1]s, %[1]senv%[1]s, and %[1]sbash -c%[1]s removed.
			- %[1]sRead%[1]s, %[1]sWrite%[1]s, %[1]sEdit%[1]s, %[1]sMultiEdit%[1]s, %[1]sNotebookEdit%[1]s, and %[1]sGrep%[1]s calls with a path are matched on the file path, made absolute, and with symbolic links resolved.
			- MCP tool calls (%[1]smcp__<server>__<tool>%[1]s) are matched on the server, the tool, and the input.

			When a policy blocks the call, the command denies it and tells the agent why. When a policy asks, Claude Code asks you before it runs the call. Otherwise it prints nothing and exits 0, so the call proceeds under your own Claude Code permission rules. On an error it does the same, but explains the error on standard error, which Claude Code shows only in its debug output.

			With %[1]s--agent opencode%[1]s, the command reads the OpenCode tool call that the glab plugin for OpenCode writes, with the tool, its input, and the folder of the session. The project is that of the session's folder, or of the %[1]sshell%[1]s call's %[1]sworkdir%[1]s when that folder has no GitLab project. When a policy blocks the call, it prints %[1]s{"decision":"deny","message":"..."}%[1]s, and the plugin refuses the call with the message.

			- %[1]sshell%[1]s calls are matched like %[1]sBash%[1]s calls.
			- %[1]sread%[1]s, %[1]swrite%[1]s, %[1]sedit%[1]s, and %[1]sgrep%[1]s calls with a path are matched like the Claude Code file tools.
			- %[1]spatch%[1]s calls are matched on each file the patch adds (a write), updates (an edit), or deletes. A file it moves is also checked as a delete, and its new path as a write. The strictest decision applies.

			OpenCode cannot ask you from this hook, so a policy that asks blocks the call in OpenCode, and the message says that it needs your confirmation. The command does not record the policies that match an OpenCode call.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Match a Bash command the way Claude Code calls the hook
			$ echo '{"cwd":"/home/dev/my-project","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"npm publish"}}' | glab minder policy pre-tool-use

			# Match a file read
			$ echo '{"cwd":"/home/dev/my-project","hook_event_name":"PreToolUse","tool_name":"Read","tool_input":{"file_path":".env"}}' | glab minder policy pre-tool-use

			# Match an OpenCode shell command
			$ echo '{"directory":"/home/dev/my-project","tool":"shell","input":{"command":"npm publish"}}' | glab minder policy pre-tool-use --agent opencode
		`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
			"help:environment":     claudehooks.ProjectDirEnv + ": the folder the Claude Code session started in, which Claude Code sets for its hooks. The hook takes the project from it before the event's working directory. It is ignored with --agent opencode.\n",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return opts.run(cmd.Context())
		},
	}
	cmd.Flags().Var(cmdutils.NewEnumValue([]string{agentClaudeCode, agentOpenCode}, agentClaudeCode, &opts.agent), "agent", "The agent whose hook event to read and whose format to print the decision in: claude-code or opencode.")

	return cmd
}

// failOpen reports a failure that leaves the call to the agent's own
// permission rules. Every failure of the hook passes through it, while the
// usual cases that make no decision return no error and stay silent.
func (o *options) failOpen(reason any) {
	o.io.LogErrorf("%s: allowing the tool call: %s\n", logPrefix, text.SanitizeInline(fmt.Sprint(reason)))
}

// run fails open: a hook that exits non-zero, or prints something Claude Code
// cannot parse, would block or disrupt every tool call. It also recovers from
// a panic, because Go then exits with status 2, which Claude Code reads as a
// decision to block the call.
func (o *options) run(ctx context.Context) error {
	defer func() {
		if r := recover(); r != nil {
			o.failOpen(r)
		}
	}()

	d, err := o.decide(ctx)
	if err != nil {
		o.failOpen(err)
		return nil
	}
	if d == nil {
		return nil
	}
	if output := o.outputFor(d); output != nil {
		if err := o.io.PrintJSON(output); err != nil {
			o.failOpen(fmt.Errorf("could not print the decision: %w", err))
		}
	}
	if d.req.event != nil {
		record(d, time.Now())
	}
	return nil
}

// outputFor returns nil when no policy decides the call. The outputs are
// pointers, and a nil one in an interface is not nil.
func (o *options) outputFor(d *decision) any {
	if o.agent == agentOpenCode {
		if output := openCodeOutputFor(d.req.toolName, d.verdict); output != nil {
			return output
		}
		return nil
	}
	if output := outputFor(d.req.toolName, d.verdict); output != nil {
		return output
	}
	return nil
}

// record runs after the decision is printed, and only logs its failures, so
// that recording cannot change the decision.
func record(d *decision, now time.Time) {
	defer func() {
		if r := recover(); r != nil {
			dbg.Debugf("%s: could not record the policy matches: %v", logPrefix, r)
		}
	}()
	if len(d.verdict.Matches) == 0 || len(d.req.calls) != 1 {
		return
	}
	if err := policydecisions.Append(gaig.StateDir(), d.req.event.SessionID, recordsFor(d, now)); err != nil {
		dbg.Debugf("%s: could not record the policy matches: %v", logPrefix, err)
	}
}

func recordsFor(d *decision, now time.Time) []policydecisions.Record {
	event, call := d.req.event, d.req.calls[0]
	input, truncated := recordedInput(d.req.input)
	// Without a tool use ID, the time tells calls apart, so that GitLab does
	// not drop a match as a copy of another.
	callID := cmp.Or(event.ToolUseID, strconv.FormatInt(now.UnixNano(), 10))
	records := make([]policydecisions.Record, 0, len(d.verdict.Matches))
	for _, match := range d.verdict.Matches {
		records = append(records, policydecisions.Record{
			EventID:           gaig.DeterministicUUID(fmt.Sprintf("policy-match:%s:%s:%d:%d", event.SessionID, callID, match.PolicyID, match.PolicyVersion)),
			Time:              now.UTC(),
			ToolUseID:         event.ToolUseID,
			ToolName:          event.ToolName,
			Target:            call.Target,
			FileOperation:     call.FileOperation,
			MCPServer:         call.MCPServer,
			MCPTool:           call.MCPTool,
			PolicyID:          match.PolicyID,
			PolicyVersion:     match.PolicyVersion,
			PolicyName:        match.PolicyName,
			Mode:              match.Mode,
			Action:            match.Action,
			Decision:          match.Decision,
			RuleIndex:         match.RuleIndex,
			Input:             input,
			InputTruncated:    truncated,
			Host:              d.project.host,
			PathWithNamespace: d.project.path,
		})
	}
	return records
}

// recordedInput redacts before it cuts to maxInputBytes, because a secret
// cut in half no longer matches the patterns that find it.
func recordedInput(input string) (string, bool) {
	input, cut := truncateBytes(input, maxRedactedBytes)
	input, shortened := truncateBytes(redact.Secrets(input), maxInputBytes)
	return input, cut || shortened
}

// truncateBytes cuts s to at most limit bytes without splitting a character.
func truncateBytes(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// decide returns nil, and no error, for another hook event, a call no rule
// reads, a folder without a GitLab project, or a project without a snapshot.
// That leaves the call to the agent's own permission rules.
func (o *options) decide(ctx context.Context) (*decision, error) {
	var req *request
	var err error
	if o.agent == agentOpenCode {
		req, err = readOpenCodeRequest(o.io.In)
	} else {
		req, err = o.readClaudeCodeRequest()
	}
	if err != nil || req == nil {
		return nil, err
	}

	snapshot, project, err := o.snapshotFor(ctx, req)
	if err != nil || snapshot == nil {
		return nil, err
	}
	if snapshot.OlderThan(staleAfter, time.Now()) {
		o.io.LogErrorf("%s: the policy snapshot of %s, generated at %q, is more than a day old; enforcing it anyway\n", logPrefix, project, snapshot.GeneratedAt)
	}
	matcher, skipped := toolcallmatcher.Compile(snapshot)
	for _, err := range skipped {
		o.io.LogErrorf("%s: not enforcing part of the policy snapshot of %s: %s\n", logPrefix, project, text.SanitizeInline(err.Error()))
	}
	return &decision{req: req, project: project, verdict: matcher.DecideAll(req.calls)}, nil
}

// readClaudeCodeRequest returns nil, and no error, for another hook event or
// a call no rule reads.
func (o *options) readClaudeCodeRequest() (*request, error) {
	event, err := readEvent(o.io.In)
	if err != nil {
		return nil, err
	}
	if event.HookEventName != "" && event.HookEventName != eventName {
		dbg.Debugf("%s: ignoring a %s event", logPrefix, event.HookEventName)
		return nil, nil
	}
	cwd, err := workingDir(event.CWD)
	if err != nil {
		return nil, err
	}
	call, ok, err := callFor(event, cwd)
	if err != nil || !ok {
		return nil, err
	}
	return &request{cwd: cwd, projectDir: o.projectDir, toolName: event.ToolName, calls: []toolcallmatcher.Call{call.Call}, event: &event, input: call.input}, nil
}

func workingDir(dir string) (string, error) {
	if dir != "" {
		return dir, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("the hook event has no working directory: %w", err)
	}
	return dir, nil
}

// snapshotFor returns a nil snapshot, and no error, when glab stores no
// snapshots, when neither the session's folder nor cwd belongs to a GitLab
// project glab has credentials for, or when glab stores no snapshot for the
// project, which are the usual cases. It checks for any snapshot first, so
// that without one the hook does not wait for git.
func (o *options) snapshotFor(ctx context.Context, req *request) (*policysnapshot.Snapshot, gitlabProject, error) {
	stateDir := gaig.StateDir()
	_, err := os.Stat(policysnapshot.Dir(stateDir))
	if errors.Is(err, fs.ErrNotExist) {
		dbg.Debugf("%s: no policy snapshots: %v", logPrefix, err)
		return nil, gitlabProject{}, nil
	}
	if err != nil {
		return nil, gitlabProject{}, fmt.Errorf("could not read the policy snapshots: %w", err)
	}
	host, path, err := o.projectFor(ctx, req.projectDir, req.cwd)
	if errors.Is(err, errNoProject) {
		dbg.Debugf("%s: %v", logPrefix, err)
		return nil, gitlabProject{}, nil
	}
	if err != nil {
		return nil, gitlabProject{}, err
	}
	project := gitlabProject{host: host, path: path}
	snapshotPath, err := policysnapshot.PathFor(stateDir, host, path)
	if err != nil {
		return nil, project, err
	}
	snapshot, err := policysnapshot.Read(snapshotPath)
	if errors.Is(err, fs.ErrNotExist) {
		dbg.Debugf("%s: no policy snapshot for %s on %s", logPrefix, path, host)
		return nil, project, nil
	}
	if err != nil {
		return nil, project, fmt.Errorf("%s: %w", snapshotPath, err)
	}
	return snapshot, project, nil
}

// errNoProject means that neither the session's folder nor cwd belongs to a
// GitLab project glab has credentials for.
var errNoProject = errors.New("no GitLab project")

// projectFor returns the host and path of the project of the folder the
// session started in, so that changing into another repository does not
// change the policies. The project of cwd applies when that folder has none,
// such as a folder of several clones, or when none of its remotes is on the
// host set by an environment variable.
func (o *options) projectFor(ctx context.Context, projectDir, cwd string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	dirs := []string{cwd}
	if projectDir != "" && filepath.Clean(projectDir) != filepath.Clean(cwd) {
		dirs = []string{projectDir, cwd}
	}
	var hostErr error
	for _, dir := range dirs {
		host, project, err := gaig.AuthenticatedProjectForDir(ctx, o.executor, o.config(), dir)
		if errors.Is(err, gaig.ErrNoRemote) || errors.Is(err, gaig.ErrNotGitLab) || errors.Is(err, gaig.ErrNoCredentials) {
			dbg.Debugf("%s: no GitLab project for %s: %v", logPrefix, dir, err)
			continue
		}
		// gaig reports a GITLAB_HOST that no remote is on as an error, but the
		// session may have started in a clone from another host before the agent
		// moved into a repository on GITLAB_HOST.
		if errors.Is(err, cmdutils.ErrNoHostOverrideRemote) {
			dbg.Debugf("%s: no GitLab project on the host set by the environment for %s: %v", logPrefix, dir, err)
			if hostErr == nil {
				hostErr = err
			}
			continue
		}
		return host, project, err
	}
	if hostErr != nil {
		return "", "", hostErr
	}
	return "", "", fmt.Errorf("%w for %s", errNoProject, strings.Join(dirs, " or "))
}

func readEvent(r io.Reader) (hookEvent, error) {
	var event hookEvent
	data, err := io.ReadAll(r)
	if err != nil {
		return event, fmt.Errorf("could not read the hook event: %w", err)
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return event, fmt.Errorf("could not parse the hook event: %w", err)
	}
	return event, nil
}

// callFor reports false for a call no rule reads, so the agent's own
// permission rules decide it. glab records no MCP tool input, which can hold
// anything the agent passes to the server.
func callFor(event hookEvent, cwd string) (toolCall, bool, error) {
	if server, tool, ok := mcpTool(event.ToolName); ok {
		input, err := compactJSON(event.ToolInput)
		if err != nil {
			return toolCall{}, false, err
		}
		return toolCall{Call: toolcallmatcher.Call{Target: toolcallmatcher.TargetMCP, MCPServer: server, MCPTool: tool, MCPInput: input}}, true, nil
	}

	operation, isFileTool := fileOperations[event.ToolName]
	if (!isCommandTool(event.ToolName) && !isFileTool) || len(event.ToolInput) == 0 {
		return toolCall{}, false, nil
	}
	var fields toolInput
	if err := json.Unmarshal(event.ToolInput, &fields); err != nil {
		return toolCall{}, false, fmt.Errorf("could not parse the %s tool input: %w", event.ToolName, err)
	}

	if isCommandTool(event.ToolName) {
		if fields.Command == "" {
			return toolCall{}, false, nil
		}
		// The forms follow POSIX shell syntax, which would read a PowerShell
		// escape as a command substitution and deny a harmless command.
		commands := []string{fields.Command}
		if event.ToolName != powerShellTool {
			commands = toolcallmatcher.CommandForms(fields.Command)
		}
		return toolCall{
			Call:  toolcallmatcher.Call{Target: toolcallmatcher.TargetCommand, Commands: commands},
			input: fields.Command,
		}, true, nil
	}
	filePath := cmp.Or(fields.FilePath, fields.NotebookPath, fields.Path)
	if filePath == "" {
		return toolCall{}, false, nil
	}
	return toolCall{
		Call: toolcallmatcher.Call{
			Target:        toolcallmatcher.TargetFile,
			FileOperation: operation,
			FilePaths:     toolcallmatcher.FilePathForms(filePath, cwd),
		},
		input: filePath,
	}, true, nil
}

func isCommandTool(toolName string) bool {
	switch toolName {
	case bashTool, powerShellTool, monitorTool:
		return true
	}
	return false
}

func mcpTool(toolName string) (string, string, bool) {
	name, found := strings.CutPrefix(toolName, mcpPrefix)
	if !found {
		return "", "", false
	}
	server, tool, _ := strings.Cut(name, "__")
	return server, tool, server != "" && tool != ""
}

// compactJSON keeps the key order Claude Code sent, which input patterns may
// rely on, and drops only the whitespace.
func compactJSON(raw json.RawMessage) (string, error) {
	if len(raw) == 0 {
		return "{}", nil
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, raw); err != nil {
		return "", fmt.Errorf("could not read the MCP tool input: %w", err)
	}
	return compacted.String(), nil
}

// outputFor writes the deny reason for the agent, which reads it, and the
// system message and ask reason for the developer, whom Claude Code shows
// them to. It never returns an allow, because an allow would skip the
// developer's own permission prompts.
func outputFor(toolName string, verdict toolcallmatcher.Verdict) *hookOutput {
	deciding := verdict.Deciding()
	policies := policyNames(deciding)
	switch verdict.Decision {
	case toolcallmatcher.DecisionDeny:
		return &hookOutput{
			SystemMessage: withMessages(fmt.Sprintf("%s blocked this %s call", policies, toolName), deciding),
			HookSpecificOutput: &hookSpecificOutput{
				HookEventName:            eventName,
				PermissionDecision:       toolcallmatcher.DecisionDeny,
				PermissionDecisionReason: withMessages("Blocked by "+policies, deciding),
			},
		}
	case toolcallmatcher.DecisionAsk:
		return &hookOutput{
			HookSpecificOutput: &hookSpecificOutput{
				HookEventName:            eventName,
				PermissionDecision:       toolcallmatcher.DecisionAsk,
				PermissionDecisionReason: withMessages(fmt.Sprintf("%s asked for confirmation of this %s call", policies, toolName), deciding),
			},
		}
	default:
		return nil
	}
}

// policyMessage puts a policy message on one line, without terminal control
// sequences or invisible characters, and cuts it at maxMessageRunes.
func policyMessage(message string) string {
	message = text.SanitizeInlineVisible(message)
	if runes := []rune(message); len(runes) > maxMessageRunes {
		message = strings.TrimRight(string(runes[:maxMessageRunes-1]), " ") + "…"
	}
	return message
}

// policyNames falls back to a policy's ID when nothing visible is left of its
// name, so the developer can still tell which policy decided.
func policyNames(matches []toolcallmatcher.Match) string {
	names := make([]string, 0, len(matches))
	for _, match := range matches {
		name := text.SanitizeInlineVisible(match.PolicyName)
		if name == "" {
			names = append(names, "ID "+strconv.FormatUint(match.PolicyID, 10))
			continue
		}
		names = append(names, strconv.Quote(name))
	}
	if len(names) == 1 {
		return "GitLab policy " + names[0]
	}
	return "GitLab policies " + strings.Join(names, ", ")
}

// maxMessageRunes keeps one policy from filling the agent's context. A GitLab
// admin writes the message, and the agent reads a deny reason.
const maxMessageRunes = 500

// withMessages ends each policy message as a sentence, so that several read
// as one paragraph.
func withMessages(reason string, matches []toolcallmatcher.Match) string {
	var messages []string
	for _, match := range matches {
		message := policyMessage(match.Message)
		if message == "" {
			continue
		}
		if !strings.HasSuffix(message, ".") && !strings.HasSuffix(message, "!") && !strings.HasSuffix(message, "?") && !strings.HasSuffix(message, "…") {
			message += "."
		}
		if !slices.Contains(messages, message) {
			messages = append(messages, message)
		}
	}
	if len(messages) == 0 {
		return reason + "."
	}
	return reason + ": " + strings.Join(messages, " ")
}
