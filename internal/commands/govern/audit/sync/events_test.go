//go:build !integration

package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/redact"
)

// richClaudeTranscript is shaped like a real Claude Code transcript: a typed
// prompt, a response streamed as two entries with the same message ID, a
// failed tool result, and a second response.
func richClaudeTranscript(t *testing.T, base time.Time) []byte {
	t.Helper()
	at := func(seconds int) string { return base.Add(time.Duration(seconds) * time.Second).Format(time.RFC3339) }
	entries := []map[string]any{
		{
			"type": "user", "uuid": "u-1", "promptId": "p-1", "timestamp": at(0),
			"message": map[string]any{"role": "user", "content": "run the tests"},
		},
		{
			"type": "assistant", "timestamp": at(1),
			"message": map[string]any{
				"id": "msg_1", "model": "claude-opus-5-5",
				"content": []any{map[string]any{"type": "text", "text": "Running them."}},
				"usage":   map[string]any{"input_tokens": 10, "output_tokens": 1},
			},
		},
		{
			"type": "assistant", "timestamp": at(2),
			"message": map[string]any{
				"id": "msg_1", "model": "claude-opus-5-5",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "not sent"},
					map[string]any{"type": "text", "text": "On it."},
				},
				"usage": map[string]any{"input_tokens": 10, "output_tokens": 30},
			},
		},
		{
			"type": "assistant", "timestamp": at(2),
			"message": map[string]any{
				"id": "msg_1", "model": "claude-opus-5-5", "stop_reason": "tool_use",
				"content": []any{map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "go test ./..."}}},
				"usage":   map[string]any{"input_tokens": 10, "output_tokens": 42, "cache_read_input_tokens": 500},
			},
		},
		{
			"type": "user", "uuid": "u-2", "promptId": "p-1", "timestamp": at(5),
			"message": map[string]any{"role": "user", "content": []any{map[string]any{
				"type": "tool_result", "tool_use_id": "toolu_1", "is_error": true,
				"content": []any{map[string]any{"type": "text", "text": "exit status 1"}},
			}}},
		},
		{
			"type": "assistant", "timestamp": at(6),
			"message": map[string]any{
				"id": "msg_2", "model": "claude-opus-5-5", "stop_reason": "end_turn",
				"content": []any{map[string]any{"type": "text", "text": "A test failed."}},
				"usage":   map[string]any{"input_tokens": 60, "output_tokens": 5},
			},
		},
	}
	var content []byte
	for _, e := range entries {
		line, err := json.Marshal(e)
		require.NoError(t, err)
		content = append(append(content, line...), '\n')
	}
	return content
}

func TestParseTranscript_RichEvents(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(path, richClaudeTranscript(t, time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)), 0o644))

	data, _, err := parseTranscript(path, 0, time.Now())
	require.NoError(t, err)

	require.Len(t, data.Prompts, 1)
	assert.Equal(t, prompt{ID: "u-1", Text: "run the tests", Timestamp: time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)}, data.Prompts[0])
	assert.Equal(t, "run the tests", data.Goal)

	require.Len(t, data.ToolCalls, 1)
	assert.JSONEq(t, `{"command":"go test ./..."}`, string(data.ToolCalls[0].Input))

	require.Len(t, data.ToolResults, 1)
	assert.Equal(t, toolResult{
		CallID: "toolu_1", Name: "Bash", IsError: true, Error: "exit status 1", Output: "exit status 1",
		Duration: 3 * time.Second, Timestamp: time.Date(2026, 10, 9, 1, 0, 5, 0, time.UTC),
	}, data.ToolResults[0])

	require.Len(t, data.Responses, 2, "a response streamed as several entries is one response")
	assert.Equal(t, llmResponse{
		ID: "msg_1", Model: "claude-opus-5-5",
		Usage:        tokenUsage{InputTokens: 10, OutputTokens: 42, CacheReadInputTokens: 500},
		Text:         "Running them.\nOn it.",
		FinishReason: "tool_use",
		Timestamp:    time.Date(2026, 10, 9, 1, 0, 1, 0, time.UTC),
	}, data.Responses[0], "the latest entry's usage and every entry's text, at the time the response started")
	assert.Equal(t, "msg_2", data.Responses[1].ID)
	assert.Equal(t, "A test failed.", data.Responses[1].Text)
	assert.Equal(t, "end_turn", data.Responses[1].FinishReason)
}

func TestParseTranscript_ApprovalSource(t *testing.T) {
	t.Parallel()

	at := func(s int) string { return time.Date(2026, 10, 9, 1, 0, s, 0, time.UTC).Format(time.RFC3339Nano) }
	call := func(s int, ids ...string) map[string]any {
		var blocks []any
		for _, id := range ids {
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": "ls"}})
		}
		return map[string]any{"type": "assistant", "timestamp": at(s), "message": map[string]any{"id": "msg_" + ids[0], "stop_reason": "tool_use", "content": blocks}}
	}
	result := func(s int, decision map[string]any, ids ...string) map[string]any {
		var blocks []any
		for _, id := range ids {
			blocks = append(blocks, map[string]any{"type": "tool_result", "tool_use_id": id, "content": "ok"})
		}
		entry := map[string]any{"type": "user", "timestamp": at(s), "message": map[string]any{"role": "user", "content": blocks}}
		if decision != nil {
			entry["permissionDecision"] = decision
		}
		return entry
	}
	rule := func(source string) map[string]any {
		return map[string]any{"decision": "accept", "source": "config", "reasonType": "rule", "ruleSource": source}
	}
	byRule := rule("userSettings")
	entries := []map[string]any{
		call(1, "toolu_rule"), result(2, byRule, "toolu_rule"),
		call(3, "toolu_policy"), result(4, rule("policySettings"), "toolu_policy"),
		call(5, "toolu_cli"), result(6, rule("cliArg"), "toolu_cli"),
		call(7, "toolu_skill"), result(8, rule("command"), "toolu_skill"),
		call(9, "toolu_session"), result(10, rule("session"), "toolu_session"),
		call(11, "toolu_once"), result(12, map[string]any{"decision": "accept", "source": "user_temporary", "grantScope": "once"}, "toolu_once"),
		call(13, "toolu_asked"), result(14, map[string]any{"decision": "accept", "source": "user_temporary"}, "toolu_asked"),
		call(15, "toolu_auto"), result(16, map[string]any{"decision": "accept", "source": "config", "reasonType": "classifier"}, "toolu_auto"),
		call(17, "toolu_mode"), result(18, map[string]any{"decision": "accept", "source": "config", "reasonType": "mode"}, "toolu_mode"),
		call(19, "toolu_rejected"), result(20, map[string]any{"decision": "reject", "source": "config", "reasonType": "rule", "ruleSource": "userSettings"}, "toolu_rejected"),
		call(21, "toolu_hook"), result(22, map[string]any{"decision": "reject", "source": "hook", "reasonType": "hook"}, "toolu_hook"),
		call(23, "toolu_none"), result(24, nil, "toolu_none"),
		call(25, "toolu_a", "toolu_b"), result(26, byRule, "toolu_a", "toolu_b"),
		call(27, "toolu_hook_rule"), result(28, map[string]any{"decision": "accept", "source": "hook", "reasonType": "rule", "ruleSource": "userSettings"}, "toolu_hook_rule"),
		call(29, "toolu_mode_rule"), result(30, map[string]any{"decision": "accept", "source": "config", "reasonType": "mode", "ruleSource": "userSettings"}, "toolu_mode_rule"),
		call(31, "toolu_saved"), result(32, map[string]any{"decision": "accept", "source": "user_permanent"}, "toolu_saved"),
		call(33, "toolu_compound"), result(34, map[string]any{"decision": "accept", "source": "config", "reasonType": "subcommandResults"}, "toolu_compound"),
		call(35, "toolu_builtin"), result(36, map[string]any{"decision": "accept", "source": "config", "reasonType": "other"}, "toolu_builtin"),
		call(37, "toolu_split"),
	}
	var content []byte
	for _, e := range entries {
		line, err := json.Marshal(e)
		require.NoError(t, err)
		content = append(append(content, line...), '\n')
	}
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(path, content, 0o644))

	data, offset, err := parseTranscript(path, 0, time.Now())
	require.NoError(t, err)

	approvals := map[string]approval{}
	for _, c := range data.ToolCalls {
		approvals[c.ID] = c.Approval
	}
	assert.Equal(t, map[string]approval{
		"toolu_rule":      {Source: "preapproved_config"},
		"toolu_policy":    {Source: "preapproved_config"},
		"toolu_cli":       {Source: "preapproved_config"},
		"toolu_skill":     {},
		"toolu_session":   {Source: "user_explicit", Scope: "session"},
		"toolu_once":      {Source: "user_explicit", Scope: "once"},
		"toolu_asked":     {Source: "user_explicit"},
		"toolu_saved":     {Source: "user_explicit"},
		"toolu_auto":      {Source: "auto_mode"},
		"toolu_mode":      {},
		"toolu_compound":  {},
		"toolu_builtin":   {},
		"toolu_rejected":  {},
		"toolu_hook":      {},
		"toolu_none":      {},
		"toolu_a":         {},
		"toolu_b":         {},
		"toolu_hook_rule": {},
		"toolu_mode_rule": {},
		"toolu_split":     {},
	}, approvals, "a call has an approval only when Claude Code ran it and its result is in an entry of its own")

	// A call read before its result was written was already sent without a
	// source, and GitLab deduplicates it, so the result's decision is lost.
	line, err := json.Marshal(result(38, byRule, "toolu_split"))
	require.NoError(t, err)
	appendToFile(t, path, append(line, '\n'))

	later, _, err := parseTranscript(path, offset, time.Now())
	require.NoError(t, err)
	assert.Empty(t, later.ToolCalls)
	require.Len(t, later.ToolResults, 1)
	assert.Equal(t, "toolu_split", later.ToolResults[0].CallID)
}

func TestParseTranscript_TrailingMessage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	fresh, old := now.Add(-10*time.Second), now.Add(-2*time.Minute)
	assistant := func(at time.Time, stopReason string, block map[string]any) map[string]any {
		return map[string]any{
			"type": "assistant", "timestamp": at.Format(time.RFC3339),
			"message": map[string]any{"id": "msg_1", "stop_reason": stopReason, "content": []any{block}},
		}
	}
	thinking := func(at time.Time) map[string]any {
		return assistant(at, "tool_use", map[string]any{"type": "thinking", "thinking": "not sent"})
	}
	userPrompt := map[string]any{
		"type": "user", "uuid": "u-1", "promptId": "p-1", "timestamp": fresh.Format(time.RFC3339),
		"message": map[string]any{"role": "user", "content": "look"},
	}
	write := func(t *testing.T, records ...any) (string, int64) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "session.jsonl")
		content := jsonLines(t, records...)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		return path, int64(len(content))
	}

	t.Run("a message still streaming is read whole next time", func(t *testing.T) {
		t.Parallel()
		start := int64(len(jsonLines(t, userPrompt)))
		path, _ := write(t, userPrompt, thinking(fresh), assistant(fresh, "tool_use", map[string]any{"type": "text", "text": "Let me look."}))

		data, cursor, err := parseTranscript(path, 0, now)
		require.NoError(t, err)
		assert.Len(t, data.Prompts, 1, "what came before the message is read")
		assert.Empty(t, data.Responses)
		assert.Equal(t, start, cursor)

		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString(jsonLines(t, assistant(fresh, "tool_use", map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Read"})))
		require.NoError(t, err)
		require.NoError(t, f.Close())

		data, cursor, err = parseTranscript(path, cursor, now)
		require.NoError(t, err)
		assert.Empty(t, data.Prompts)
		require.Len(t, data.Responses, 1)
		assert.Equal(t, "Let me look.", data.Responses[0].Text)
		require.Len(t, data.ToolCalls, 1)
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, info.Size(), cursor)
	})

	t.Run("an earlier turn's end does not stop the hold", func(t *testing.T) {
		t.Parallel()
		earlier := []any{
			userPrompt,
			map[string]any{
				"type": "assistant", "timestamp": fresh.Format(time.RFC3339),
				"message": map[string]any{"id": "msg_0", "stop_reason": "end_turn", "content": []any{map[string]any{"type": "text", "text": "Done."}}},
			},
			map[string]any{"type": "system", "subtype": "turn_duration", "timestamp": fresh.Format(time.RFC3339), "durationMs": 1000},
			map[string]any{
				"type": "user", "uuid": "u-2", "promptId": "p-2", "timestamp": fresh.Format(time.RFC3339),
				"message": map[string]any{"role": "user", "content": "look again"},
			},
		}
		path, _ := write(t, append(earlier, thinking(fresh))...)

		data, cursor, err := parseTranscript(path, 0, now)
		require.NoError(t, err)
		assert.Len(t, data.Prompts, 2)
		require.Len(t, data.Responses, 1)
		assert.Equal(t, "msg_0", data.Responses[0].ID)
		assert.Equal(t, int64(len(jsonLines(t, earlier...))), cursor)
	})

	malformed := thinking(fresh)
	malformed["timestamp"] = "not a time"
	for _, tc := range []struct {
		name    string
		records []any
	}{
		{"an old message is not held back", []any{userPrompt, thinking(old)}},
		{"a message without a valid timestamp is not held back", []any{userPrompt, malformed}},
		{"a complete message", []any{userPrompt, assistant(fresh, "end_turn", map[string]any{"type": "text", "text": "Done."})}},
		{"a message the session completed after", []any{
			userPrompt, thinking(fresh),
			map[string]any{"type": "system", "timestamp": fresh.Format(time.RFC3339), "durationMs": 1000},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path, end := write(t, tc.records...)

			data, cursor, err := parseTranscript(path, 0, now)
			require.NoError(t, err)
			require.Len(t, data.Responses, 1)
			assert.Equal(t, "msg_1", data.Responses[0].ID)
			assert.Equal(t, end, cursor)
		})
	}
}

func TestAuditEvents(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	data := &sessionData{
		Prompts:   []prompt{{ID: "u-1", Text: "run the tests", Timestamp: at}},
		ToolCalls: []toolCall{{ID: "toolu_1", Name: "Bash", Input: json.RawMessage(`{"command":"go test ./..."}`), Timestamp: at, Approval: approval{Source: "user_explicit", Scope: "session"}}},
		ToolResults: []toolResult{
			{CallID: "toolu_1", Name: "Bash", IsError: true, Error: strings.Repeat("e", 300), Duration: 1500 * time.Millisecond, Timestamp: at},
			{CallID: "toolu_0", Timestamp: at},
		},
		Responses: []llmResponse{{ID: "msg_1", Model: "claude-opus-5-5", Usage: tokenUsage{InputTokens: 10, OutputTokens: 42}, Timestamp: at}},
	}

	events := auditEvents("claude-code", data, at.Add(time.Hour))
	require.Len(t, events, 5)
	byName := map[string][]auditEventRequest{}
	for _, e := range events {
		assert.Equal(t, "claude-code", e.Details["agent_name"])
		byName[e.EventName] = append(byName[e.EventName], e)
	}

	invoked := byName[eventToolInvoked][0]
	assert.Equal(t, gaig.DeterministicUUID("toolu_1"), invoked.CloudEventID, "tool calls keep the ID they had before results were recorded")
	assert.Equal(t, "Bash", invoked.Details["tool_name"])
	assert.NotContains(t, invoked.Details, "tool_namespace", "agents that record only a name send no namespace")
	assert.Equal(t, "pending", invoked.Details["outcome"])
	assert.Equal(t, true, invoked.Details["agent_initiated"])
	assert.Equal(t, "user_explicit", invoked.Details["approval_source"])
	assert.Equal(t, "session", invoked.Details["approval_scope"])
	assert.JSONEq(t, `{"command":"go test ./..."}`, string(invoked.Details["tool_args"].(json.RawMessage))) //nolint:forcetypeassert // set by auditEvents

	failed := byName[eventToolFailed][0]
	assert.Equal(t, "error", failed.Details["outcome"])
	assert.NotContains(t, failed.Details, "approval_source", "the approval goes with the call")
	assert.NotContains(t, failed.Details, "approval_scope", "the approval goes with the call")
	assert.Len(t, failed.Details["error_message"], errorMessageLimit)
	assert.InDelta(t, 1.5, failed.Details["duration_s"], 0.001)
	assert.NotEqual(t, invoked.CloudEventID, failed.CloudEventID)

	succeeded := byName[eventToolResponse][0]
	assert.Equal(t, "success", succeeded.Details["outcome"])
	assert.NotContains(t, succeeded.Details, "tool_name", "a result whose call was synced earlier has no name")
	assert.NotContains(t, succeeded.Details, "duration_s")

	userInput := byName[eventUserInput][0]
	assert.Equal(t, "message", userInput.Details["input_type"])
	assert.Equal(t, "run the tests", userInput.Details["content"])
	assert.Equal(t, 13, userInput.Details["content_length"])
	assert.NotContains(t, userInput.Details, "content_truncated")

	response := byName[eventResponseReceived][0]
	assert.Equal(t, "claude-opus-5-5", response.Details["model_name"])
	assert.Equal(t, 10, response.Details["prompt_token_count"])
	assert.Equal(t, 42, response.Details["completion_token_count"])
}

func TestAuditEvents_ToolNamespace(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	data := &sessionData{
		ToolCalls:   []toolCall{{ID: "call_1", Name: "mcp__computer_use__click", Namespace: "mcp__computer_use", Timestamp: at}},
		ToolResults: []toolResult{{CallID: "call_1", Name: "mcp__computer_use__click", Namespace: "mcp__computer_use", Outcome: "completed", Timestamp: at}},
	}

	events := auditEvents("codex", data, at.Add(time.Hour))
	require.Len(t, events, 2)
	for _, e := range events {
		assert.Equal(t, "mcp__computer_use__click", e.Details["tool_name"])
		assert.Equal(t, "mcp__computer_use", e.Details["tool_namespace"])
	}
}

func TestAuditEvents_Limits(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	huge := `{"content":"` + strings.Repeat("x", maxValueBytes) + `"}`
	data := &sessionData{
		Prompts: []prompt{{ID: "u-1", Text: strings.Repeat("é", maxValueBytes), Timestamp: now}},
		ToolCalls: []toolCall{
			{ID: "toolu_big", Name: "Write", Input: json.RawMessage(huge), Timestamp: now},
			{ID: "toolu_old", Name: "Read", Timestamp: now.Add(-91 * 24 * time.Hour)},
		},
	}

	events := auditEvents("claude-code", data, now)
	require.Len(t, events, 2, "an event older than GitLab accepts is dropped")

	content, ok := events[0].Details["content"].(string)
	require.True(t, ok)
	assert.LessOrEqual(t, len(content), maxValueBytes)
	assert.True(t, strings.HasSuffix(content, "é"), "truncation does not split a character")
	assert.Equal(t, true, events[0].Details["content_truncated"])
	assert.Equal(t, maxValueBytes, events[0].Details["content_length"], "the length is of the whole prompt")

	assert.Equal(t, argumentsOmitted, events[1].Details["tool_args"])
	for _, e := range events {
		details, err := json.Marshal(e.Details)
		require.NoError(t, err)
		assert.Less(t, len(details), 32*1024, "GitLab rejects details over 32 KB")
	}
}

func TestAuditEvents_RedactionDoesNotOmitArguments(t *testing.T) {
	t.Parallel()

	// Each marker is longer than the password it replaces.
	command := strings.Repeat("curl https://u:Abc12345@example.com\n", 10)
	padding := strings.Repeat("x", maxValueBytes-encodedLen(map[string]string{"command": command})-10)
	arguments, err := json.Marshal(map[string]string{"command": command + padding})
	require.NoError(t, err)
	require.LessOrEqual(t, encodedLen(json.RawMessage(arguments)), maxValueBytes)
	require.Greater(t, encodedLen(redact.JSON(arguments)), maxValueBytes, "redaction lengthens the arguments past the limit")

	now := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	events := auditEvents("claude-code", &sessionData{
		ToolCalls: []toolCall{{ID: "toolu_1", Name: "Bash", Input: arguments, Timestamp: now}},
	}, now)
	require.Len(t, events, 1)

	details, err := json.Marshal(events[0].Details)
	require.NoError(t, err)
	assert.NotContains(t, string(details), "Abc12345")
	assert.Contains(t, string(details), redact.Marker("url_password"))
	assert.NotContains(t, string(details), "omitted")
	assert.LessOrEqual(t, encodedLen(events[0].Details), 32*1024, "GitLab measures the encoded details")
}

func TestAuditEvents_OmitsArgumentsThatRedactionMakesTooLarge(t *testing.T) {
	t.Parallel()

	// Each one-character password becomes a 23-character marker.
	url := "a://:p@"
	command := strings.Repeat(url, (maxValueBytes-20)/len(url))
	arguments, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	require.LessOrEqual(t, encodedLen(json.RawMessage(arguments)), maxValueBytes)

	now := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	events := auditEvents("claude-code", &sessionData{
		ToolCalls: []toolCall{{ID: "toolu_1", Name: "Bash", Input: arguments, Timestamp: now}},
	}, now)
	require.Len(t, events, 1)

	assert.Equal(t, argumentsOmitted, events[0].Details["tool_args"])
	assert.LessOrEqual(t, encodedLen(events[0].Details), 32*1024, "GitLab measures the encoded details")
}

func TestSyncAll_PostsRichEvents(t *testing.T) {
	env := newSyncAllEnv(t, true)
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project")
	// Relative to now, because the sync drops events older than GitLab accepts.
	content := richClaudeTranscript(t, time.Now().Add(-time.Hour).Truncate(time.Second))
	require.NoError(t, os.WriteFile(path, content, 0o644))

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.ElementsMatch(t,
		[]string{eventUserInput, eventToolInvoked, eventToolFailed, eventResponseReceived, eventResponseReceived},
		eventNames(env.fake.events))
	assert.Equal(t, 5, readStatus(t).EventsPosted)

	contents := map[string][]any{}
	for _, e := range env.fake.events {
		contents[e.EventName] = append(contents[e.EventName], e.Details["response_content"])
	}
	assert.Equal(t, []any{"exit status 1"}, contents[eventToolFailed])
	assert.ElementsMatch(t, []any{"Running them.\nOn it.", "A test failed."}, contents[eventResponseReceived])
}

// largeToolResults returns a Claude Code transcript with n tool calls, each
// with an output of fill repeated size times.
func largeToolResults(t *testing.T, sessionID string, n, size int, fill string) []byte {
	t.Helper()
	sizes := make([]int, n)
	for i := range sizes {
		sizes[i] = size
	}
	return toolResultsOfSizes(t, sessionID, fill, sizes...)
}

// toolResultsOfSizes returns a Claude Code transcript with a tool call for
// each size, with an output of fill repeated that many times.
func toolResultsOfSizes(t *testing.T, sessionID, fill string, sizes ...int) []byte {
	t.Helper()
	now := time.Now().Format(time.RFC3339)
	var records []any
	for i, size := range sizes {
		id := fmt.Sprintf("toolu_%s_%d", sessionID, i)
		records = append(records,
			map[string]any{
				"type": "assistant", "sessionId": sessionID, "timestamp": now,
				"message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "Read"}}},
			},
			map[string]any{
				"type": "user", "sessionId": sessionID, "timestamp": now,
				"message": map[string]any{"content": []any{map[string]any{
					"type": "tool_result", "tool_use_id": id, "content": strings.Repeat(fill, size),
				}}},
			},
		)
	}
	return []byte(jsonLines(t, records...))
}

func TestSyncAll_PostsLargeEventsInBatches(t *testing.T) {
	env := newSyncAllEnv(t, true)
	path := env.writeClaudeSession(t, "sess-1", "my-group/my-project")
	// Quotes encode to two bytes, so each output fills its event.
	require.NoError(t, os.WriteFile(path, largeToolResults(t, "sess-1", 300, 64*1024, `"`), 0o644))

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Zero(t, env.fake.auditRejections, "every event and batch is within GitLab's limits")
	assert.Equal(t, 600, env.fake.eventsPosted)
	assert.GreaterOrEqual(t, len(env.fake.eventBatches), 4, "300 events of about 32 KB need three requests of 4 MB, after the tool calls")
	results := 0
	for _, e := range env.fake.events {
		if e.EventName == eventToolResponse {
			results++
			assert.Equal(t, true, e.Details["response_content_truncated"])
			assert.Greater(t, encodedLen(e.Details), maxDetailsBytes-64, "the content is cut to fit, not dropped")
		}
	}
	assert.Equal(t, 300, results)
	assertCursorAtEnd(t, path)
}

// longToolNameCall returns a Claude Code tool call and its result whose
// events are both over 10 KiB, because a tool name is never cut.
func longToolNameCall(t *testing.T, sessionID string) []byte {
	t.Helper()
	now := time.Now().Format(time.RFC3339)
	return []byte(jsonLines(t,
		map[string]any{
			"type": "assistant", "sessionId": sessionID, "timestamp": now,
			"message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": "toolu_long", "name": strings.Repeat("n", 12*1024)}}},
		},
		map[string]any{
			"type": "user", "sessionId": sessionID, "timestamp": now,
			"message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_long", "content": "ok"}}},
		},
	))
}

func TestSyncAll_FitsEventsToAnOlderGitLab(t *testing.T) {
	tests := []struct {
		name         string
		unstated     bool
		wantRequests int
	}{
		{name: "limit stated", wantRequests: 2},
		{name: "limit not stated", unstated: true, wantRequests: 22},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncAllEnv(t, true)
			env.fake.maxDetailsBytes = 10 * 1024
			env.fake.unstatedDetailsLimit = tt.unstated
			path := env.writeClaudeSession(t, "sess-1", "my-group/my-project")
			content := append(largeToolResults(t, "sess-1", 4, 20*1024, "x"), longToolNameCall(t, "sess-1")...)
			require.NoError(t, os.WriteFile(path, content, 0o644))

			_, err := env.exec("--all")
			require.NoError(t, err)

			assert.ElementsMatch(t, []string{
				eventToolInvoked, eventToolInvoked, eventToolInvoked, eventToolInvoked,
				eventToolResponse, eventToolResponse, eventToolResponse, eventToolResponse,
			}, eventNames(env.fake.events))
			for _, e := range env.fake.events {
				if e.EventName != eventToolResponse {
					continue
				}
				assert.LessOrEqual(t, encodedLen(e.Details), 10*1024)
				assert.Contains(t, e.Details["response_content"], "bytes omitted]")
				assert.Equal(t, true, e.Details["response_content_truncated"])
				assert.InDelta(t, 20*1024, e.Details["response_content_bytes"], 0, "the size is of the whole output")
				assert.Equal(t, "Read", e.Details["tool_name"])
			}
			assert.Equal(t, tt.wantRequests, env.fake.auditRequests)
			status := readStatus(t)
			assert.Equal(t, 2, status.EventsTooLarge, "only the events that cannot fit GitLab before 19.6 are skipped")
			assert.Empty(t, status.Errors)
			assertCursorAtEnd(t, path)
		})
	}
}

func TestSyncAll_OlderGitLabTakesFewRequests(t *testing.T) {
	env := newSyncAllEnv(t, true)
	env.fake.maxDetailsBytes = 10 * 1024
	// 100 tool calls and their results, 10 of them with outputs over 10 KiB.
	sizes := make([]int, 100)
	for i := range sizes {
		sizes[i] = 100
		if i%10 == 0 {
			sizes[i] = 20 * 1024
		}
	}
	var paths []string
	for _, sessionID := range []string{"sess-1", "sess-2"} {
		path := env.writeClaudeSession(t, sessionID, "my-group/my-project")
		require.NoError(t, os.WriteFile(path, toolResultsOfSizes(t, sessionID, "x", sizes...), 0o644))
		paths = append(paths, path)
	}

	_, err := env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, 400, env.fake.eventsPosted)
	assert.Equal(t, 1, env.fake.auditRejections, "the second session is fitted to the limit GitLab stated for the first")
	assert.Equal(t, 5, env.fake.auditRequests, "one rejected request, then each of the four batches once")
	for _, e := range env.fake.events {
		assert.LessOrEqual(t, encodedLen(e.Details), 10*1024)
	}
	for _, path := range paths {
		assertCursorAtEnd(t, path)
	}
}

func TestSync_HookFitsEventsToAnOlderGitLab(t *testing.T) {
	env := newSyncAllEnv(t, true)
	installFakeFallbackSync(t, env.home)
	env.fake.maxDetailsBytes = 10 * 1024
	cwd, err := currentCWD()
	require.NoError(t, err)
	path, err := transcriptPath("sess-1", cwd)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, toolResultsOfSizes(t, "sess-1", "x", 100, 20*1024, 100), 0o644))
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-1")

	_, err = env.exec("-R " + testHost + "/my-group/my-project --silent")
	require.NoError(t, err)

	assert.Equal(t, 6, env.fake.eventsPosted, "a hook with the fallback sync installed retries the batch fitted to the stated limit")
	assert.Equal(t, 2, env.fake.auditRequests)
	assertCursorAtEnd(t, path)
}

func TestSync_HookLeavesEventsThatCannotFitToTheFallbackSync(t *testing.T) {
	env := newSyncAllEnv(t, true)
	installFakeFallbackSync(t, env.home)
	env.fake.maxDetailsBytes = 10 * 1024
	cwd, err := currentCWD()
	require.NoError(t, err)
	path, err := transcriptPath("sess-1", cwd)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	content := append(toolResultsOfSizes(t, "sess-1", "x", 20*1024), longToolNameCall(t, "sess-1")...)
	require.NoError(t, os.WriteFile(path, content, 0o644))
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-1")

	_, err = env.exec("-R " + testHost + "/my-group/my-project --silent")
	require.NoError(t, err)

	assert.Zero(t, env.fake.eventsPosted, "the hook does not skip events that glab minder doctor would not hear of")
	assertCursorAt(t, "sess-1", 0)

	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	_, err = env.exec("--all")
	require.NoError(t, err)

	assert.Equal(t, 2, env.fake.eventsPosted)
	assert.Equal(t, 2, readStatus(t).EventsTooLarge, "the fallback sync records the events it skips")
	assertCursorAtEnd(t, path)
}

func TestAuditEvents_OutcomeOverride(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	events := auditEvents("codex", &sessionData{
		ToolResults: []toolResult{{CallID: "call_1", Outcome: "completed", Timestamp: at}},
	}, at)

	require.Len(t, events, 1)
	assert.Equal(t, eventToolResponse, events[0].EventName)
	assert.Equal(t, "completed", events[0].Details["outcome"], "agents that do not record success do not claim it")
}

func TestAuditEvents_ToolArgsAreObjects(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	events := auditEvents("codex", &sessionData{ToolCalls: []toolCall{
		{ID: "call_1", Name: "exec_command", Input: json.RawMessage(`"not json"`), Timestamp: at},
		{ID: "call_2", Name: "tool_search", Input: json.RawMessage(` [1, 2]`), Timestamp: at},
		{ID: "call_3", Name: "exec_command", Input: json.RawMessage(` {"cmd":"ls"}`), Timestamp: at},
		{ID: "call_4", Name: "exec_command", Input: json.RawMessage(`"curl https://u:Abc12345@example.com"`), Timestamp: at},
	}}, at)
	require.Len(t, events, 4)

	redacted := `{"input":"curl https://u:` + redact.Marker("url_password") + `@example.com"}`
	for i, want := range []string{`{"input":"not json"}`, `{"input":[1, 2]}`, `{"cmd":"ls"}`, redacted} {
		encoded, err := json.Marshal(events[i].Details["tool_args"])
		require.NoError(t, err)
		assert.JSONEq(t, want, string(encoded))
	}
}

func TestAuditEvents_CapsEncodedSize(t *testing.T) {
	t.Parallel()

	// Each of these encodes to more bytes than it takes: < > & become six
	// bytes as GitLab escapes them, and quotes, backslashes, and newlines two.
	escaped := strings.Repeat(`<a href="x">&\`+"\n", 400)
	require.Less(t, len(escaped), maxValueBytes, "small enough before encoding")
	arguments, err := json.Marshal(map[string]string{"contents": escaped})
	require.NoError(t, err)

	now := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	events := auditEvents("claude-code", &sessionData{
		Prompts:   []prompt{{ID: "u-1", Text: escaped + "é", Timestamp: now}},
		ToolCalls: []toolCall{{ID: "toolu_1", Name: "Write", Input: arguments, Timestamp: now}},
	}, now)
	require.Len(t, events, 2)

	content, ok := events[0].Details["content"].(string)
	require.True(t, ok)
	assert.LessOrEqual(t, encodedLen(content), maxValueBytes, "the prompt is capped on its encoded size")
	assert.True(t, utf8.ValidString(content))
	assert.Equal(t, true, events[0].Details["content_truncated"])
	assert.Equal(t, utf8.RuneCountInString(escaped)+1, events[0].Details["content_length"])
	assert.Equal(t, argumentsOmitted, events[1].Details["tool_args"], "the arguments are too large once encoded")

	for _, e := range events {
		assert.LessOrEqual(t, encodedLen(e.Details), 32*1024, "GitLab measures the encoded details")
	}
}

func TestTruncateEncoded(t *testing.T) {
	t.Parallel()

	got, truncated := truncateEncoded("short", 100)
	assert.Equal(t, "short", got)
	assert.False(t, truncated)

	got, truncated = truncateEncoded(strings.Repeat("é", 100), 52)
	assert.True(t, truncated)
	assert.Equal(t, strings.Repeat("é", 25), got, "two quotes plus 25 two-byte characters")

	got, truncated = truncateEncoded(strings.Repeat("<", 10), 32)
	assert.True(t, truncated)
	assert.Equal(t, strings.Repeat("<", 5), got, "each < encodes to six bytes")
}

func TestAuditEventElements(t *testing.T) {
	event := auditEventRequest{
		EventName:    eventToolInvoked,
		CloudEventID: "x",
		OccurredAt:   "2026-10-19T00:00:00Z",
		Details: map[string]any{
			"tool_name":       "Edit",
			"agent_initiated": true,
			"arguments": json.RawMessage(
				`{"edits":[{"old":"a","new":"b"},{"old":"c","new":"d"}],"flags":[1,2,3],"empty":{},"none":null}`,
			),
		},
	}

	// Gitlab::Json::StreamValidator counts 41 elements in a request with only this event.
	assert.Equal(t, 41, auditEventsRequestElements+auditEventElements(event))
}

func TestJSONElements(t *testing.T) {
	tests := []struct {
		json string
		want int
	}{
		{`1`, 0},
		{`{}`, 0},
		{`[]`, 0},
		{`{"a":null}`, 2},
		{`{"a":{}}`, 2},
		{`{"a":[1]}`, 3},
		{`{"a":[{}]}`, 3},
		{`[1,"s",true]`, 3},
		{`{"a":"s","b":1.5}`, 4},
	}
	for _, tt := range tests {
		var v any
		require.NoError(t, json.Unmarshal([]byte(tt.json), &v))
		assert.Equal(t, tt.want, jsonElements(v), tt.json)
	}
}

func TestAuditEvents_ResponseContent(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	data := &sessionData{
		ToolResults: []toolResult{
			{CallID: "toolu_1", Name: "Bash", Output: "PASS\nok  	./...", Timestamp: at},
			{CallID: "toolu_2", Name: "Read", IsError: true, Error: "File does not exist.", Output: "File does not exist.", Timestamp: at},
			{CallID: "toolu_3", Name: "Bash", Timestamp: at},
		},
		Responses: []llmResponse{
			{ID: "msg_1", Model: "claude-opus-5-5", Text: "Done — all passed.", FinishReason: "end_turn", Timestamp: at},
			{ID: "cursor:conv-1:0", UsageUnknown: true, Text: "Listing.", Timestamp: at},
		},
	}

	events := auditEvents("claude-code", data, at.Add(time.Hour))
	require.Len(t, events, 5)

	succeeded := events[0]
	assert.Equal(t, eventToolResponse, succeeded.EventName)
	assert.Equal(t, "PASS\nok  	./...", succeeded.Details["response_content"])
	assert.Equal(t, 15, succeeded.Details["response_length"])
	assert.Equal(t, 15, succeeded.Details["response_content_bytes"])
	assert.Equal(t, false, succeeded.Details["response_content_truncated"])
	assert.Equal(t, "success", succeeded.Details["outcome"])
	assert.Equal(t, "toolu_1", succeeded.Details["tool_call_id"])

	failed := events[1]
	assert.Equal(t, eventToolFailed, failed.EventName)
	assert.Equal(t, "File does not exist.", failed.Details["response_content"])
	assert.Equal(t, "File does not exist.", failed.Details["error_message"], "kept for the views that read it")
	assert.Equal(t, 20, failed.Details["response_length"])
	assert.Equal(t, 20, failed.Details["response_content_bytes"])
	assert.Equal(t, false, failed.Details["response_content_truncated"])

	empty := events[2]
	assert.Empty(t, empty.Details["response_content"], "a call without output says so")
	assert.Equal(t, 0, empty.Details["response_content_bytes"])

	response := events[3]
	assert.Equal(t, eventResponseReceived, response.EventName)
	assert.Equal(t, "Done — all passed.", response.Details["response_content"])
	assert.Equal(t, len("Done — all passed."), response.Details["response_content_bytes"], "bytes, not characters")
	assert.Equal(t, false, response.Details["response_content_truncated"])
	assert.Equal(t, "end_turn", response.Details["finish_reason"])
	assert.Equal(t, 0, response.Details["prompt_token_count"])
	assert.NotContains(t, response.Details, "response_length", "DAP's response events have no length")

	withoutUsage := events[4]
	assert.Equal(t, "Listing.", withoutUsage.Details["response_content"])
	assert.NotContains(t, withoutUsage.Details, "prompt_token_count", "an agent that records no usage sends none")
	assert.NotContains(t, withoutUsage.Details, "completion_token_count")
	assert.NotContains(t, withoutUsage.Details, "model_name")
	assert.NotContains(t, withoutUsage.Details, "finish_reason")
}

func TestAuditEvents_IDsAreUnchanged(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	data := &sessionData{
		Prompts:     []prompt{{ID: "u-1", Text: "run the tests", Timestamp: at}},
		ToolCalls:   []toolCall{{ID: "toolu_1", Name: "Bash", Timestamp: at}},
		ToolResults: []toolResult{{CallID: "toolu_1", Output: "ok", Timestamp: at}},
		Responses:   []llmResponse{{ID: "msg_1", Text: "Done.", Timestamp: at}},
	}

	events := auditEvents("claude-code", data, at)
	require.Len(t, events, 4)
	// The IDs earlier glab versions gave these events, so GitLab deduplicates
	// events synced before content was sent.
	assert.Equal(t, "7bae8543-93f4-8620-b882-5a8245c47d3a", events[0].CloudEventID)
	assert.Equal(t, "6f497e95-1ac0-808b-9ffe-f77bb69c1359", events[1].CloudEventID)
	assert.Equal(t, "c61df5af-a70c-8c8c-bcba-236742f092a3", events[2].CloudEventID)
	assert.Equal(t, "0501bde6-28fd-8065-a3b9-8b7dbf4ed6ed", events[3].CloudEventID)
}

func TestAuditEvents_ExcerptsLongContent(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	eventFor := func(t *testing.T, output string) auditEventRequest {
		t.Helper()
		events := auditEvents("claude-code", &sessionData{ToolResults: []toolResult{{CallID: "toolu_1", Output: output, Timestamp: at}}}, at)
		require.Len(t, events, 1)
		return events[0]
	}
	// Unique bytes at each end, so the test sees which bytes are kept.
	text := func(n int) string { return "H" + strings.Repeat("x", n-2) + "T" }

	t.Run("just under", func(t *testing.T) {
		t.Parallel()
		output := text(2*excerptBytes - 1)
		e := eventFor(t, output)
		assert.Equal(t, output, e.Details["response_content"])
		assert.Equal(t, false, e.Details["response_content_truncated"])
		assert.Equal(t, 2*excerptBytes-1, e.Details["response_content_bytes"])
	})

	t.Run("at", func(t *testing.T) {
		t.Parallel()
		output := text(2 * excerptBytes)
		e := eventFor(t, output)
		assert.Equal(t, output, e.Details["response_content"], "DAP keeps a field of twice the excerpt whole")
		assert.Equal(t, false, e.Details["response_content_truncated"])
		assert.Equal(t, 2*excerptBytes, e.Details["response_length"])
	})

	t.Run("over", func(t *testing.T) {
		t.Parallel()
		output := text(2*excerptBytes + 1)
		e := eventFor(t, output)
		want := output[:excerptBytes] + "\n...[1 bytes omitted]...\n" + output[excerptBytes+1:]
		assert.Equal(t, want, e.Details["response_content"])
		assert.True(t, strings.HasPrefix(want, "H") && strings.HasSuffix(want, "T"))
		assert.Equal(t, true, e.Details["response_content_truncated"])
		assert.Equal(t, 2*excerptBytes+1, e.Details["response_content_bytes"], "the size of the whole output")
		assert.Equal(t, 2*excerptBytes+1, e.Details["response_length"])
	})

	t.Run("far over", func(t *testing.T) {
		t.Parallel()
		output := text(1024 * 1024)
		e := eventFor(t, output)
		want := output[:excerptBytes] + "\n...[1032192 bytes omitted]...\n" + output[len(output)-excerptBytes:]
		assert.Equal(t, want, e.Details["response_content"])
		assert.Equal(t, 1024*1024, e.Details["response_content_bytes"])
		assert.LessOrEqual(t, encodedLen(e.Details), maxDetailsBytes)
	})
}

func TestExcerpt_DoesNotSplitCharacters(t *testing.T) {
	t.Parallel()

	// 8192 is not a multiple of 3, so both cut points fall inside a character.
	s := strings.Repeat("€", 6000)
	got := excerpt(s, excerptBytes)

	require.True(t, utf8.ValidString(got))
	head, tail, found := strings.Cut(got, "\n...[")
	require.True(t, found)
	_, tail, found = strings.Cut(tail, "]...\n")
	require.True(t, found)
	assert.Equal(t, strings.Repeat("€", 2730), head, "the character the cut falls in is left out of the start")
	assert.Equal(t, strings.Repeat("€", 2730), tail, "and out of the end")
	omitted := len(s) - len(head) - len(tail)
	assert.Equal(t, 3*540, omitted)
	assert.Contains(t, got, "\n...[1620 bytes omitted]...\n", "the marker counts the bytes left out")

	emoji := "a" + strings.Repeat("😀", 5000)
	got = excerpt(emoji, excerptBytes)
	require.True(t, utf8.ValidString(got))
	assert.True(t, strings.HasPrefix(got, "a"+strings.Repeat("😀", 2047)+"\n"))
	assert.True(t, strings.HasSuffix(got, "\n"+strings.Repeat("😀", 2048)))
}

func TestAuditEvents_ExcerptCountsCharacters(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	output := strings.Repeat("é", 2*excerptBytes)
	events := auditEvents("codex", &sessionData{ToolResults: []toolResult{{CallID: "call_1", Output: output, Timestamp: at}}}, at)
	require.Len(t, events, 1)

	assert.Equal(t, 2*excerptBytes, events[0].Details["response_length"], "characters")
	assert.Equal(t, 4*excerptBytes, events[0].Details["response_content_bytes"], "bytes")
	assert.Equal(t, true, events[0].Details["response_content_truncated"])
	content, ok := events[0].Details["response_content"].(string)
	require.True(t, ok)
	assert.True(t, utf8.ValidString(content))
}

func TestAuditEvents_ShortensContentToFitTheEvent(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	// Each < encodes to six bytes, so even the excerpt is too large.
	output := "start" + strings.Repeat("<", 20*excerptBytes) + "end"
	require.Greater(t, encodedLen(excerpt(output, excerptBytes)), maxDetailsBytes)
	events := auditEvents("claude-code", &sessionData{
		ToolResults: []toolResult{{CallID: "toolu_1", IsError: true, Error: strings.Repeat("<", 300), Output: output, Timestamp: at}},
		Responses:   []llmResponse{{ID: "msg_1", Text: strings.Repeat("\x01", 3*excerptBytes), Timestamp: at}},
	}, at)
	require.Len(t, events, 2)

	for _, e := range events {
		assert.LessOrEqual(t, encodedLen(e.Details), maxDetailsBytes, "the event fits")
		assert.Greater(t, encodedLen(e.Details), maxDetailsBytes-64, "with as much content as fits")
		assert.Equal(t, true, e.Details["response_content_truncated"])
		assert.Contains(t, e.Details["response_content"], " bytes omitted]...\n")
	}
	content, ok := events[0].Details["response_content"].(string)
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(content, "start<"))
	assert.True(t, strings.HasSuffix(content, "<end"))
	assert.Equal(t, len(output), events[0].Details["response_content_bytes"])
	assert.Len(t, events[0].Details["error_message"], errorMessageLimit)
}

func TestAuditEvents_DropsContentThatCannotFit(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 10, 9, 1, 0, 0, 0, time.UTC)
	events := auditEvents("claude-code", &sessionData{
		ToolResults: []toolResult{{CallID: strings.Repeat("<", maxDetailsBytes/6), Output: strings.Repeat("x", 100), Timestamp: at}},
	}, at)
	require.Len(t, events, 1)

	assert.Empty(t, events[0].Details["response_content"])
	assert.Equal(t, true, events[0].Details["response_content_truncated"])
	assert.Equal(t, 100, events[0].Details["response_content_bytes"])
}
