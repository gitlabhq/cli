//go:build !integration

package pretooluse

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
)

const openCodeArgs = "--agent opencode"

// openCodeEvent is written the way the glab plugin for OpenCode writes it.
func (e *hookEnv) openCodeEvent(tool string, input any) string {
	e.t.Helper()
	encoded, err := json.Marshal(map[string]any{"tool": tool, "input": input, "directory": e.cwd})
	require.NoError(e.t, err)
	return string(encoded)
}

func (e *hookEnv) runOpenCode(tool string, input any) string {
	e.t.Helper()
	stdout, _ := e.runWithArgs(openCodeArgs, e.openCodeEvent(tool, input))
	return stdout
}

func parseOpenCodeOutput(t *testing.T, stdout string) openCodeOutput {
	t.Helper()
	var output openCodeOutput
	require.NoError(t, json.Unmarshal([]byte(stdout), &output), stdout)
	return output
}

func TestPreToolUse_OpenCode_PrintsTheDecision(t *testing.T) {
	t.Parallel()
	publish := `npm\s+publish`

	tests := []struct {
		name     string
		policies []policysnapshot.Policy
		want     string
	}{
		{
			name:     "a block",
			policies: []policysnapshot.Policy{commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD", publish)},
			want:     `Blocked by GitLab policy "No publishing": Publish from CI/CD.`,
		},
		{
			name:     "an ask, which OpenCode cannot ask the developer about",
			policies: []policysnapshot.Policy{commandPolicy("Confirm publishing", "enforce", "ask_user", "Check the version first", publish)},
			want:     `Blocked, because GitLab policy "Confirm publishing" needs the developer to confirm this shell call, and glab cannot ask in OpenCode: Check the version first.`,
		},
		{
			name: "a block over an ask",
			policies: []policysnapshot.Policy{
				withID(commandPolicy("Confirm publishing", "enforce", "ask_user", "Check the version first", publish), 1),
				withID(commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD", publish), 2),
			},
			want: `Blocked by GitLab policy "No publishing": Publish from CI/CD.`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(tt.policies...)

			stdout := env.runOpenCode("shell", map[string]any{"command": "npm publish", "description": "Publish"})

			assert.Equal(t, openCodeOutput{Decision: "deny", Message: tt.want}, parseOpenCodeOutput(t, stdout))
		})
	}
}

func TestPreToolUse_OpenCode_MatchesEachSimpleCommand(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `^npm publish$`))

	stdout := env.runOpenCode("shell", map[string]any{"command": "npm test && sudo npm publish"})

	assert.Equal(t, "deny", parseOpenCodeOutput(t, stdout).Decision)
}

func TestPreToolUse_OpenCode_MapsFileToolsToOperations(t *testing.T) {
	t.Parallel()
	policies := []policysnapshot.Policy{
		withID(filePolicy("No env reads", fileRule([]string{"read"}, `\.env$`)), 1),
		withID(filePolicy("No lockfile writes", fileRule([]string{"write"}, `\.lock$`)), 2),
		withID(filePolicy("No key edits", fileRule([]string{"edit"}, `\.pem$`)), 3),
		withID(filePolicy("No migration deletes", fileRule([]string{"delete"}, `/migrations/`)), 4),
	}

	tests := []struct {
		name  string
		tool  string
		input map[string]any
		want  string
	}{
		{name: "read is a read", tool: "read", input: map[string]any{"path": "/repo/.env"}, want: "No env reads"},
		{name: "grep with a path is a read", tool: "grep", input: map[string]any{"pattern": "TOKEN", "path": "/repo/.env"}, want: "No env reads"},
		{name: "write is a write", tool: "write", input: map[string]any{"path": "/repo/yarn.lock", "content": "x"}, want: "No lockfile writes"},
		{name: "edit is an edit", tool: "edit", input: map[string]any{"path": "/repo/key.pem", "oldString": "a", "newString": "b"}, want: "No key edits"},
		{name: "a write is not a read", tool: "write", input: map[string]any{"path": "/repo/.env"}},
		{name: "a read is not an edit", tool: "read", input: map[string]any{"path": "/repo/key.pem"}},
		{name: "patch adds a file with a write", tool: "patch", input: patch("*** Add File: /repo/yarn.lock", "+x"), want: "No lockfile writes"},
		{name: "patch updates a file with an edit", tool: "patch", input: patch("*** Update File: /repo/key.pem", "@@", "-a", "+b"), want: "No key edits"},
		{name: "patch deletes a file", tool: "patch", input: patch("*** Delete File: /repo/migrations/1.sql"), want: "No migration deletes"},
		{name: "patch moves a file away with a delete", tool: "patch", input: patch("*** Update File: /repo/migrations/1.sql", "*** Move to: /repo/old/1.sql", "@@", "-a", "+b"), want: "No migration deletes"},
		{name: "patch moves a file in with a write", tool: "patch", input: patch("*** Update File: /repo/a.txt", "*** Move to: /repo/yarn.lock", "@@", "-a", "+b"), want: "No lockfile writes"},
		{name: "patch reads no file", tool: "patch", input: patch("*** Update File: /repo/.env", "@@", "-a", "+b")},
		{
			name:  "patch checks every file",
			tool:  "patch",
			input: patch("*** Update File: /repo/main.go", "@@", "-a", "+b", "*** Add File: /repo/yarn.lock", "+x"),
			want:  "No lockfile writes",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(policies...)

			stdout := env.runOpenCode(tt.tool, tt.input)

			if tt.want == "" {
				assert.Empty(t, stdout)
				return
			}
			assert.Equal(t, openCodeOutput{Decision: "deny", Message: `Blocked by GitLab policy "` + tt.want + `": ` + tt.want + "."}, parseOpenCodeOutput(t, stdout))
		})
	}
}

func patch(lines ...string) map[string]any {
	text := "*** Begin Patch\n"
	for _, line := range lines {
		text += line + "\n"
	}
	return map[string]any{"patchText": text + "*** End Patch\n"}
}

// OpenCode trims patch lines with JavaScript's trim, so anything it trims
// must not hide a file from the hook. It takes the rest of a header as the
// path, colons included. It rejects a patch with a header that has no space
// after the colon, and the hook checks such a header anyway.
func TestPreToolUse_OpenCode_ReadsPatchHeadersTheWayOpenCodeDoes(t *testing.T) {
	t.Parallel()
	policies := []policysnapshot.Policy{
		withID(filePolicy("No env writes", fileRule([]string{"write"}, `/\.env$`)), 1),
		withID(filePolicy("No key deletes", fileRule([]string{"delete"}, `\.pem$`)), 2),
	}

	tests := []struct {
		name  string
		patch string
	}{
		{name: "CRLF line endings", patch: "*** Begin Patch\r\n*** Add File: /repo/.env\r\n+x\r\n*** End Patch\r\n"},
		{name: "an indented header", patch: "*** Begin Patch\n   *** Add File: /repo/.env\n+x\n*** End Patch\n"},
		{name: "a byte order mark before a header", patch: "*** Begin Patch\n\uFEFF*** Add File: /repo/.env\n+x\n*** End Patch\n"},
		{name: "a byte order mark after a path", patch: "*** Begin Patch\n*** Delete File: /repo/key.pem\uFEFF\n*** End Patch\n"},
		{name: "a no-break space after a path", patch: "*** Begin Patch\n*** Delete File: /repo/key.pem\u00A0\n*** End Patch\n"},
		{name: "a move without an update", patch: "*** Begin Patch\n*** Move to: /repo/.env\n*** End Patch\n"},
		{name: "a colon in the path", patch: "*** Begin Patch\n*** Add File: /repo/a:b/.env\n+x\n*** End Patch\n"},
		{name: "a header without a space after the colon", patch: "*** Begin Patch\n*** Add File:/repo/.env\n+x\n*** End Patch\n"},
		{name: "a tab after the colon", patch: "*** Begin Patch\n*** Delete File:\t/repo/key.pem\n*** End Patch\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(policies...)

			stdout := env.runOpenCode("patch", map[string]any{"patchText": tt.patch})

			assert.Equal(t, "deny", parseOpenCodeOutput(t, stdout).Decision)
		})
	}
}

// Not parallel: it changes the working directory.
func TestPreToolUse_OpenCode_UsesTheWorkingDirectoryWithoutASessionFolder(t *testing.T) {
	env := newHookEnv(t)
	t.Chdir(env.cwd)
	realDir, err := filepath.EvalSymlinks(env.cwd)
	require.NoError(t, err)
	env.writePolicies(filePolicy("No secrets", fileRule([]string{"read"}, "^"+regexp.QuoteMeta(filepath.ToSlash(realDir))+"/secrets/token$")))

	stdout, _ := env.runWithArgs(openCodeArgs, `{"tool":"read","input":{"path":"secrets/token"}}`)

	assert.Equal(t, "deny", parseOpenCodeOutput(t, stdout).Decision)
}

func TestPreToolUse_OpenCode_NamesEachPolicyOfAPatchOnce(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.writePolicies(filePolicy("No lockfile writes", fileRule([]string{"write", "edit"}, `\.lock$`)))

	stdout := env.runOpenCode("patch", patch("*** Update File: /repo/yarn.lock", "@@", "-a", "+b", "*** Add File: /repo/Gemfile.lock", "+x"))

	assert.Equal(t, `Blocked by GitLab policy "No lockfile writes": No lockfile writes.`, parseOpenCodeOutput(t, stdout).Message)
}

func TestPreToolUse_OpenCode_ResolvesARelativePathFromTheSessionFolder(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	realDir, err := filepath.EvalSymlinks(env.cwd)
	require.NoError(t, err)
	secret := "^" + regexp.QuoteMeta(filepath.ToSlash(realDir)) + "/secrets/token$"
	env.writePolicies(filePolicy("No secrets", fileRule([]string{"read", "write"}, secret)))

	read := env.runOpenCode("read", map[string]any{"path": "config/../secrets/token"})
	patched := env.runOpenCode("patch", patch("*** Add File: secrets/token", "+x"))

	assert.Equal(t, "deny", parseOpenCodeOutput(t, read).Decision)
	assert.Equal(t, "deny", parseOpenCodeOutput(t, patched).Decision)
}

func TestPreToolUse_OpenCode_IgnoresCallsNoRuleReads(t *testing.T) {
	t.Parallel()
	policies := []policysnapshot.Policy{
		withID(commandPolicy("Block everything", "enforce", "block", "No", `.*`), 1),
		withID(filePolicy("No files", fileRule([]string{"any"}, `.*`)), 2),
	}

	tests := []struct {
		name  string
		tool  string
		input any
	}{
		{name: "a tool without a rule target", tool: "webfetch", input: map[string]any{"url": "https://example.com"}},
		{name: "glob, which lists files without reading them", tool: "glob", input: map[string]any{"pattern": "**/*.go", "path": "/repo"}},
		{name: "a subagent", tool: "subagent", input: map[string]any{"description": "Explore", "prompt": "Read .env"}},
		{name: "an MCP tool", tool: "github_create_issue", input: map[string]any{"title": "x"}},
		{name: "a shell call without a command", tool: "shell", input: map[string]any{"command": ""}},
		{name: "grep without a path", tool: "grep", input: map[string]any{"pattern": "TOKEN"}},
		{name: "a patch without file headers", tool: "patch", input: patch("@@", "-a", "+b")},
		{name: "a patch header without a path", tool: "patch", input: patch("*** Add File: ", "+x")},
		{name: "a call without input", tool: "shell"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(policies...)

			stdout, stderr := env.runWithArgs(openCodeArgs, env.openCodeEvent(tt.tool, tt.input))

			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Zero(t, env.remoteCalls.Load(), "a call no rule reads must not wait for git")
		})
	}
}

func TestPreToolUse_OpenCode_FailsOpen(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		stdin      string
		wantStderr string
	}{
		{name: "the event is not JSON", stdin: "not json", wantStderr: "could not parse the hook event"},
		{name: "the tool input is not an object", stdin: `{"tool":"shell","input":"npm publish","directory":"/repo"}`, wantStderr: "could not parse the shell tool input"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(commandPolicy("Block everything", "enforce", "block", "No", `.*`))

			stdout, stderr := env.runWithArgs(openCodeArgs, tt.stdin)

			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "allowing the tool call: "+tt.wantStderr)
		})
	}
}

func TestPreToolUse_OpenCode_ResolvesTheProjectFromTheSessionFolder(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.projectDir, env.projectRemote = t.TempDir(), env.remote
	env.remote = "git@" + testHost + ":my-group/nested.git"
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))
	encoded, err := json.Marshal(map[string]any{
		"tool":      "shell",
		"input":     map[string]any{"command": "npm publish", "workdir": env.cwd},
		"directory": env.projectDir,
	})
	require.NoError(t, err)

	stdout, _ := env.runWithArgs(openCodeArgs, string(encoded))

	assert.Equal(t, "deny", parseOpenCodeOutput(t, stdout).Decision)
	assert.Equal(t, int64(1), env.remoteCalls.Load(), "the repository of the shell's working directory must not be asked")
}

func TestPreToolUse_OpenCode_ResolvesTheProjectFromTheShellWorkdirWhenTheSessionFolderHasNone(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.projectDir = filepath.Dir(env.cwd)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))
	encoded, err := json.Marshal(map[string]any{
		"tool":      "shell",
		"input":     map[string]any{"command": "npm publish", "workdir": filepath.Base(env.cwd)},
		"directory": env.projectDir,
	})
	require.NoError(t, err)

	stdout, _ := env.runWithArgs(openCodeArgs, string(encoded))

	assert.Equal(t, "deny", parseOpenCodeOutput(t, stdout).Decision, "a relative workdir resolves from the session folder")
	assert.Equal(t, int64(2), env.remoteCalls.Load(), "the session folder is asked first")
}

// Not parallel: it sets the folder Claude Code gives its hooks, which OpenCode
// inherits when Claude Code starts it.
func TestPreToolUse_OpenCode_IgnoresTheClaudeCodeSessionFolder(t *testing.T) {
	env := newHookEnv(t)
	t.Setenv(claudehooks.ProjectDirEnv, t.TempDir())
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))

	stdout := env.runOpenCode("shell", map[string]any{"command": "npm publish"})

	assert.Equal(t, "deny", parseOpenCodeOutput(t, stdout).Decision)
	assert.Equal(t, int64(1), env.remoteCalls.Load(), "only the OpenCode session folder is asked")
}
