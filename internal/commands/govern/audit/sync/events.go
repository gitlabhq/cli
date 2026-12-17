package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policydecisions"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/redact"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// Event names and the content and token keys follow the audit events GitLab
// Duo Agent Platform records (duo_workflow_service/audit_events/event_types.py
// in gitlab-org/modelops/applied-ml/code-suggestions/ai-assist), so the audit
// event views show glab's events the same way. DAP records no tool outcome, so
// outcome, agent_initiated and duration_s follow GitLab's MCP server
// (ee/app/services/mcp/audit/capture_event_service.rb).
const (
	eventToolInvoked      = "ai_tool_invoked"
	eventToolResponse     = "ai_tool_response_received"
	eventToolFailed       = "ai_tool_execution_failed"
	eventUserInput        = "ai_user_input_received"
	eventResponseReceived = "ai_llm_response_received"
	// eventPolicyMatched is glab's own event, for a policy that matched a tool
	// call in the PreToolUse hook.
	eventPolicyMatched = "ai_tool_call_policy_matched"

	// GitLab rejects an event whose encoded details exceed 32 KiB (32,768
	// bytes), which makes it reject the whole batch. Large values are capped
	// below that, leaving room for the other details, and the details as a
	// whole are fitted to detailsMargin under the limit. Sizes are measured on
	// the JSON encoding, because escaping lengthens quotes, backslashes,
	// newlines, and the <, > and & that GitLab escapes.
	maxValueBytes   = 8 * 1024
	detailsMargin   = 512
	maxDetailsBytes = 32*1024 - detailsMargin
	// excerptBytes is how much of the start and of the end of a tool output
	// or response is kept when it is cut, as Duo Agent Platform does.
	excerptBytes = 8 * 1024
	// errorMessageLimit matches the MCP server's limit.
	errorMessageLimit = 255
)

var argumentsOmitted = map[string]string{"omitted": "arguments exceeded size limit"}

// eventList collects the audit events GitLab accepts, each with the agent's
// name.
type eventList struct {
	agentType string
	now       time.Time
	events    []auditEventRequest
}

func (l *eventList) add(name, cloudEventID string, at time.Time, details map[string]any) {
	if l.now.Sub(at) > gaig.MaxEventAge {
		dbg.Debugf("dropping %s event %s from %s, older than GitLab accepts", name, cloudEventID, at)
		return
	}
	details["agent_name"] = l.agentType
	event := auditEventRequest{
		EventName:    name,
		CloudEventID: cloudEventID,
		OccurredAt:   at.UTC().Format(time.RFC3339),
		Details:      details,
	}
	if text, ok := details["response_content"].(string); ok {
		event.responseContent = &text
	}
	fitDetails(details, event.responseContent, maxDetailsBytes)
	l.events = append(l.events, event)
}

// auditEvents returns the audit events for data. Each event's ID is derived
// from its source, so posting the same data again is deduplicated by GitLab.
func auditEvents(agentType string, data *sessionData, now time.Time) []auditEventRequest {
	events := eventList{agentType: agentType, now: now}
	add := func(name, id string, at time.Time, details map[string]any) {
		events.add(name, gaig.DeterministicUUID(id), at, details)
	}

	for _, p := range data.Prompts {
		text, truncated := truncateEncoded(p.Text, maxValueBytes)
		details := map[string]any{
			"input_type":     "message",
			"content":        text,
			"content_length": utf8.RuneCountInString(p.Text),
		}
		if truncated {
			details["content_truncated"] = true
		}
		add(eventUserInput, "prompt:"+p.ID, p.Timestamp, details)
	}
	for _, call := range data.ToolCalls {
		details := map[string]any{
			"tool_name":       call.Name,
			"agent_initiated": true,
			"outcome":         "pending",
			"tool_call_id":    call.ID,
		}
		if call.Namespace != "" {
			details["tool_namespace"] = call.Namespace
		}
		if call.Approval.Source != "" {
			details["approval_source"] = call.Approval.Source
		}
		if call.Approval.Scope != "" {
			details["approval_scope"] = call.Approval.Scope
		}
		if arguments := cappedArguments(call.Input); arguments != nil {
			details["tool_args"] = arguments
		}
		// The ID is the tool call ID alone, as before results were recorded,
		// so calls synced by an earlier glab version are not duplicated.
		add(eventToolInvoked, call.ID, call.Timestamp, details)
	}
	for _, r := range data.ToolResults {
		name, outcome := eventToolResponse, "success"
		details := map[string]any{"agent_initiated": true, "tool_call_id": r.CallID}
		if r.IsError {
			name, outcome = eventToolFailed, "error"
			details["error_message"], _ = truncateRunes(r.Error, errorMessageLimit)
		}
		if r.Outcome != "" {
			outcome = r.Outcome
		}
		details["outcome"] = outcome
		if r.Name != "" {
			details["tool_name"] = r.Name
		}
		if r.Namespace != "" {
			details["tool_namespace"] = r.Namespace
		}
		if r.Duration > 0 {
			details["duration_s"] = r.Duration.Seconds()
		}
		details["response_content"] = r.Output
		details["response_length"] = utf8.RuneCountInString(r.Output)
		add(name, r.CallID+":result", r.Timestamp, details)
	}
	for _, r := range data.Responses {
		details := map[string]any{"response_content": r.Text}
		if !r.UsageUnknown {
			details["prompt_token_count"] = r.Usage.InputTokens
			details["completion_token_count"] = r.Usage.OutputTokens
		}
		if r.Model != "" {
			details["model_name"] = r.Model
		}
		if r.FinishReason != "" {
			details["finish_reason"] = r.FinishReason
		}
		if r.Usage.CacheReadInputTokens > 0 {
			details["cache_read_input_tokens"] = r.Usage.CacheReadInputTokens
		}
		if r.Usage.CacheCreationInputTokens > 0 {
			details["cache_creation_input_tokens"] = r.Usage.CacheCreationInputTokens
		}
		add(eventResponseReceived, "response:"+r.ID, r.Timestamp, details)
	}
	return events.events
}

// policyDecisionEvents returns an audit event for each policy match that the
// PreToolUse hook recorded. A record without a valid ID is skipped, because
// GitLab would reject the batch that holds it.
func policyDecisionEvents(agentType string, records []policydecisions.Record, now time.Time) []auditEventRequest {
	events := eventList{agentType: agentType, now: now}
	for _, r := range records {
		if err := uuid.Validate(r.EventID); err != nil {
			dbg.Debugf("skipping a policy decision with an invalid ID %q: %v", r.EventID, err)
			continue
		}
		details := map[string]any{
			"policy_id":       r.PolicyID,
			"policy_version":  r.PolicyVersion,
			"policy_name":     r.PolicyName,
			"policy_mode":     r.Mode,
			"policy_decision": r.Decision,
			"rule_index":      r.RuleIndex,
			"tool_name":       r.ToolName,
			"target":          r.Target,
		}
		optional := map[string]string{
			"policy_action":  r.Action,
			"tool_call_id":   r.ToolUseID,
			"file_operation": r.FileOperation,
			"mcp_server":     r.MCPServer,
			"mcp_tool":       r.MCPTool,
			"input":          redact.Secrets(r.Input),
		}
		for key, value := range optional {
			if value != "" {
				details[key] = value
			}
		}
		if r.InputTruncated {
			details["input_truncated"] = true
		}
		events.add(eventPolicyMatched, r.EventID, r.Time, details)
	}
	return events.events
}

// fitDetails fits details into limit encoded bytes where it can: the
// response content is cut from response, the full text, and if that is not
// enough, the tool arguments are omitted and the prompt and the policy match
// input are emptied.
func fitDetails(details map[string]any, response *string, limit int) {
	if response != nil {
		setResponseContent(details, *response, limit)
	}
	if encodedLen(details) > limit {
		if _, ok := details["tool_args"]; ok {
			details["tool_args"] = argumentsOmitted
		}
		if _, ok := details["content"]; ok {
			details["content"], details["content_truncated"] = "", true
		}
		if _, ok := details["input"]; ok {
			details["input"], details["input_truncated"] = "", true
		}
	}
}

// setResponseContent sets the response content details for text. Text over
// twice excerptBytes keeps only its first and last excerptBytes, and less if
// the details would still be over limit, so that the event is sent with less
// of its content rather than not at all.
func setResponseContent(details map[string]any, text string, limit int) {
	details["response_content_bytes"] = len(text)
	details["response_content"] = ""
	// false encodes longer than true, so the budget holds either.
	details["response_content_truncated"] = false
	budget := limit - encodedLen(details) + encodedLen("")
	content := excerpt(text, excerptBytes)
	if encodedLen(content) > budget {
		// The encoded excerpt grows with keep, apart from the digits of the
		// marker's count, so binary search finds about the largest that fits.
		// Only a keep that was checked is used, so the result always fits.
		lo, hi := 0, excerptBytes
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if encodedLen(excerpt(text, mid)) <= budget {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		content = excerpt(text, lo)
		if encodedLen(content) > budget {
			content = ""
		}
	}
	details["response_content"] = content
	details["response_content_truncated"] = content != text
}

// excerpt returns s, or if it is longer than twice keep bytes, its first and
// last keep bytes, without splitting a character, and a marker between them
// that says how many bytes it leaves out, in the format Duo Agent Platform
// uses.
func excerpt(s string, keep int) string {
	if len(s) <= 2*keep {
		return s
	}
	head := s[:runeStart(s, keep)]
	tailStart := len(s) - keep
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	tail := s[tailStart:]
	return fmt.Sprintf("%s\n...[%d bytes omitted]...\n%s", head, len(s)-len(head)-len(tail), tail)
}

// runeStart returns cut, or if it is in the middle of a character in s, the
// start of that character.
func runeStart(s string, cut int) int {
	for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return cut
}

// cappedArguments returns a tool call's arguments with their secrets
// redacted, or a marker when they are too large or not valid JSON. The size is
// checked before redaction. Arguments that redaction lengthens past GitLab's
// limit are omitted by the check on the whole event. DAP's tool_args is an
// object, so other values are wrapped in one.
func cappedArguments(input json.RawMessage) any {
	if len(input) == 0 || string(input) == "null" {
		return nil
	}
	if !json.Valid(input) || encodedLen(input) > maxValueBytes {
		return argumentsOmitted
	}
	redacted := redact.JSON(input)
	if trimmed := bytes.TrimSpace(redacted); trimmed[0] != '{' {
		return map[string]json.RawMessage{"input": trimmed}
	}
	return redacted
}

// encodedLen returns the length of v encoded as JSON with <, > and & escaped,
// as GitLab measures it, or a length over every limit if v cannot be encoded.
func encodedLen(v any) int {
	encoded, err := json.Marshal(v) //nolint:forbidigo // measuring, not output
	if err != nil {
		// Over any limit, with room for callers to add to it without overflowing.
		return math.MaxInt / 2
	}
	return len(encoded)
}

// auditEventsRequestElements is the number of JSON elements an
// auditEventsRequest has before its events: the request object and its two
// members.
const auditEventsRequestElements = 5

// auditEventsRequestBytes is the most bytes an auditEventsRequest takes
// without its events: {"session_id":N,"events":[]} with the largest N.
const auditEventsRequestBytes = 64

// auditEventElements returns the number of JSON elements event adds to a
// request, or a number over every limit if it cannot be encoded.
func auditEventElements(event auditEventRequest) int {
	encoded, err := json.Marshal(event) //nolint:forbidigo // measuring, not output
	if err != nil {
		return math.MaxInt / 2
	}
	var v any
	if err := json.Unmarshal(encoded, &v); err != nil {
		return math.MaxInt / 2
	}
	return 1 + jsonElements(v)
}

// jsonElements counts the elements in v the way GitLab's JSON validation
// does: two for each object member and one for each array item, plus the
// elements in each value.
func jsonElements(v any) int {
	n := 0
	switch v := v.(type) {
	case map[string]any:
		for _, child := range v {
			n += 2 + jsonElements(child)
		}
	case []any:
		for _, child := range v {
			n += 1 + jsonElements(child)
		}
	}
	return n
}

// truncateEncoded shortens s, without splitting a character, until its JSON
// encoding is at most limit bytes, and reports whether it did.
func truncateEncoded(s string, limit int) (string, bool) {
	if encodedLen(s) <= limit {
		return s, false
	}
	// The encoded length only grows as the cut moves right, so the longest
	// prefix that fits is found by binary search.
	lo, hi := 0, len(s)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if encodedLen(s[:runeStart(s, mid)]) <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return s[:runeStart(s, lo)], true
}

// truncateRunes shortens s to at most limit characters, and reports whether
// it did.
func truncateRunes(s string, limit int) (string, bool) {
	if utf8.RuneCountInString(s) <= limit {
		return s, false
	}
	return string([]rune(s)[:limit]), true
}
