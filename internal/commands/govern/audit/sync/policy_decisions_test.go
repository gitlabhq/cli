//go:build !integration

package sync

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/fallbacksync"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policydecisions"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/syncstate"
)

func policyRecord(sessionID, toolUseID string, at time.Time) policydecisions.Record {
	return policydecisions.Record{
		EventID:   gaig.DeterministicUUID("policy-match:" + sessionID + ":" + toolUseID + ":21:3"),
		Time:      at,
		ToolUseID: toolUseID,
		ToolName:  "Bash",
		Target:    "command",
		PolicyID:  21, PolicyVersion: 3, PolicyName: "No publishing",
		Mode: "enforce", Action: "block", Decision: "deny",
		Input: "npm publish",
	}
}

func spoolDecisions(t *testing.T, sessionID string, records ...policydecisions.Record) {
	t.Helper()
	require.NoError(t, policydecisions.Append(gaig.StateDir(), sessionID, records))
}

func policyEventsIn(events []auditEventRequest) []auditEventRequest {
	var matched []auditEventRequest
	for _, e := range events {
		if e.EventName == eventPolicyMatched {
			matched = append(matched, e)
		}
	}
	return matched
}

func TestPolicyDecisionEvents(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := now.Add(-time.Minute)

	tests := []struct {
		name   string
		record policydecisions.Record
		want   map[string]any
	}{
		{
			name:   "a blocked command",
			record: policyRecord("sess-1", "toolu_1", at),
			want: map[string]any{
				"policy_id": uint64(21), "policy_version": 3, "policy_name": "No publishing",
				"policy_mode": "enforce", "policy_action": "block", "policy_decision": "deny", "rule_index": 0,
				"tool_name": "Bash", "tool_call_id": "toolu_1", "target": "command", "input": "npm publish",
				"agent_name": "claude-code",
			},
		},
		{
			name: "a blocked file read, with its path cut",
			record: policydecisions.Record{
				EventID: gaig.DeterministicUUID("file"), Time: at, ToolUseID: "toolu_2", ToolName: "Read",
				Target: "file", FileOperation: "read", PolicyID: 22, PolicyVersion: 1, PolicyName: "No env reads",
				Mode: "enforce", Action: "block", Decision: "deny", RuleIndex: 2, Input: "/home/dev/.env", InputTruncated: true,
			},
			want: map[string]any{
				"policy_id": uint64(22), "policy_version": 1, "policy_name": "No env reads",
				"policy_mode": "enforce", "policy_action": "block", "policy_decision": "deny", "rule_index": 2,
				"tool_name": "Read", "tool_call_id": "toolu_2", "target": "file", "file_operation": "read",
				"input": "/home/dev/.env", "input_truncated": true, "agent_name": "claude-code",
			},
		},
		{
			name: "an MCP call without a tool use ID",
			record: policydecisions.Record{
				EventID: gaig.DeterministicUUID("mcp"), Time: at, ToolName: "mcp__postgres__query",
				Target: "mcp", MCPServer: "postgres", MCPTool: "query", PolicyID: 23, PolicyVersion: 4, PolicyName: "Ask before queries",
				Mode: "enforce", Action: "ask_user", Decision: "ask",
			},
			want: map[string]any{
				"policy_id": uint64(23), "policy_version": 4, "policy_name": "Ask before queries",
				"policy_mode": "enforce", "policy_action": "ask_user", "policy_decision": "ask", "rule_index": 0,
				"tool_name": "mcp__postgres__query", "target": "mcp", "mcp_server": "postgres", "mcp_tool": "query",
				"agent_name": "claude-code",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			events := policyDecisionEvents("claude-code", []policydecisions.Record{tt.record}, now)

			require.Len(t, events, 1)
			assert.Equal(t, "ai_tool_call_policy_matched", events[0].EventName)
			assert.Equal(t, tt.record.EventID, events[0].CloudEventID)
			assert.Equal(t, at.UTC().Format(time.RFC3339), events[0].OccurredAt)
			assert.Equal(t, tt.want, events[0].Details)
		})
	}
}

// The hook redacts the input before it spools it, but a record from an older
// or another writer may not be.
func TestPolicyDecisionEvents_RedactsTheInput(t *testing.T) {
	t.Parallel()
	token := fake("gldt-", 24)
	record := policyRecord("sess-1", "toolu_1", time.Now())
	record.Input = "git clone https://deploy:" + token + "@gitlab.example.com/my-group/my-project.git"

	events := policyDecisionEvents("claude-code", []policydecisions.Record{record}, time.Now())

	require.Len(t, events, 1)
	input, ok := events[0].Details["input"].(string)
	require.True(t, ok)
	assert.NotContains(t, input, token)
	assert.Contains(t, input, "git clone https://deploy:")
}

func TestPolicyDecisionEvents_SkipsWhatGitLabWouldReject(t *testing.T) {
	t.Parallel()
	now := time.Now()
	invalidID := policyRecord("sess-1", "toolu_1", now)
	invalidID.EventID = "not-a-uuid"
	tooOld := policyRecord("sess-1", "toolu_2", now.Add(-gaig.MaxEventAge-time.Hour))
	kept := policyRecord("sess-1", "toolu_3", now)

	events := policyDecisionEvents("claude-code", []policydecisions.Record{invalidID, tooOld, kept}, now)

	require.Len(t, events, 1)
	assert.Equal(t, kept.EventID, events[0].CloudEventID)
}

func TestPolicyDecisionEvents_EmptiesAnInputTooLargeForGitLab(t *testing.T) {
	t.Parallel()
	now := time.Now()
	record := policyRecord("sess-1", "toolu_1", now)
	record.Input = strings.Repeat("<", maxDetailsBytes)

	events := policyDecisionEvents("claude-code", []policydecisions.Record{record}, now)

	require.Len(t, events, 1)
	assert.Empty(t, events[0].Details["input"])
	assert.Equal(t, true, events[0].Details["input_truncated"])
	assert.LessOrEqual(t, encodedLen(events[0].Details), maxDetailsBytes)
}

func TestSyncAll_UploadsPolicyDecisions(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	first, second := policyRecord("sess-1", "toolu_1", time.Now()), policyRecord("sess-1", "toolu_2", time.Now())
	spoolDecisions(t, "sess-1", first)
	spoolDecisions(t, "sess-1", second)

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{"ai_tool_invoked", "ai_tool_call_policy_matched", "ai_tool_call_policy_matched"}, eventNames(env.fake.events))
	posted := policyEventsIn(env.fake.events)
	require.Len(t, posted, 2)
	assert.Equal(t, first.EventID, posted[0].CloudEventID)
	assert.Equal(t, second.EventID, posted[1].CloudEventID)
	assert.Equal(t, "No publishing", posted[0].Details["policy_name"])
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "uploaded decisions are removed")
	assert.Equal(t, 3, readStatus(t).EventsPosted)
}

func TestSyncAll_UploadsPolicyDecisionsWithoutNewTranscriptEntries(t *testing.T) {
	env := newSyncAllEnv(t, true)
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, syncstate.WritePosition("sess-1", info.Size()))
	record := policyRecord("sess-1", "toolu_2", time.Now())
	spoolDecisions(t, "sess-1", record)

	_, err = env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{"sess-1"}, env.fake.sessionsCreated)
	require.Len(t, env.fake.events, 1)
	assert.Equal(t, record.EventID, env.fake.events[0].CloudEventID)
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
}

func TestSyncAll_CompletesReopenedSessionOnGitLabOnceItPostsOnlyPolicyDecisions(t *testing.T) {
	env := newSyncAllEnv(t, true)
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	_, err := env.exec("--all")
	require.NoError(t, err)
	require.NoError(t, markSessionCompleted("sess-1", time.Now().Add(-2*time.Hour)))
	touched := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(path, touched, touched))
	_, err = env.exec("--all")
	require.NoError(t, err)

	spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_2", time.Now()))
	_, err = env.exec("--all")
	require.NoError(t, err)
	meta, err := readSessionMeta("sess-1")
	require.NoError(t, err)
	assert.False(t, meta.Reopened, "the session posted a policy decision since it was reopened")

	idle := time.Now().Add(-idleCompleteAfter - time.Hour)
	require.NoError(t, os.Chtimes(path, idle, idle))
	_, err = env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, 2, env.fake.eventsPosted)
	assert.Equal(t, 1, env.fake.completed, "the GitLab session is completed, not only the local record")
}

func TestSyncAll_KeepsPolicyDecisionsWhenTheUploadFails(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.policyStatus = http.StatusForbidden
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	record := policyRecord("sess-1", "toolu_1", time.Now())
	spoolDecisions(t, "sess-1", record)

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{"ai_tool_invoked"}, eventNames(env.fake.events))
	assertCursorAtEnd(t, path)
	assert.True(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "the next sync retries the decisions")

	env.fake.policyStatus = 0
	_, err = env.exec("--all")
	require.NoError(t, err)

	posted := policyEventsIn(env.fake.events)
	require.Len(t, posted, 1)
	assert.Equal(t, record.EventID, posted[0].CloudEventID)
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
}

// A part with no new transcript entries posts nothing before its decisions,
// so the decisions are the first to find that GitLab no longer has the
// session.
func TestSyncAll_CreatesTheSessionAgainForPolicyDecisionsWhenGitLabNoLongerHasIt(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	_, err := env.exec("--all")
	require.NoError(t, err)
	env.fake.deleteSession(99)
	record := policyRecord("sess-1", "toolu_2", time.Now())
	spoolDecisions(t, "sess-1", record)

	_, err = env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{"sess-1", "sess-1"}, env.fake.sessionsCreated)
	posted := policyEventsIn(env.fake.events)
	require.Len(t, posted, 1)
	assert.Equal(t, record.EventID, posted[0].CloudEventID)
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))

	spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_3", time.Now()))
	_, err = env.exec("--all")
	require.NoError(t, err)
	assert.Len(t, env.fake.sessionsCreated, 2, "the next sync posts to the session created again")
	assert.Len(t, policyEventsIn(env.fake.events), 2)
}

// Without the fallback sync, the SessionEnd hook completes the session even
// while policy decisions wait, but not while a part it could not create again
// is still open on GitLab.
func TestRunSync_KeepsThePolicyDecisionsAndTheSessionOpenWhenItCannotCreateTheSessionAgain(t *testing.T) {
	env := newSyncAllEnv(t, true)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-1")
	writeHookTranscript(t, "toolu_1")
	_, err := env.exec("-R " + testHost + "/my-group/my-project --silent")
	require.NoError(t, err)
	env.fake.deleteSession(99)
	env.fake.sessionStatus = http.StatusInternalServerError
	spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_2", time.Now()))

	_, err = env.exec("-R " + testHost + "/my-group/my-project --silent --complete")
	require.NoError(t, err)

	assert.Empty(t, policyEventsIn(env.fake.events))
	assert.True(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
	assert.Zero(t, env.fake.completed)
	meta, err := readSessionMeta("sess-1")
	require.NoError(t, err)
	assert.Nil(t, meta.CompletedAt, "a later sync still has a part to complete")
}

// Streaming and the audit log keep both copies of an event posted twice.
func TestSyncAll_KeepsOnlyThePolicyDecisionsGitLabDidNotAcceptWhenTheUploadFails(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	records := make([]policydecisions.Record, maxEventsPerRequest+1)
	for i := range records {
		records[i] = policyRecord("sess-1", fmt.Sprintf("toolu_%d", i+2), time.Now())
	}
	spoolDecisions(t, "sess-1", records...)
	policyRequests := 0
	env.fake.whilePosting = func(events []auditEventRequest) {
		if len(policyEventsIn(events)) == 0 {
			return
		}
		policyRequests++
		if policyRequests == 2 {
			env.fake.policyStatus = http.StatusForbidden
		}
	}

	_, err := env.exec("--all")
	require.NoError(t, err)
	accepted := len(policyEventsIn(env.fake.events))
	require.Positive(t, accepted)
	require.Less(t, accepted, len(records), "the second batch fails")

	env.fake.policyStatus, env.fake.whilePosting = 0, nil
	_, err = env.exec("--all")
	require.NoError(t, err)

	posted := map[string]int{}
	for _, e := range policyEventsIn(env.fake.events) {
		posted[e.CloudEventID]++
	}
	assert.Len(t, posted, len(records))
	for id, n := range posted {
		assert.Equal(t, 1, n, "event %s is posted once", id)
	}
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
}

func TestSyncAll_PolicyDecisionsGitLabRejectsDoNotStopTheTranscript(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		wantKept bool
	}{
		{name: "a bad request is not retried", status: http.StatusBadRequest},
		{name: "an unprocessable request is not retried", status: http.StatusUnprocessableEntity},
		{name: "a server error is retried", status: http.StatusInternalServerError, wantKept: true},
		{name: "a rate limit is retried", status: http.StatusTooManyRequests, wantKept: true},
		{name: "a refused token is retried", status: http.StatusForbidden, wantKept: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncAllEnv(t, true)
			env.fake.policyStatus = tt.status
			path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
			spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_1", time.Now()))

			_, err := env.exec("--all")
			require.NoError(t, err)

			assert.Equal(t, []string{"ai_tool_invoked"}, eventNames(env.fake.events))
			assertCursorAtEnd(t, path)
			assert.Equal(t, tt.wantKept, policydecisions.Pending(gaig.StateDir(), "sess-1"))
			status := readStatus(t)
			assert.Empty(t, status.Errors, "a failed decision upload does not fail the session")
			assert.Equal(t, 1, status.EventsPosted)
		})
	}
}

// The search for the refused event first posts the first and the last
// event of the batch on their own, and does not post again the one GitLab
// accepted.
func TestSyncAll_DropsOnlyThePolicyDecisionGitLabRefuses(t *testing.T) {
	tests := []struct {
		name    string
		refused int
	}{
		{name: "GitLab accepts the first event of the batch", refused: 5},
		{name: "GitLab accepts the last event of the batch", refused: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncAllEnv(t, true)
			env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
			records := make([]policydecisions.Record, 0, 300)
			for i := range 300 {
				records = append(records, policyRecord("sess-1", fmt.Sprintf("toolu_%d", i), time.Now()))
			}
			spoolDecisions(t, "sess-1", records...)
			env.fake.refusedEvents = map[string]struct{}{records[tt.refused].EventID: {}}
			require.Greater(t, len(auditEventBatches(policyDecisionEvents("claude-code", records, time.Now()))), 1, "the decisions take more than one batch")

			_, err := env.exec("--all")
			require.NoError(t, err)

			posted := map[string]int{}
			for _, e := range policyEventsIn(env.fake.events) {
				posted[e.CloudEventID]++
			}
			assert.Len(t, posted, len(records)-1)
			assert.NotContains(t, posted, records[tt.refused].EventID)
			assert.Contains(t, posted, records[len(records)-1].EventID, "the batches after the refused event are posted")
			for id, n := range posted {
				assert.Equal(t, 1, n, "event %s is posted once", id)
			}
			assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
			assert.Empty(t, readStatus(t).Errors)
		})
	}
}

// GitLab accepts the first half of a request over its JSON limits and
// refuses the second, so the search must not post the first half again.
func TestSyncAll_PostsThePolicyDecisionsOfAnAcceptedHalfOnce(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	records := make([]policydecisions.Record, 0, 4)
	for i := range 4 {
		records = append(records, policyRecord("sess-1", fmt.Sprintf("toolu_decision_%d", i), time.Now()))
	}
	spoolDecisions(t, "sess-1", records...)
	env.fake.whilePosting = func(events []auditEventRequest) {
		env.fake.refusedEvents, env.fake.maxElements = nil, 0
		switch n := len(policyEventsIn(events)); {
		case n > 2:
			env.fake.maxElements = 1
		case n > 0:
			env.fake.refusedEvents = map[string]struct{}{records[3].EventID: {}}
		}
	}

	_, err := env.exec("--all")
	require.NoError(t, err)

	posted := map[string]int{}
	for _, e := range policyEventsIn(env.fake.events) {
		posted[e.CloudEventID]++
	}
	assert.Len(t, posted, len(records)-1)
	assert.NotContains(t, posted, records[3].EventID)
	for id, n := range posted {
		assert.Equal(t, 1, n, "event %s is posted once", id)
	}
	assert.NotZero(t, env.fake.auditRejections, "GitLab splits the request")
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
}

// installFallbackSync writes the files of the fallback sync job, which a hook
// checks for.
func installFallbackSync(t *testing.T, home string) {
	t.Helper()
	if !fallbacksync.Supported(runtime.GOOS) {
		t.Skip("the fallback sync is not supported on " + runtime.GOOS)
	}
	units, err := fallbacksync.Units(runtime.GOOS, home, fallbacksync.Job{GlabPath: "/usr/local/bin/glab"})
	require.NoError(t, err)
	for _, unit := range units {
		require.NoError(t, os.MkdirAll(filepath.Dir(unit.Path), 0o755))
		require.NoError(t, os.WriteFile(unit.Path, []byte(unit.Content), 0o644))
	}
}

func TestRunSync_CompletesTheSessionWithoutTheFallbackSync(t *testing.T) {
	env := newSyncAllEnv(t, true)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-1")
	writeHookTranscript(t, "toolu_1")
	spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_1", time.Now()))
	env.fake.policyStatus = http.StatusBadGateway

	_, err := env.exec("-R " + testHost + "/my-group/my-project --silent --complete")
	require.NoError(t, err)

	assert.Equal(t, 1, env.fake.completed, "nothing else would complete the session")
	assert.True(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "the decisions go with the session's local state")
}

func TestSyncAll_GivesUpOnPolicyDecisionsGitLabRefusesWhole(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.policyStatus = http.StatusBadRequest
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	records := make([]policydecisions.Record, 0, 300)
	for i := range 300 {
		records = append(records, policyRecord("sess-1", fmt.Sprintf("toolu_%d", i), time.Now()))
	}
	spoolDecisions(t, "sess-1", records...)
	batches := len(auditEventBatches(policyDecisionEvents("claude-code", records, time.Now())))
	require.Greater(t, batches, 1)

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Empty(t, policyEventsIn(env.fake.events))
	assert.LessOrEqual(t, env.fake.auditRequests, 1+3*batches, "each refused batch costs its request and two single events")
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
	assert.Empty(t, readStatus(t).Errors)
}

func TestSyncAll_CountsThePolicyDecisionsGitLabAcceptedBeforeAFailure(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	records := make([]policydecisions.Record, 0, 300)
	for i := range 300 {
		records = append(records, policyRecord("sess-1", fmt.Sprintf("toolu_%d", i), time.Now()))
	}
	spoolDecisions(t, "sess-1", records...)
	decisionRequests := 0
	env.fake.whilePosting = func(events []auditEventRequest) {
		if len(policyEventsIn(events)) > 0 {
			decisionRequests++
			if decisionRequests == 2 {
				env.fake.policyStatus = http.StatusServiceUnavailable
			}
		}
	}

	_, err := env.exec("--all")
	require.NoError(t, err)

	accepted := len(policyEventsIn(env.fake.events))
	require.Positive(t, accepted, "the first batch is posted")
	assert.Equal(t, 1+accepted, readStatus(t).EventsPosted, "the transcript entry and the first batch, which the next sync does not post again")
	assert.Len(t, pendingToolUses(t), len(records)-accepted, "only the decisions GitLab did not accept are kept")
}

// GitLab can accept some of a batch's decisions on their own before a
// failure that can pass ends the post of the batch.
func TestSyncAll_CountsThePolicyDecisionsGitLabAcceptedApartBeforeAFailure(t *testing.T) {
	tests := []struct {
		name  string
		setup func(env *syncAllEnv, records []policydecisions.Record)
	}{
		{
			name: "half of a request over GitLab's limits",
			setup: func(env *syncAllEnv, records []policydecisions.Record) {
				env.fake.tooLargeToolCall = records[3].ToolUseID
			},
		},
		{
			name: "first event of a refused request",
			setup: func(env *syncAllEnv, records []policydecisions.Record) {
				env.fake.refusedEvents = map[string]struct{}{records[2].EventID: {}}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncAllEnv(t, true)
			env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
			records := make([]policydecisions.Record, 0, 4)
			for i := range 4 {
				records = append(records, policyRecord("sess-1", fmt.Sprintf("toolu_decision_%d", i), time.Now()))
			}
			spoolDecisions(t, "sess-1", records...)
			tt.setup(env, records)
			decisionRequests := 0
			env.fake.whilePosting = func(events []auditEventRequest) {
				if len(policyEventsIn(events)) > 0 {
					decisionRequests++
					if decisionRequests == 3 {
						env.fake.policyStatus = http.StatusServiceUnavailable
					}
				}
			}

			_, err := env.exec("--all")
			require.NoError(t, err)

			accepted := len(policyEventsIn(env.fake.events))
			require.Positive(t, accepted)
			assert.Equal(t, 1+accepted, readStatus(t).EventsPosted, "the transcript entry and the decisions GitLab accepted")
			assert.Len(t, pendingToolUses(t), len(records)-accepted, "only the decisions GitLab did not accept are kept")
		})
	}
}

func TestRunSync_CompletesTheSessionOnceItsPolicyDecisionsArePosted(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "a rate limit", status: http.StatusTooManyRequests},
		{name: "a bad gateway", status: http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncAllEnv(t, true)
			installFallbackSync(t, env.home)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-1")
			writeHookTranscript(t, "toolu_1")
			record := policyRecord("sess-1", "toolu_1", time.Now())
			spoolDecisions(t, "sess-1", record)
			env.fake.policyStatus = tt.status

			_, err := env.exec("-R " + testHost + "/my-group/my-project --silent --complete")
			require.NoError(t, err)

			assert.Zero(t, env.fake.completed, "the session stays open while its decisions are kept")
			assert.True(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
			meta, err := readSessionMeta("sess-1")
			require.NoError(t, err)
			require.Nil(t, meta.CompletedAt)

			env.fake.policyStatus = 0
			idle := time.Now().Add(-idleCompleteAfter - time.Hour)
			require.NoError(t, os.Chtimes(meta.Transcript, idle, idle))
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			_, err = env.exec("--all")
			require.NoError(t, err)

			posted := policyEventsIn(env.fake.events)
			require.Len(t, posted, 1)
			assert.Equal(t, record.EventID, posted[0].CloudEventID)
			assert.Equal(t, 1, env.fake.completed)
			assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
		})
	}
}

func TestPermanentRejection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "bad request", err: &gitlab.ErrorResponse{StatusCode: http.StatusBadRequest}, want: true},
		{name: "governance off", err: &gitlab.ErrorResponse{StatusCode: http.StatusNotFound, Message: "404 AI agent governance is not enabled"}, want: true},
		{name: "session not found", err: &gitlab.ErrorResponse{StatusCode: http.StatusNotFound, Message: "404 Session Not Found"}},
		{name: "unprocessable", err: &gitlab.ErrorResponse{StatusCode: http.StatusUnprocessableEntity}, want: true},
		{name: "unauthorized", err: &gitlab.ErrorResponse{StatusCode: http.StatusUnauthorized}},
		{name: "forbidden", err: &gitlab.ErrorResponse{StatusCode: http.StatusForbidden}},
		{name: "timeout", err: &gitlab.ErrorResponse{StatusCode: http.StatusRequestTimeout}},
		{name: "rate limit", err: &gitlab.ErrorResponse{StatusCode: http.StatusTooManyRequests}},
		{name: "too large", err: &gitlab.ErrorResponse{StatusCode: http.StatusBadRequest, Message: "Too many total parameters"}},
		{name: "server error", err: &gitlab.ErrorResponse{StatusCode: http.StatusBadGateway}},
		{name: "network error", err: errors.New("connection refused")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, permanentRejection(tt.err))
		})
	}
}

func TestSyncAll_KeepsPolicyDecisionsRecordedDuringTheUpload(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_1", time.Now()))
	during := policyRecord("sess-1", "toolu_2", time.Now())
	env.fake.whilePosting = func(events []auditEventRequest) {
		if len(policyEventsIn(events)) > 0 {
			spoolDecisions(t, "sess-1", during)
			env.fake.whilePosting = nil
		}
	}

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Len(t, policyEventsIn(env.fake.events), 1)
	claimed, err := policydecisions.Claim(gaig.StateDir(), "sess-1")
	require.NoError(t, err)
	require.Len(t, claimed.Records, 1)
	assert.Equal(t, during.EventID, claimed.Records[0].EventID)
}

func TestSyncAll_DropsPolicyDecisionsTooOldForGitLab(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_1", time.Now().Add(-gaig.MaxEventAge-time.Hour)))

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{"ai_tool_invoked"}, eventNames(env.fake.events))
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "a decision GitLab cannot accept is not retried")
}

func TestHasPolicyDecisions_OnlyForClaudeCode(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_1", time.Now()))

	assert.True(t, hasPolicyDecisions("claude-code", "sess-1"))
	assert.False(t, hasPolicyDecisions("claude-code", "sess-2"))
	for _, agentType := range []string{"opencode", "codex", "cursor"} {
		assert.False(t, hasPolicyDecisions(agentType, "sess-1"), agentType)
	}
}

func TestRunSync_UploadsPolicyDecisionsWithoutNewTranscriptEntries(t *testing.T) {
	env := newSyncAllEnv(t, true)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-1")
	writeHookTranscript(t)
	record := policyRecord("sess-1", "toolu_1", time.Now())
	spoolDecisions(t, "sess-1", record)

	_, err := env.exec("-R my-group/my-project --silent")
	require.NoError(t, err)

	assert.Equal(t, []string{"hook"}, env.fake.syncTypes)
	require.Len(t, env.fake.events, 1)
	assert.Equal(t, record.EventID, env.fake.events[0].CloudEventID)
	assert.Equal(t, "claude-code", env.fake.events[0].Details["agent_name"])
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
}

func TestSyncAll_RemovesPolicyDecisionsOfForgottenSessions(t *testing.T) {
	env := newSyncAllEnv(t, true)
	deleted := env.writeClaudeSession(t, "sess-deleted", "my-group/my-project", "toolu_1")
	require.NoError(t, markSessionCompleted("sess-deleted", time.Now()))
	require.NoError(t, os.Remove(deleted))
	noProject := env.writeClaudeSession(t, "sess-no-project", "", "toolu_2")
	require.NoError(t, markSessionCompleted("sess-no-project", time.Now()))
	require.NoError(t, os.Remove(noProject))
	env.writeClaudeSession(t, "sess-kept", "my-group/my-project", "toolu_3")
	require.NoError(t, markSessionCompleted("sess-kept", time.Now()))
	for _, id := range []string{"sess-deleted", "sess-no-project", "sess-kept", "sess-unrecorded-old", "sess-unrecorded-new"} {
		spoolDecisions(t, id, policyRecord(id, "toolu_1", time.Now()))
	}
	old := time.Now().Add(-forgetUnfoundAfter - time.Hour)
	unrecorded := filepath.Join(gaig.StateDir(), "policy-decisions", "sess-unrecorded-old.jsonl")
	require.NoError(t, os.Chtimes(unrecorded, old, old))

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-deleted"))
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-no-project"), "a session that never uploads does not keep its decisions")
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-unrecorded-old"))
	assert.True(t, policydecisions.Pending(gaig.StateDir(), "sess-kept"), "a session the agent can resume keeps its decisions")
	assert.True(t, policydecisions.Pending(gaig.StateDir(), "sess-unrecorded-new"))
	assert.Empty(t, readStatus(t).Errors)
}

func policyRecordIn(project, toolUseID string) policydecisions.Record {
	r := policyRecord("sess-1", toolUseID, time.Now())
	r.Host, r.PathWithNamespace = testHost, project
	return r
}

func TestSyncAll_UploadsEachPolicyDecisionToThePartOfItsProject(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/my-project", "toolu_1"), policyRecordIn("my-group/other", "toolu_2"))

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{eventToolInvoked + " toolu_1", eventPolicyMatched + " toolu_1"}, env.fake.postedTo(42, "sess-1-42"))
	assert.Equal(t, []string{eventPolicyMatched + " toolu_2"}, env.fake.postedTo(43, "sess-1-43"),
		"a project with only decisions gets its part of the session")
	assertCursorAtEnd(t, path)
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
	assert.Equal(t, 3, readStatus(t).EventsPosted)
}

func TestSyncAll_DropsPolicyDecisionsOutsideTheSessionsTopLevelGroup(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["other-org/clone"] = 44
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	outside := policyRecordIn("other-org/clone", "toolu_2")
	otherHost := policyRecordIn("my-group/my-project", "toolu_3")
	otherHost.Host = "gitlab.other.example"
	spoolDecisions(t, "sess-1", outside, otherHost)

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{"ai_tool_invoked"}, eventNames(env.fake.events))
	assert.Zero(t, env.fake.sessionIn(44, "sess-1-44"))
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "a dropped decision is not retried")
	assert.Equal(t, []string{"claude-code policy decisions made in projects outside the session's top-level group"}, readStatus(t).Skipped)
}

func TestSyncAll_UploadsPolicyDecisionsWithoutAProjectToTheFirstProject(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	env.writeClaudeSession(t, "sess-1", "my-group/other", "toolu_1")
	require.NoError(t, updateSessionMeta("sess-1", func(m *sessionMeta) {
		m.FirstProject = projectRef{Host: testHost, PathWithNamespace: "my-group/my-project"}
	}))
	spoolDecisions(t, "sess-1", policyRecord("sess-1", "toolu_2", time.Now()))

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{eventToolInvoked + " toolu_1"}, env.fake.postedTo(43, "sess-1-43"))
	assert.Equal(t, []string{eventPolicyMatched + " toolu_2"}, env.fake.postedTo(42, "sess-1-42"),
		"a decision an earlier glab spooled goes to the session's first project")
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
}

func TestSyncAll_PolicyDecisionsOfAProjectThatRefusesItsPart(t *testing.T) {
	tests := []struct {
		name string
		// sessionProject is the project of the session's transcript entries.
		sessionProject string
		status         int
		wantKept       bool
	}{
		{name: "are dropped once another part is posted", sessionProject: "my-group/my-project", status: http.StatusForbidden},
		{name: "are kept while no part is posted", sessionProject: "my-group/other", status: http.StatusForbidden, wantKept: true},
		{name: "are dropped while governance is off there", sessionProject: "my-group/other", status: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncAllEnv(t, true)
			env.fake.projects["my-group/other"] = 43
			env.fake.sessionStatusFor = map[int64]int{43: tt.status}
			env.writeClaudeSession(t, "sess-1", tt.sessionProject, "toolu_1")
			spoolDecisions(t, "sess-1", policyRecordIn("my-group/other", "toolu_1"))

			_, err := env.exec("--all")
			require.NoError(t, err)

			assert.Zero(t, env.fake.sessionIn(43, "sess-1-43"))
			assert.Equal(t, tt.wantKept, policydecisions.Pending(gaig.StateDir(), "sess-1"))
			if !tt.wantKept {
				return
			}

			env.fake.sessionStatusFor = nil
			_, err = env.exec("--all")
			require.NoError(t, err)

			assert.Len(t, policyEventsIn(env.fake.events), 1, "the next sync posts the decisions it gave back")
			assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
		})
	}
}

func TestSyncAll_MakesAtMostTheRetriesAllowedToFindRefusedPolicyDecisions(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	records := make([]policydecisions.Record, 0, 300)
	env.fake.refusedEvents = map[string]struct{}{}
	for i := range 300 {
		records = append(records, policyRecord("sess-1", fmt.Sprintf("toolu_%d", i), time.Now()))
		if i%7 == 3 {
			env.fake.refusedEvents[records[i].EventID] = struct{}{}
		}
	}
	spoolDecisions(t, "sess-1", records...)
	batches := len(auditEventBatches(policyDecisionEvents("claude-code", records, time.Now())))
	decisionRequests := 0
	env.fake.whilePosting = func(events []auditEventRequest) {
		if len(policyEventsIn(events)) > 0 {
			decisionRequests++
		}
	}

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, batches+maxRefusedRetries, decisionRequests, "each batch costs its request, and the search for refused events the rest")
	posted := map[string]struct{}{}
	for _, e := range policyEventsIn(env.fake.events) {
		posted[e.CloudEventID] = struct{}{}
	}
	assert.Equal(t, 1+len(posted), readStatus(t).EventsPosted, "an event posted during the search is counted as posted, not refused")
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
}

func TestSyncAll_PolicyDecisionsRefusedByAProjectWhileAnotherPosts(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	env.fake.policyStatusFor = map[int64]int{43: http.StatusForbidden}
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	idle := time.Now().Add(-idleCompleteAfter - time.Hour)
	require.NoError(t, os.Chtimes(path, idle, idle))
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/my-project", "toolu_1"), policyRecordIn("my-group/other", "toolu_2"))

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{eventToolInvoked + " toolu_1", eventPolicyMatched + " toolu_1"}, env.fake.postedTo(42, "sess-1-42"))
	assert.Empty(t, env.fake.postedTo(43, "sess-1-43"))
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "the refused decisions are dropped")
	assert.Equal(t, 2, env.fake.completed, "the refusal does not hold the session open")
}

// A part that reuses its GitLab session and has nothing new to post sends no
// request, so it does not show that the account works, and a 403 can still
// come from the account.
func TestSyncAll_KeepsPolicyDecisionsForbiddenWhenNoOtherPartReachedGitLab(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/my-project", "toolu_1"), policyRecordIn("my-group/other", "toolu_2"))
	_, err := env.exec("--all")
	require.NoError(t, err)
	assertCursorAtEnd(t, path)

	spoolDecisions(t, "sess-1", policyRecordIn("my-group/my-project", "toolu_3"), policyRecordIn("my-group/other", "toolu_4"))
	env.fake.policyStatus = http.StatusForbidden
	_, err = env.exec("--all")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"toolu_3", "toolu_4"}, pendingToolUses(t), "the next sync retries the decisions")
}

// A part whose own decisions GitLab answers with a 403 midway shows nothing
// about the account, though GitLab accepted its first batch.
func TestSyncAll_KeepsPolicyDecisionsForbiddenWhenTheOtherPartWasForbiddenMidway(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/my-project", "toolu_1"), policyRecordIn("my-group/other", "toolu_2"))
	_, err := env.exec("--all")
	require.NoError(t, err)

	records := []policydecisions.Record{policyRecordIn("my-group/other", "toolu_other")}
	for i := range 300 {
		records = append(records, policyRecordIn("my-group/my-project", fmt.Sprintf("toolu_%d", i+10)))
	}
	spoolDecisions(t, "sess-1", records...)
	env.fake.policyStatusFor = map[int64]int{43: http.StatusForbidden}
	batches := 0
	env.fake.whilePosting = func(events []auditEventRequest) {
		if len(policyEventsIn(events)) > 1 {
			batches++
			if batches == 2 {
				env.fake.policyStatus = http.StatusForbidden
			}
		}
	}
	before := len(policyEventsIn(env.fake.events))
	_, err = env.exec("--all")
	require.NoError(t, err)

	require.Greater(t, len(policyEventsIn(env.fake.events)), before, "GitLab accepted the first batch")
	assert.Contains(t, pendingToolUses(t), "toolu_other", "the next sync retries the other project's decisions")
}

func pendingToolUses(t *testing.T) []string {
	t.Helper()
	claimed, err := policydecisions.Claim(gaig.StateDir(), "sess-1")
	require.NoError(t, err)
	var ids []string
	for _, r := range claimed.Records {
		ids = append(ids, r.ToolUseID)
	}
	return ids
}

// A project's decisions are judged once every part has posted, so the order
// of the spool does not decide whether a 403 is a refusal.
func TestSyncAll_DropsPolicyDecisionsForbiddenWhileAPartPostedLaterProvesTheAccount(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/other", "toolu_2"), policyRecordIn("my-group/my-project", "toolu_1"))
	_, err := env.exec("--all")
	require.NoError(t, err)

	env.fake.policyStatusFor = map[int64]int{43: http.StatusForbidden}
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/other", "toolu_4"), policyRecordIn("my-group/my-project", "toolu_3"))
	_, err = env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{eventPolicyMatched + " toolu_3"}, env.fake.postedTo(42, "sess-1-42")[2:])
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "the refused decision is dropped")
}

// A reused part proves the account once it posts transcript entries.
func TestSyncAll_DropsPolicyDecisionsForbiddenWhileAReusedPartPostsItsTranscript(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/other", "toolu_2"))
	_, err := env.exec("--all")
	require.NoError(t, err)

	appendClaudeTranscript(t, path, "toolu_3")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/other", "toolu_4"))
	env.fake.policyStatusFor = map[int64]int{43: http.StatusForbidden}
	_, err = env.exec("--all")
	require.NoError(t, err)

	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "the refused decision is dropped")
}

// A part that creates its GitLab session proves the account, even with
// nothing to post.
func TestSyncAll_DropsPolicyDecisionsForbiddenWhileAPartCreatesItsSession(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	env.writeClaudeSession(t, "sess-1", "my-group/my-project")
	refused := policyRecordIn("my-group/my-project", "toolu_1")
	env.fake.refusedEvents = map[string]struct{}{refused.EventID: {}}
	env.fake.policyStatusFor = map[int64]int{43: http.StatusForbidden}
	spoolDecisions(t, "sess-1", refused, policyRecordIn("my-group/other", "toolu_2"))

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{"sess-1", "sess-1"}, env.fake.sessionsCreated)
	assert.Empty(t, policyEventsIn(env.fake.events))
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"), "the refused decision is dropped")
}

func appendClaudeTranscript(t *testing.T, path string, toolIDs ...string) {
	t.Helper()
	transcript, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = transcript.Write(claudeTranscriptLines(t, strings.TrimSuffix(filepath.Base(path), ".jsonl"), toolIDs...))
	require.NoError(t, errors.Join(err, transcript.Close()))
}

func TestSyncAll_HoldsTheTranscriptForbiddenWhenTheOtherPartOnlyWaitsForPolicyDecisions(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/other", "toolu_2"))
	_, err := env.exec("--all")
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)

	appendClaudeTranscript(t, path, "toolu_3")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/other", "toolu_4"))
	env.fake.auditStatus = http.StatusForbidden
	_, err = env.exec("--all")
	require.NoError(t, err)

	assertCursorAt(t, "sess-1", info.Size())
}

func TestSyncAll_KeepsOnlyThePolicyDecisionsOfThePartThatFailed(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.projects["my-group/other"] = 43
	env.fake.policyStatusFor = map[int64]int{43: http.StatusServiceUnavailable}
	env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
	failed := policyRecordIn("my-group/other", "toolu_2")
	spoolDecisions(t, "sess-1", policyRecordIn("my-group/my-project", "toolu_1"), failed)

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{eventToolInvoked + " toolu_1", eventPolicyMatched + " toolu_1"}, env.fake.postedTo(42, "sess-1-42"))
	assert.Equal(t, 2, readStatus(t).EventsPosted)

	env.fake.policyStatusFor = nil
	_, err = env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, []string{eventToolInvoked + " toolu_1", eventPolicyMatched + " toolu_1"}, env.fake.postedTo(42, "sess-1-42"),
		"the decisions posted before are not posted again")
	assert.Equal(t, []string{eventPolicyMatched + " toolu_2"}, env.fake.postedTo(43, "sess-1-43"))
	assert.False(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))
}

func TestSyncAll_DoesNotCompleteTheSessionWhilePolicyDecisionsWait(t *testing.T) {
	tests := []struct {
		name string
		// claimed writes a spool an earlier sync claimed.
		claimed func(t *testing.T, path string)
	}{
		{
			name: "the claimed spools are full, so the sync does not claim the spool",
			claimed: func(t *testing.T, path string) {
				t.Helper()
				line := strings.Repeat("x", 1023) + "\n"
				require.NoError(t, os.WriteFile(path, []byte(strings.Repeat(line, 1024)), 0o600))
			},
		},
		{
			name: "a claimed spool cannot be read",
			claimed: func(t *testing.T, path string) {
				t.Helper()
				if runtime.GOOS == "windows" || os.Geteuid() == 0 {
					t.Skip("file permissions do not stop the read")
				}
				require.NoError(t, os.WriteFile(path, nil, 0o000))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncAllEnv(t, true)
			path := env.writeClaudeSession(t, "sess-1", "my-group/my-project", "toolu_1")
			idle := time.Now().Add(-idleCompleteAfter - time.Hour)
			require.NoError(t, os.Chtimes(path, idle, idle))
			waiting := policyRecord("sess-1", "toolu_1", time.Now())
			spoolDecisions(t, "sess-1", waiting)
			claimed := filepath.Join(gaig.StateDir(), "policy-decisions", "sess-1.1-earlier.claimed")
			tt.claimed(t, claimed)

			_, err := env.exec("--all")
			require.NoError(t, err)

			assert.Zero(t, env.fake.completed)
			meta, err := readSessionMeta("sess-1")
			require.NoError(t, err)
			assert.Nil(t, meta.CompletedAt)
			assert.True(t, policydecisions.Pending(gaig.StateDir(), "sess-1"))

			// Taking over a stale claim renames it, so every claim is removed.
			claims, err := filepath.Glob(filepath.Join(gaig.StateDir(), "policy-decisions", "sess-1.*.claimed"))
			require.NoError(t, err)
			for _, path := range claims {
				require.NoError(t, os.Remove(path))
			}
			_, err = env.exec("--all")
			require.NoError(t, err)

			posted := policyEventsIn(env.fake.events)
			require.Len(t, posted, 1)
			assert.Equal(t, waiting.EventID, posted[0].CloudEventID)
			assert.Equal(t, 1, env.fake.completed)
		})
	}
}
