//go:build !integration

package pretooluse

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policydecisions"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
)

// spoolCap is the size from which policydecisions stops writing to a spool.
const spoolCap = 1 << 20

func (e *hookEnv) spoolPath() string {
	return filepath.Join(gaig.StateDir(), "policy-decisions", e.session+".jsonl")
}

func (e *hookEnv) records() []policydecisions.Record {
	e.t.Helper()
	claimed, err := policydecisions.Claim(gaig.StateDir(), e.session)
	require.NoError(e.t, err)
	return claimed.Records
}

// withoutIDAndTime returns records without the fields that differ on each
// run, after checking them.
func withoutIDAndTime(t *testing.T, records []policydecisions.Record, before time.Time) []policydecisions.Record {
	t.Helper()
	stripped := make([]policydecisions.Record, 0, len(records))
	for _, r := range records {
		require.NoError(t, uuid.Validate(r.EventID))
		assert.Equal(t, time.UTC, r.Time.Location())
		assert.False(t, r.Time.Before(before.Truncate(time.Second)), "the record is timed when the hook ran")
		r.EventID, r.Time = "", time.Time{}
		stripped = append(stripped, r)
	}
	return stripped
}

func withVersion(policy policysnapshot.Policy, id uint64, version int) policysnapshot.Policy {
	policy.ID, policy.Version = id, version
	return policy
}

func TestPreToolUse_RecordsEachMatch(t *testing.T) {
	t.Parallel()
	publish := `npm\s+publish`
	asking := policysnapshot.Policy{
		ID: 22, Version: 1, Name: "Confirm npm", Mode: "enforce", Action: "ask_user",
		Rules: []policysnapshot.Rule{
			{RuleIndex: 0, Target: "command", BlockedPatterns: []string{`^yarn\b`}},
			{RuleIndex: 1, Target: "command", BlockedPatterns: []string{`^npm\b`}},
		},
	}
	bashRecord := func(policyID uint64, version int, name, mode, action, decision string, ruleIndex int) policydecisions.Record {
		return policydecisions.Record{
			ToolUseID: "toolu_01", ToolName: "Bash", Target: "command",
			PolicyID: policyID, PolicyVersion: version, PolicyName: name, Mode: mode, Action: action, Decision: decision, RuleIndex: ruleIndex,
			Input: "npm publish",
		}
	}

	tests := []struct {
		name       string
		policies   []policysnapshot.Policy
		event      func(e *hookEnv) string
		wantOutput bool
		want       []policydecisions.Record
	}{
		{
			name:       "a deny, and the ask that also matched",
			policies:   []policysnapshot.Policy{withVersion(commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD.", publish), 21, 3), asking},
			wantOutput: true,
			want: []policydecisions.Record{
				bashRecord(21, 3, "No publishing", "enforce", "block", "deny", 0),
				bashRecord(22, 1, "Confirm npm", "enforce", "ask_user", "ask", 1),
			},
		},
		{
			name:       "an ask",
			policies:   []policysnapshot.Policy{withVersion(commandPolicy("Confirm publishing", "enforce", "ask_user", "", publish), 23, 1)},
			wantOutput: true,
			want:       []policydecisions.Record{bashRecord(23, 1, "Confirm publishing", "enforce", "ask_user", "ask", 0)},
		},
		{
			name:     "a PowerShell command",
			policies: []policysnapshot.Policy{withVersion(commandPolicy("No publishing", "enforce", "block", "No", publish), 24, 1)},
			event: func(e *hookEnv) string {
				return e.event("PowerShell", map[string]any{"command": "npm publish"})
			},
			wantOutput: true,
			want: []policydecisions.Record{{
				ToolUseID: "toolu_01", ToolName: "PowerShell", Target: "command",
				PolicyID: 24, PolicyVersion: 1, PolicyName: "No publishing", Mode: "enforce", Action: "block", Decision: "deny",
				Input: "npm publish",
			}},
		},
		{
			name:       "a file read",
			policies:   []policysnapshot.Policy{filePolicy("No env reads", fileRule([]string{"read"}, `(^|/)\.env$`))},
			event:      func(e *hookEnv) string { return e.event("Read", map[string]any{"file_path": ".env"}) },
			wantOutput: true,
			want: []policydecisions.Record{{
				ToolUseID: "toolu_01", ToolName: "Read", Target: "file", FileOperation: "read",
				PolicyID: 13, PolicyVersion: 1, PolicyName: "No env reads", Mode: "enforce", Action: "block", Decision: "deny",
				Input: ".env",
			}},
		},
		{
			name: "an MCP call, without its input",
			policies: []policysnapshot.Policy{{
				ID: 14, Version: 2, Name: "No dropped tables", Mode: "enforce", Action: "block",
				Rules: []policysnapshot.Rule{{Target: "mcp", ServerPatterns: []string{"^postgres$"}, InputPatterns: []string{`(?i)drop\s+table`}}},
			}},
			event: func(e *hookEnv) string {
				return e.event("mcp__postgres__query", map[string]any{"sql": "DROP TABLE users;"})
			},
			wantOutput: true,
			want: []policydecisions.Record{{
				ToolUseID: "toolu_01", ToolName: "mcp__postgres__query", Target: "mcp", MCPServer: "postgres", MCPTool: "query",
				PolicyID: 14, PolicyVersion: 2, PolicyName: "No dropped tables", Mode: "enforce", Action: "block", Decision: "deny",
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(tt.policies...)
			event := env.bash("npm publish")
			if tt.event != nil {
				event = tt.event(env)
			}
			before := time.Now()

			stdout, stderr := env.run(event)

			assert.Equal(t, tt.wantOutput, stdout != "", stdout)
			assert.Empty(t, stderr)
			want := slices.Clone(tt.want)
			for i := range want {
				want[i].Host, want[i].PathWithNamespace = testHost, env.project
			}
			assert.Equal(t, want, withoutIDAndTime(t, env.records(), before), "each record names the project whose snapshot matched")
		})
	}
}

func TestPreToolUse_RecordsNothingWithoutAMatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(e *hookEnv)
	}{
		{name: "no policy matches", setup: func(e *hookEnv) {
			e.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))
		}},
		{name: "no snapshot", setup: func(*hookEnv) {}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			tt.setup(env)

			stdout, _ := env.run(env.bash("npm install"))

			assert.Empty(t, stdout)
			assert.NoFileExists(t, env.spoolPath())
		})
	}
}

func TestPreToolUse_RedactsAndShortensTheRecordedInput(t *testing.T) {
	t.Parallel()
	token := "glpat-" + strings.Repeat("a1B2", 5)

	tests := []struct {
		name          string
		command       string
		wantInput     string
		wantTruncated bool
	}{
		{
			name:      "a secret is redacted",
			command:   `npm publish --registry https://gitlab.com -H "PRIVATE-TOKEN: ` + token + `"`,
			wantInput: `npm publish --registry https://gitlab.com -H "PRIVATE-TOKEN: [REDACTED:gitlab_token]"`,
		},
		{
			name:          "a long command is cut at 1 KB",
			command:       "npm publish " + strings.Repeat("x", 2000),
			wantInput:     "npm publish " + strings.Repeat("x", 1024-len("npm publish ")),
			wantTruncated: true,
		},
		{
			name:          "the cut does not split a character",
			command:       "npm publish x" + strings.Repeat("é", 1000),
			wantInput:     "npm publish x" + strings.Repeat("é", (1024-len("npm publish x"))/2),
			wantTruncated: true,
		},
		{
			name:          "a command of a megabyte is redacted and cut",
			command:       "npm publish -H " + token + " " + strings.Repeat("x", 1<<20),
			wantInput:     ("npm publish -H [REDACTED:gitlab_token] " + strings.Repeat("x", 1024))[:1024],
			wantTruncated: true,
		},
		{
			name:          "a secret across the cut is redacted before it",
			command:       "npm publish " + strings.Repeat("x", 1005) + " " + token,
			wantInput:     ("npm publish " + strings.Repeat("x", 1005) + " [REDACTED:gitlab_token]")[:1024],
			wantTruncated: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))

			env.run(env.bash(tt.command))

			records := env.records()
			require.Len(t, records, 1)
			assert.Equal(t, tt.wantInput, records[0].Input)
			assert.Equal(t, tt.wantTruncated, records[0].InputTruncated)
			assert.True(t, utf8.ValidString(records[0].Input))
			assert.NotContains(t, records[0].Input, "glpat-")
		})
	}
}

func TestPreToolUse_PrintsTheDecisionWhenItCannotRecord(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(e *hookEnv)
		check func(t *testing.T, e *hookEnv)
	}{
		{
			name: "the spool is full",
			setup: func(e *hookEnv) {
				require.NoError(e.t, os.MkdirAll(filepath.Dir(e.spoolPath()), 0o700))
				require.NoError(e.t, os.WriteFile(e.spoolPath(), []byte(strings.Repeat("x", spoolCap-1)+"\n"), 0o600))
			},
			check: func(t *testing.T, e *hookEnv) {
				t.Helper()
				info, err := os.Stat(e.spoolPath())
				require.NoError(t, err)
				assert.Equal(t, int64(spoolCap), info.Size(), "a full spool is not written to")
			},
		},
		{
			name: "the spool cannot be written",
			setup: func(e *hookEnv) {
				require.NoError(e.t, os.MkdirAll(e.spoolPath(), 0o700))
			},
			check: func(t *testing.T, e *hookEnv) {
				t.Helper()
				assert.DirExists(t, e.spoolPath())
			},
		},
		{
			name:  "the session ID is not a file name",
			setup: func(e *hookEnv) { e.session = "../../escape" },
			check: func(t *testing.T, e *hookEnv) {
				t.Helper()
				assert.NoFileExists(t, e.spoolPath())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := newHookEnv(t)
			env.writePolicies(commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD.", `npm\s+publish`))
			tt.setup(env)

			stdout, stderr := env.run(env.bash("npm publish"))

			output := parseOutput(t, stdout)
			require.NotNil(t, output.HookSpecificOutput)
			assert.Equal(t, "deny", output.HookSpecificOutput.PermissionDecision)
			assert.Empty(t, stderr)
			tt.check(t, env)
		})
	}
}

func TestPreToolUse_GivesEachMatchAStableEventID(t *testing.T) {
	t.Parallel()
	env := newHookEnv(t)
	env.writePolicies(
		withVersion(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`), 31, 1),
		withVersion(commandPolicy("Confirm npm", "enforce", "ask_user", "", `^npm\b`), 32, 1),
	)
	first := env.bash("npm publish")
	another := strings.Replace(first, `"toolu_01"`, `"toolu_02"`, 1)
	withoutToolUseID := strings.Replace(first, `"toolu_01"`, `""`, 1)

	for _, event := range []string{first, first, another, withoutToolUseID, withoutToolUseID} {
		env.run(event)
	}

	records := env.records()
	require.Len(t, records, 10)
	assert.Equal(t, records[0].EventID, records[2].EventID, "the same match of the same call is posted once")
	assert.Equal(t, records[1].EventID, records[3].EventID)
	assert.NotEqual(t, records[0].EventID, records[1].EventID, "each policy that matched is its own event")
	assert.NotEqual(t, records[0].EventID, records[4].EventID, "each call is its own event")
	assert.NotEqual(t, records[6].EventID, records[8].EventID, "calls without a tool use ID are told apart")
}

// Not parallel: it sets the session's folder in the environment.
func TestPreToolUse_RecordsTheProjectOfTheSessionFolder(t *testing.T) {
	env := newHookEnv(t)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))
	env.projectDir, env.projectRemote = t.TempDir(), env.remote
	t.Setenv(claudehooks.ProjectDirEnv, env.projectDir)
	env.remote = "git@" + testHost + ":other-group/other-project.git"

	stdout, _ := env.run(env.bash("npm publish"))

	assert.NotEmpty(t, stdout)
	records := env.records()
	require.Len(t, records, 1)
	assert.Equal(t, testHost, records[0].Host)
	assert.Equal(t, env.project, records[0].PathWithNamespace, "the match goes to the project whose snapshot matched, not that of cwd")
}

// Not parallel: it points the configuration directory, which every test
// shares, at an empty folder.
func TestPreToolUse_RecordsNoOpenCodeMatch(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	env := newHookEnv(t)
	env.writePolicies(commandPolicy("No publishing", "enforce", "block", "No", `npm\s+publish`))

	stdout := env.runOpenCode("shell", map[string]any{"command": "npm publish"})

	assert.Equal(t, "deny", parseOpenCodeOutput(t, stdout).Decision)
	assert.NoDirExists(t, filepath.Dir(env.spoolPath()))
}
