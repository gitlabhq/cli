//go:build !integration

package pretooluse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

const testHost = "gitlab.example.com"

var projectCount atomic.Int64

// hookEnv gives each test its own project, because the snapshots of all
// tests share the configuration directory that TestMain isolates.
type hookEnv struct {
	t       *testing.T
	project string
	session string
	cwd     string
	// projectDir is the session's folder, with its own remote.
	projectDir    string
	projectRemote string
	remote        string
	remoteCalls   atomic.Int64
	gitErr        error
	cfg           config.Config
}

func newHookEnv(t *testing.T) *hookEnv {
	t.Helper()
	n := projectCount.Add(1)
	project := fmt.Sprintf("my-group/project-%d", n)
	return &hookEnv{
		t:       t,
		project: project,
		session: fmt.Sprintf("session-%d", n),
		cwd:     t.TempDir(),
		remote:  "git@" + testHost + ":" + project + ".git",
	}
}

func (e *hookEnv) writeSnapshot(encoded string) {
	e.t.Helper()
	path, err := policysnapshot.PathFor(gaig.StateDir(), testHost, e.project)
	require.NoError(e.t, err)
	require.NoError(e.t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(e.t, os.WriteFile(path, []byte(encoded), 0o600))
}

func (e *hookEnv) writePolicies(policies ...policysnapshot.Policy) {
	e.t.Helper()
	e.writeSnapshot(snapshotJSON(e.t, time.Now(), policies...))
}

func snapshotJSON(t *testing.T, generatedAt time.Time, policies ...policysnapshot.Policy) string {
	t.Helper()
	encoded, err := json.Marshal(policysnapshot.Snapshot{
		SchemaVersion: policysnapshot.SchemaVersion,
		GeneratedAt:   generatedAt.UTC().Format(time.RFC3339),
		Policies:      policies,
	})
	require.NoError(t, err)
	return string(encoded)
}

// run fails the test unless the hook exits 0, because any other status would
// disrupt Claude Code.
func (e *hookEnv) run(stdin string) (string, string) {
	e.t.Helper()
	return e.runWithArgs("", stdin)
}

func (e *hookEnv) runWithArgs(args, stdin string) (string, string) {
	e.t.Helper()
	executor := cmdtest.NewMockExecutor(gomock.NewController(e.t))
	executor.EXPECT().
		ExecWithIO(gomock.Any(), "git", gomock.Any(), nil, nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, args, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			if e.gitErr != nil {
				return e.gitErr
			}
			remote := e.remote
			if e.projectDir != "" && args[1] == e.projectDir {
				remote = e.projectRemote
			} else {
				assert.Equal(e.t, e.cwd, args[1])
			}
			// The lookup asks git for the remotes, and for the remote that
			// glab repo set-default chose, which these tests never set.
			if args[2] != "remote" {
				return exitStatus(1)
			}
			e.remoteCalls.Add(1)
			if remote == "" {
				return nil
			}
			_, err := io.WriteString(stdout, "origin\t"+remote+" (fetch)\norigin\t"+remote+" (push)\n")
			return err
		}).
		AnyTimes()
	cfg := e.cfg
	if cfg == nil {
		cfg = loggedIn()
	}
	exec := cmdtest.SetupCmdForTest(e.t, NewCmd, false,
		cmdtest.WithStdin(stdin),
		cmdtest.WithExecutor(executor),
		cmdtest.WithConfig(cfg),
	)

	out, err := exec(args)
	require.NoError(e.t, err, "the hook must exit 0 so that the agent never blocks on it")
	return out.OutBuf.String(), out.ErrBuf.String()
}

func loggedIn() config.Config {
	return config.NewFromString("hosts:\n  " + testHost + ":\n    token: x\n")
}

// exitStatus stands in for the *exec.ExitError of a git that exits non-zero.
type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(s)) }

func (s exitStatus) ExitCode() int { return int(s) }

type failingHosts struct{ config.Config }

func (failingHosts) Hosts() ([]string, error) {
	return nil, errors.New("the configuration is unreadable")
}

func (e *hookEnv) event(toolName string, toolInput any) string {
	e.t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"session_id":      e.session,
		"transcript_path": "/home/dev/.claude/projects/" + e.session + ".jsonl",
		"cwd":             e.cwd,
		"hook_event_name": "PreToolUse",
		"tool_name":       toolName,
		"tool_input":      toolInput,
		"tool_use_id":     "toolu_01",
	})
	require.NoError(e.t, err)
	return string(encoded)
}

func (e *hookEnv) bash(command string) string {
	return e.event("Bash", map[string]any{"command": command, "description": "Run it"})
}

func parseOutput(t *testing.T, stdout string) hookOutput {
	t.Helper()
	var output hookOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &output), stdout)
	return output
}

func commandPolicy(name, mode, action, message string, patterns ...string) policysnapshot.Policy {
	return policysnapshot.Policy{
		ID: 12, Version: 1, Name: name, Mode: mode, Action: action, Message: message,
		Rules: []policysnapshot.Rule{{RuleIndex: 0, Target: "command", BlockedPatterns: patterns}},
	}
}

func withID(policy policysnapshot.Policy, id uint64) policysnapshot.Policy {
	policy.ID = id
	return policy
}

func fileRule(operations []string, patterns ...string) policysnapshot.Rule {
	return policysnapshot.Rule{Target: "file", Operations: operations, PathPatterns: patterns}
}

func filePolicy(name string, rule policysnapshot.Rule) policysnapshot.Policy {
	return policysnapshot.Policy{ID: 13, Version: 1, Name: name, Mode: "enforce", Action: "block", Message: name, Rules: []policysnapshot.Rule{rule}}
}

func TestPreToolUse_PrintsTheDecision(t *testing.T) {
	t.Parallel()
	publish := `npm\s+publish`

	tests := []struct {
		name     string
		policies []policysnapshot.Policy
		want     hookOutput
	}{
		{
			name:     "a blocking policy denies, with a reason for the agent and a message for the developer",
			policies: []policysnapshot.Policy{commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD.", publish)},
			want: hookOutput{
				SystemMessage: `GitLab policy "No publishing" blocked this Bash call: Publish from CI/CD.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policy "No publishing": Publish from CI/CD.`,
				},
			},
		},
		{
			name:     "a policy name and message are put on one line without control or invisible characters",
			policies: []policysnapshot.Policy{commandPolicy("No\ufe0f \u200b publishing\n\u200b", "enforce", "block", "Publish\n\n\x1b[31mfrom CI/CD\x1b[0m\tonly\u200b\u202e\U000E0041\ufe0f\U000E0100\u3164 \u200b", publish)},
			want: hookOutput{
				SystemMessage: `GitLab policy "No publishing" blocked this Bash call: Publish from CI/CD only.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policy "No publishing": Publish from CI/CD only.`,
				},
			},
		},
		{
			name:     "a policy message of only invisible characters counts as no message",
			policies: []policysnapshot.Policy{commandPolicy("No publishing", "enforce", "block", "\u200b \u200b", publish)},
			want: hookOutput{
				SystemMessage: `GitLab policy "No publishing" blocked this Bash call.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policy "No publishing".`,
				},
			},
		},
		{
			name:     "private-use and unassigned code points are removed from a policy name and message",
			policies: []policysnapshot.Policy{commandPolicy("No\ue000 publishing\U000F0041", "enforce", "block", "Publish \U0003FFFEfrom\ue000 CI/CD.", publish)},
			want: hookOutput{
				SystemMessage: `GitLab policy "No publishing" blocked this Bash call: Publish from CI/CD.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policy "No publishing": Publish from CI/CD.`,
				},
			},
		},
		{
			name:     "a policy whose name is only invisible characters is named by its ID",
			policies: []policysnapshot.Policy{commandPolicy("\u200b\ue000 \ufe0f", "enforce", "block", "Publish from CI/CD.", publish)},
			want: hookOutput{
				SystemMessage: `GitLab policy ID 12 blocked this Bash call: Publish from CI/CD.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policy ID 12: Publish from CI/CD.`,
				},
			},
		},
		{
			name:     "a long policy message is cut between characters, without a space before the ellipsis",
			policies: []policysnapshot.Policy{commandPolicy("No publishing", "enforce", "block", strings.Repeat("é", 498)+" "+strings.Repeat("é", 100), publish)},
			want: hookOutput{
				SystemMessage: `GitLab policy "No publishing" blocked this Bash call: ` + strings.Repeat("é", 498) + "…",
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policy "No publishing": ` + strings.Repeat("é", 498) + "…",
				},
			},
		},
		{
			name:     "a blocking policy without a message",
			policies: []policysnapshot.Policy{commandPolicy("No publishing", "enforce", "block", "", publish)},
			want: hookOutput{
				SystemMessage: `GitLab policy "No publishing" blocked this Bash call.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policy "No publishing".`,
				},
			},
		},
		{
			name: "several blocking policies are named together",
			policies: []policysnapshot.Policy{
				commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD.", publish),
				commandPolicy("No npm", "enforce", "block", "Use the internal registry.", `^npm\b`),
			},
			want: hookOutput{
				SystemMessage: `GitLab policies "No publishing", "No npm" blocked this Bash call: Publish from CI/CD. Use the internal registry.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policies "No publishing", "No npm": Publish from CI/CD. Use the internal registry.`,
				},
			},
		},
		{
			name: "a policy named by its ID stands on its own among named policies",
			policies: []policysnapshot.Policy{
				commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD.", publish),
				withID(commandPolicy("\u200b", "enforce", "block", "Use the internal registry.", `^npm\b`), 14),
			},
			want: hookOutput{
				SystemMessage: `GitLab policies "No publishing", ID 14 blocked this Bash call: Publish from CI/CD. Use the internal registry.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policies "No publishing", ID 14: Publish from CI/CD. Use the internal registry.`,
				},
			},
		},
		{
			name:     "an asking policy asks, with a reason for the developer",
			policies: []policysnapshot.Policy{commandPolicy("Confirm publishing", "enforce", "ask_user", "Check the version first.", publish)},
			want: hookOutput{
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "ask",
					PermissionDecisionReason: `GitLab policy "Confirm publishing" asked for confirmation of this Bash call: Check the version first.`,
				},
			},
		},
		{
			name:     "a message without an ending gets a period",
			policies: []policysnapshot.Policy{commandPolicy("Confirm publishing", "enforce", "ask_user", "  Check the version first  ", publish)},
			want: hookOutput{
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "ask",
					PermissionDecisionReason: `GitLab policy "Confirm publishing" asked for confirmation of this Bash call: Check the version first.`,
				},
			},
		},
		{
			name: "a deny wins over an ask",
			policies: []policysnapshot.Policy{
				commandPolicy("Confirm publishing", "enforce", "ask_user", "Check the version first.", publish),
				commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD.", publish),
			},
			want: hookOutput{
				SystemMessage: `GitLab policy "No publishing" blocked this Bash call: Publish from CI/CD.`,
				HookSpecificOutput: &hookSpecificOutput{
					HookEventName:            "PreToolUse",
					PermissionDecision:       "deny",
					PermissionDecisionReason: `Blocked by GitLab policy "No publishing": Publish from CI/CD.`,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(tt.policies...)

			stdout, stderr := env.run(env.bash("npm publish"))

			assert.Equal(t, tt.want, parseOutput(t, stdout))
			assert.Empty(t, stderr)
		})
	}
}

func TestPreToolUse_PrintsNothingWhenNoPolicyDecides(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		policy policysnapshot.Policy
	}{
		{name: "no pattern matches", policy: commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`)},
		{name: "a policy not in enforce mode", policy: commandPolicy("Not enforced", "audit", "block", "Logged", `npm`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(tt.policy)

			stdout, stderr := env.run(env.bash("npm install"))

			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
		})
	}
}

func TestPreToolUse_MatchesATokenInTheCommandAsSent(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	token := "glpat-" + strings.Repeat("a1B2", 5)
	env.writePolicies(commandPolicy("No tokens", "enforce", "block", "Tokens in commands are blocked", `glpat-[0-9A-Za-z]{20}`))

	stdout, _ := env.run(env.bash(`curl -H "PRIVATE-TOKEN: ` + token + `" https://gitlab.com/api/v4/user`))

	output := parseOutput(t, stdout)
	require.NotNil(t, output.HookSpecificOutput)
	assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
}

func TestPreToolUse_MatchesEachSimpleCommand(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `^npm\s+publish(\s|$)`))

	stdout, _ := env.run(env.bash("cd packages/ui && npm publish"))

	output := parseOutput(t, stdout)
	require.NotNil(t, output.HookSpecificOutput)
	assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
}

func TestPreToolUse_MatchesEachShellTool(t *testing.T) {
	t.Parallel()

	for _, toolName := range []string{"Bash", "Monitor"} {
		t.Run(toolName, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `^npm\s+publish(\s|$)`))

			stdout, _ := env.run(env.event(toolName, map[string]any{"command": "cd app; npm publish", "description": "Run it"}))

			output := parseOutput(t, stdout)
			require.NotNil(t, output.HookSpecificOutput)
			assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
		})
	}
}

func TestPreToolUse_MatchesPowerShellCommandsAsSent(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `^npm\s+publish(\s|$)`, `(^|;\s*)Remove-Item\s`))

	blocked, _ := env.run(env.event("PowerShell", map[string]any{"command": "cd app; Remove-Item -Recurse dist"}))
	harmless, _ := env.run(env.event("PowerShell", map[string]any{"command": "git commit -m \"docs: mention `npm publish`\""}))

	output := parseOutput(t, blocked)
	require.NotNil(t, output.HookSpecificOutput)
	assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
	assert.Empty(t, harmless, "a backtick escapes in PowerShell, so it starts no command")
}

func TestPreToolUse_MapsFileToolsToOperations(t *testing.T) {
	t.Parallel()
	policies := []policysnapshot.Policy{
		filePolicy("No env reads", fileRule([]string{"read"}, `\.env$`)),
		filePolicy("No lockfile writes", fileRule([]string{"write"}, `\.lock$`)),
		filePolicy("No key edits", fileRule([]string{"edit"}, `\.pem$`)),
		filePolicy("No SSH access", fileRule([]string{"any"}, `/\.ssh/`)),
	}

	tests := []struct {
		name      string
		toolName  string
		toolInput map[string]any
		want      string
	}{
		{name: "Read is a read", toolName: "Read", toolInput: map[string]any{"file_path": "/repo/.env"}, want: "No env reads"},
		{name: "Write is a write", toolName: "Write", toolInput: map[string]any{"file_path": "/repo/yarn.lock", "content": "x"}, want: "No lockfile writes"},
		{name: "Edit is an edit", toolName: "Edit", toolInput: map[string]any{"file_path": "/repo/key.pem", "old_string": "a", "new_string": "b"}, want: "No key edits"},
		{name: "MultiEdit is an edit", toolName: "MultiEdit", toolInput: map[string]any{"file_path": "/repo/key.pem", "edits": []any{}}, want: "No key edits"},
		{name: "NotebookEdit is an edit of its notebook path", toolName: "NotebookEdit", toolInput: map[string]any{"notebook_path": "/repo/key.pem", "new_source": "x"}, want: "No key edits"},
		{name: "Grep with a path is a read", toolName: "Grep", toolInput: map[string]any{"pattern": "TOKEN", "path": "/repo/.env"}, want: "No env reads"},
		{name: "any covers every tool", toolName: "Write", toolInput: map[string]any{"file_path": "/home/dev/.ssh/config"}, want: "No SSH access"},
		{name: "a Write is not a read", toolName: "Write", toolInput: map[string]any{"file_path": "/repo/.env"}},
		{name: "a Read is not an edit", toolName: "Read", toolInput: map[string]any{"file_path": "/repo/key.pem"}},
		{name: "an Edit is not a write", toolName: "Edit", toolInput: map[string]any{"file_path": "/repo/yarn.lock"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(policies...)

			stdout, _ := env.run(env.event(tt.toolName, tt.toolInput))

			if tt.want == "" {
				assert.Empty(t, stdout)
				return
			}
			output := parseOutput(t, stdout)
			require.NotNil(t, output.HookSpecificOutput)
			assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
			assert.Equal(t, `Blocked by GitLab policy "`+tt.want+`": `+tt.want+".", output.HookSpecificOutput.PermissionDecisionReason)
		})
	}
}

func TestPreToolUse_ResolvesARelativePathFromTheEventCWD(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	realCWD, err := filepath.EvalSymlinks(env.cwd)
	require.NoError(t, err)
	env.writePolicies(filePolicy("No secrets", fileRule([]string{"read"}, "^"+regexp.QuoteMeta(filepath.ToSlash(realCWD))+"/secrets/token$")))

	stdout, _ := env.run(env.event("Read", map[string]any{"file_path": "config/../secrets/token"}))

	output := parseOutput(t, stdout)
	require.NotNil(t, output.HookSpecificOutput)
	assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
}

func TestPreToolUse_MatchesMCPCalls(t *testing.T) {
	t.Parallel()
	policy := policysnapshot.Policy{
		ID: 14, Version: 2, Name: "No dropped tables", Mode: "enforce", Action: "block", Message: "No DROP TABLE",
		Rules: []policysnapshot.Rule{{Target: "mcp", ServerPatterns: []string{"^postgres$"}, ToolPatterns: []string{"^query$"}, InputPatterns: []string{`(?i)"sql":"drop\s+table`}}},
	}

	tests := []struct {
		name     string
		toolName string
		input    map[string]any
		denied   bool
	}{
		{name: "the server, tool and input match", toolName: "mcp__postgres__query", input: map[string]any{"sql": "DROP TABLE users;"}, denied: true},
		{name: "another server", toolName: "mcp__github__query", input: map[string]any{"sql": "DROP TABLE users;"}},
		{name: "another tool", toolName: "mcp__postgres__describe", input: map[string]any{"sql": "DROP TABLE users;"}},
		{name: "a harmless input", toolName: "mcp__postgres__query", input: map[string]any{"sql": "SELECT 1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(policy)

			stdout, _ := env.run(env.event(tt.toolName, tt.input))

			if !tt.denied {
				assert.Empty(t, stdout)
				return
			}
			output := parseOutput(t, stdout)
			require.NotNil(t, output.HookSpecificOutput)
			assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
			assert.Equal(t, `GitLab policy "No dropped tables" blocked this mcp__postgres__query call: No DROP TABLE.`, output.SystemMessage)
		})
	}
}

func TestPreToolUse_IgnoresCallsNoRuleReads(t *testing.T) {
	t.Parallel()
	everything := []policysnapshot.Policy{
		commandPolicy("Every command", "enforce", "block", "No", `.`),
		filePolicy("Every file", fileRule([]string{"any"}, `.`)),
		{Name: "Every MCP call", Mode: "enforce", Action: "block", Rules: []policysnapshot.Rule{{Target: "mcp"}}},
	}

	tests := []struct {
		name  string
		event func(e *hookEnv) string
	}{
		{name: "Grep without a path", event: func(e *hookEnv) string { return e.event("Grep", map[string]any{"pattern": "x"}) }},
		{name: "Glob", event: func(e *hookEnv) string { return e.event("Glob", map[string]any{"pattern": "**/.env"}) }},
		{name: "WebFetch", event: func(e *hookEnv) string { return e.event("WebFetch", map[string]any{"url": "https://example.com"}) }},
		{name: "Task", event: func(e *hookEnv) string { return e.event("Task", map[string]any{"prompt": "npm publish"}) }},
		{name: "an MCP name without a tool", event: func(e *hookEnv) string { return e.event("mcp__postgres", map[string]any{}) }},
		{name: "a Bash call without a command", event: func(e *hookEnv) string { return e.event("Bash", map[string]any{}) }},
		{name: "a Bash call without input", event: func(e *hookEnv) string { return e.event("Bash", nil) }},
		{name: "a Read call without a path", event: func(e *hookEnv) string { return e.event("Read", map[string]any{}) }},
		{
			name: "another hook event",
			event: func(e *hookEnv) string {
				return strings.Replace(e.bash("npm publish"), `"PreToolUse"`, `"PostToolUse"`, 1)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(everything...)

			stdout, stderr := env.run(tt.event(env))

			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Zero(t, env.remoteCalls.Load(), "a call no rule reads must not wait for git")
		})
	}
}

func TestPreToolUse_FailsOpen(t *testing.T) {
	t.Parallel()
	blocking := commandPolicy("No publishing", "enforce", "block", "No", `npm`)

	tests := []struct {
		name       string
		setup      func(e *hookEnv)
		stdin      func(e *hookEnv) string
		wantStderr string
	}{
		{
			name:  "the folder has no Git remote",
			setup: func(e *hookEnv) { e.writePolicies(blocking); e.remote = "" },
		},
		{
			name:  "the remote is not on a GitLab host glab is logged in to",
			setup: func(e *hookEnv) { e.writePolicies(blocking); e.remote = "git@github.com:someone/" + e.project + ".git" },
		},
		{
			name:  "the remote is a local path",
			setup: func(e *hookEnv) { e.writePolicies(blocking); e.remote = "/srv/git/" + e.project + ".git" },
		},
		{
			name:  "glab is logged in to no host",
			setup: func(e *hookEnv) { e.writePolicies(blocking); e.cfg = config.NewFromString("git_protocol: ssh\n") },
		},
		{
			name:  "the folder is outside a Git repository",
			setup: func(e *hookEnv) { e.writePolicies(blocking); e.gitErr = exitStatus(128) },
		},
		{
			name: "git fails with a message over several lines, with terminal control codes",
			setup: func(e *hookEnv) {
				e.writePolicies(blocking)
				e.gitErr = errors.New("fatal:\a \x1b[31mbad\x1b[0m config\n\nsee the log")
			},
			wantStderr: "fatal: bad config see the log",
		},
		{
			name:       "git is missing",
			setup:      func(e *hookEnv) { e.writePolicies(blocking); e.gitErr = exec.ErrNotFound },
			wantStderr: exec.ErrNotFound.Error(),
		},
		{
			name:       "git runs out of time",
			setup:      func(e *hookEnv) { e.writePolicies(blocking); e.gitErr = context.DeadlineExceeded },
			wantStderr: context.DeadlineExceeded.Error(),
		},
		{
			name: "the remote is not a URL",
			setup: func(e *hookEnv) {
				e.writePolicies(blocking)
				e.remote = "https://" + testHost + ":port/" + e.project + ".git"
			},
		},
		{
			name:       "the configured hosts cannot be read",
			setup:      func(e *hookEnv) { e.writePolicies(blocking); e.cfg = failingHosts{loggedIn()} },
			wantStderr: "could not read configured GitLab hosts",
		},
		{
			name:  "glab stores no snapshot for the project",
			setup: func(*hookEnv) {},
		},
		{
			name:       "the snapshot has an unsupported schema version",
			setup:      func(e *hookEnv) { e.writeSnapshot(`{"schema_version":3,"policies":[]}`) },
			wantStderr: "unsupported schema version 3",
		},
		{
			name:       "the snapshot is not JSON",
			setup:      func(e *hookEnv) { e.writeSnapshot(`not json`) },
			wantStderr: "could not parse the policy snapshot",
		},
		{
			name:       "the hook event is not JSON",
			setup:      func(e *hookEnv) { e.writePolicies(blocking) },
			stdin:      func(*hookEnv) string { return "not json" },
			wantStderr: "could not parse the hook event",
		},
		{
			name:       "the Bash tool input is not an object",
			setup:      func(e *hookEnv) { e.writePolicies(blocking) },
			stdin:      func(e *hookEnv) string { return e.event("Bash", "npm publish") },
			wantStderr: "could not parse the Bash tool input",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			tt.setup(env)
			stdin := env.bash("npm publish")
			if tt.stdin != nil {
				stdin = tt.stdin(env)
			}

			stdout, stderr := env.run(stdin)

			assert.Empty(t, stdout)
			if tt.wantStderr == "" {
				assert.Empty(t, stderr)
				return
			}
			assert.Contains(t, stderr, "allowing the tool call")
			assert.Contains(t, stderr, tt.wantStderr)
			assert.Equal(t, 1, strings.Count(stderr, "\n"), "the explanation must fit on one line")
		})
	}
}

func TestPreToolUse_EnforcesAStaleSnapshotWithAWarning(t *testing.T) {
	t.Parallel()
	blocking := commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`)

	tests := []struct {
		name        string
		generatedAt time.Time
		wantWarning bool
	}{
		{name: "a snapshot from an hour ago", generatedAt: time.Now().Add(-time.Hour)},
		{name: "a snapshot from two days ago", generatedAt: time.Now().Add(-48 * time.Hour), wantWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writeSnapshot(snapshotJSON(t, tt.generatedAt, blocking))

			stdout, stderr := env.run(env.bash("npm publish"))

			output := parseOutput(t, stdout)
			require.NotNil(t, output.HookSpecificOutput)
			assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
			if !tt.wantWarning {
				assert.Empty(t, stderr)
				return
			}
			assert.Contains(t, stderr, "the policy snapshot of "+env.project)
			assert.Contains(t, stderr, "is more than a day old")
			assert.Equal(t, 1, strings.Count(stderr, "\n"), "the warning must fit on one line")
		})
	}
}

func TestPreToolUse_ResolvesTheProjectFromTheEventCWD(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))

	stdout, _ := env.run(env.bash("npm publish"))

	output := parseOutput(t, stdout)
	require.NotNil(t, output.HookSpecificOutput)
	assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
	assert.Equal(t, int64(1), env.remoteCalls.Load())
}

// Not parallel: it sets the folder Claude Code gives its hooks.
func TestPreToolUse_ResolvesTheProjectFromTheSessionFolder(t *testing.T) {
	env := newHookEnv(t)
	env.projectDir, env.projectRemote = t.TempDir(), env.remote
	env.remote = "git@" + testHost + ":my-group/nested.git"
	t.Setenv(claudehooks.ProjectDirEnv, env.projectDir)
	realCWD, err := filepath.EvalSymlinks(env.cwd)
	require.NoError(t, err)
	env.writePolicies(
		commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`),
		filePolicy("No secrets", fileRule([]string{"read"}, "^"+regexp.QuoteMeta(filepath.ToSlash(realCWD))+"/secrets/token$")),
	)

	command, _ := env.run(env.bash("npm publish"))
	read, _ := env.run(env.event("Read", map[string]any{"file_path": "secrets/token"}))

	commandOutput, readOutput := parseOutput(t, command), parseOutput(t, read)
	require.NotNil(t, commandOutput.HookSpecificOutput)
	assert.Equal(t, "deny", commandOutput.HookSpecificOutput.PermissionDecision)
	require.NotNil(t, readOutput.HookSpecificOutput, "a relative path resolves from the event's working directory")
	assert.Equal(t, "deny", readOutput.HookSpecificOutput.PermissionDecision)
	assert.Equal(t, int64(2), env.remoteCalls.Load(), "the nested repository must not be asked")
}

// Not parallel: it sets the folder Claude Code gives its hooks.
func TestPreToolUse_ResolvesTheProjectFromTheEventCWDWhenTheSessionFolderHasNone(t *testing.T) {
	env := newHookEnv(t)
	env.projectDir = t.TempDir()
	t.Setenv(claudehooks.ProjectDirEnv, env.projectDir)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))

	stdout, _ := env.run(env.bash("npm publish"))

	output := parseOutput(t, stdout)
	require.NotNil(t, output.HookSpecificOutput)
	assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
	assert.Equal(t, int64(2), env.remoteCalls.Load(), "the session folder is asked first")
}

// Not parallel: it sets the folder Claude Code gives its hooks, and the host
// glab uses.
func TestPreToolUse_ResolvesTheProjectFromTheEventCWDWhenTheSessionFolderIsNotOnTheHostSetInTheEnvironment(t *testing.T) {
	t.Setenv("GITLAB_HOST", testHost)
	env := newHookEnv(t)
	env.projectDir, env.projectRemote = t.TempDir(), "git@github.com:someone/clone.git"
	t.Setenv(claudehooks.ProjectDirEnv, env.projectDir)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))

	stdout, stderr := env.run(env.bash("npm publish"))

	output := parseOutput(t, stdout)
	require.NotNil(t, output.HookSpecificOutput)
	assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
	assert.Empty(t, stderr)
	assert.Equal(t, int64(2), env.remoteCalls.Load(), "the session folder is asked first")
}

// Not parallel: it sets the folder Claude Code gives its hooks, and the host
// glab uses.
func TestPreToolUse_ReportsAHostSetInTheEnvironmentThatNoRemoteOfEitherFolderMatches(t *testing.T) {
	tests := []struct {
		name string
		// remote is the remote of the event's working directory.
		remote string
	}{
		{name: "the working directory is on another host", remote: "git@github.com:someone/other.git"},
		{name: "the working directory has no remote"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GITLAB_HOST", testHost)
			env := newHookEnv(t)
			env.projectDir, env.projectRemote = t.TempDir(), "git@github.com:someone/clone.git"
			env.remote = tt.remote
			t.Setenv(claudehooks.ProjectDirEnv, env.projectDir)
			env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))

			stdout, stderr := env.run(env.bash("npm publish"))

			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "allowing the tool call")
			assert.Contains(t, stderr, "GITLAB_HOST is currently set to "+testHost)
			assert.Equal(t, int64(2), env.remoteCalls.Load(), "the working directory is asked too")
		})
	}
}

func TestPreToolUse_SkipsARuleItCannotCompileAndEnforcesTheRest(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.writePolicies(
		commandPolicy("Broken", "enforce", "block", "No", "(unclosed\nline"),
		commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD.", `npm\s+publish`),
	)

	stdout, stderr := env.run(env.bash("npm publish"))

	output := parseOutput(t, stdout)
	require.NotNil(t, output.HookSpecificOutput)
	assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
	assert.Contains(t, stderr, "not enforcing part of the policy snapshot of")
	assert.Contains(t, stderr, `("Broken") rule 1`)
	assert.Equal(t, 1, strings.Count(stderr, "\n"), "each skipped rule fits on one line")
}

// Not parallel: it sets the host glab uses.
func TestPreToolUse_ReportsAHostSetInTheEnvironmentThatNoRemoteIsOnInOneLine(t *testing.T) {
	t.Setenv("GITLAB_HOST", testHost)
	env := newHookEnv(t)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))
	env.remote = "git@github.com:someone/" + env.project + ".git"

	stdout, stderr := env.run(env.bash("npm publish"))

	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "allowing the tool call")
	assert.Contains(t, stderr, "GITLAB_HOST is currently set to "+testHost)
	assert.Equal(t, 1, strings.Count(stderr, "\n"), "the explanation must fit on one line")
}

// Not parallel: it points the configuration directory, which every test
// shares, at an empty folder.
func TestPreToolUse_DoesNotRunGitWithoutAnySnapshot(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	env := newHookEnv(t)

	stdout, stderr := env.run(env.bash("npm publish"))

	assert.Empty(t, stdout)
	assert.Empty(t, stderr)
	assert.Zero(t, env.remoteCalls.Load())
}

// Not parallel: it points the configuration directory, which every test
// shares, at a file.
func TestPreToolUse_ReportsSnapshotsItCannotRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a path through a file as not found")
	}
	configFile := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(configFile, nil, 0o600))
	t.Setenv("GLAB_CONFIG_DIR", configFile)
	env := newHookEnv(t)

	stdout, stderr := env.run(env.bash("npm publish"))

	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "allowing the tool call: could not read the policy snapshots")
	assert.Equal(t, 1, strings.Count(stderr, "\n"))
	assert.Zero(t, env.remoteCalls.Load())
}
