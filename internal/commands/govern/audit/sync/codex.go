package sync

import (
	"bufio"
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
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/fallbacksync"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// codex syncs Codex sessions, which its Stop hook records and the scheduled
// job also finds by scanning Codex's rollout files. Their transcript locator
// is the rollout path.
type codex struct{}

func (codex) name() string { return "codex" }

func (codex) sessionID() string {
	id, _ := hookSession("codex")
	return id
}

// current opens the rollout that the Stop hook passed. Subagent threads are
// skipped, as discover skips them.
func (codex) current(sessionID string) (transcript, string, error) {
	_, path := hookSession("codex")
	meta, err := readCodexSessionMeta(path)
	if err != nil {
		return nil, "", err
	}
	if meta.ParentThreadID != "" {
		return nil, "", errors.New("codex subagent threads are not synced")
	}
	// Discovery keys the session by this ID, so a different one would sync
	// it twice.
	if meta.ID != sessionID {
		return nil, "", fmt.Errorf("the Codex hook passed session %s for rollout %s", sessionID, meta.ID)
	}
	return codexTranscript{sessionID: sessionID, path: path}, path, nil
}

func (codex) recorded(sessionID, path string) (transcript, string, error) {
	return codexTranscript{sessionID: sessionID, path: path}, path, nil
}

func (codex) canForget(src transcript, _ time.Time) (bool, error) {
	t, ok := src.(codexTranscript)
	if !ok {
		return false, fmt.Errorf("unexpected Codex transcript type %T", src)
	}
	return fileDeleted(t.path)
}

func (codex) resumedSince(ctx context.Context, src transcript, completedAt time.Time) (bool, error) {
	return activeSince(ctx, src, completedAt)
}

func (codex) pausedReason() (string, error) {
	return discoveryPausedReason("codex")
}

// codexSessionsDir is where Codex writes rollouts. CODEX_HOME is followed only
// when the scheduled job itself has it, which launchd and systemd jobs
// usually do not.
func codexSessionsDir() (string, error) {
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return filepath.Join(home, "sessions"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codex", "sessions"), nil
}

// codexSessionMeta is the payload of the first line of a rollout.
type codexSessionMeta struct {
	ID             string `json:"id"`
	HistoryMode    string `json:"history_mode"`
	Timestamp      string `json:"timestamp"`
	CWD            string `json:"cwd"`
	ParentThreadID string `json:"parent_thread_id"`
	Git            *struct {
		RepositoryURL string `json:"repository_url"`
	} `json:"git"`
}

func (codex) discover(_ context.Context, known func(string) bool) ([]discoveredSession, error) {
	root, err := codexSessionsDir()
	if err != nil {
		return nil, err
	}
	var found []discoveredSession
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == root {
			return filepath.SkipAll
		}
		if err != nil && path == root {
			return err
		}
		if err != nil {
			// One unreadable directory must not stop discovery of the others.
			dbg.Debugf("skipping %s: %v", path, err)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), "rollout-") || filepath.Ext(d.Name()) != ".jsonl" {
			return nil
		}
		meta, err := readCodexSessionMeta(path)
		if err != nil {
			// One unreadable rollout must not stop discovery of the others.
			dbg.Debugf("skipping %s: %v", path, err)
			return nil
		}
		if meta.ID == "" || known(meta.ID) {
			return nil
		}
		// Subagent threads are not synced in this version.
		if meta.ParentThreadID != "" {
			return nil
		}
		s := discoveredSession{id: meta.ID, locator: path, dir: meta.CWD}
		if meta.Git != nil {
			s.remote = meta.Git.RepositoryURL
		}
		found = append(found, s)
		return nil
	})
	return found, err
}

func readCodexSessionMeta(path string) (*codexSessionMeta, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	line, err := bufio.NewReaderSize(f, 1024*1024).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var first struct {
		Type    string           `json:"type"`
		Payload codexSessionMeta `json:"payload"`
	}
	if err := json.Unmarshal(line, &first); err != nil {
		return nil, err
	}
	if first.Type != "session_meta" {
		return nil, fmt.Errorf("%s does not start with session metadata", path)
	}
	return &first.Payload, nil
}

// codexTranscript is a Codex rollout. Its cursor is a byte offset.
type codexTranscript struct {
	sessionID string
	path      string
}

func (t codexTranscript) String() string { return t.path }

func (t codexTranscript) read(_ context.Context, cursor int64) (*sessionData, int64, error) {
	if _, err := os.Stat(t.path); errors.Is(err, fs.ErrNotExist) {
		return nil, cursor, errTranscriptNotFound
	}
	// The history mode is only on the first line, and decides where prompts
	// are recorded.
	meta, err := readCodexSessionMeta(t.path)
	if err != nil {
		return nil, cursor, err
	}
	r := codexReader{
		sessionID: t.sessionID,
		paginated: meta.HistoryMode == "paginated",
		data:      &sessionData{},
		goalFound: cursor > 0,
		calls:     map[string]toolCall{},
	}
	if cursor > 0 {
		if r.cwd, err = codexFolderAt(t.path, cursor); err != nil {
			return nil, cursor, err
		}
		if r.cwd == "" {
			r.cwd = unknownFolder
		}
	}
	offset, err := scanJSONL(t.path, cursor, r.parseLine)
	return r.data, offset, err
}

// codexFolderAt returns the folder in effect at offset, a line boundary, in
// the rollout at path: that of the last turn_context line before it, or of the
// session_meta line. It reads backwards from offset, because the turn that is
// in progress usually started shortly before, and returns "" when it does not
// find one within maxCodexFolderReadBack.
func codexFolderAt(path string, offset int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	// A cursor past the end of a rollout that was replaced reads no entries,
	// so it needs no folder either.
	return codexFolderBefore(f, min(offset, info.Size()), maxCodexFolderReadBack)
}

const (
	// maxCodexFolderReadBack bounds how far back codexFolderAt reads, so that
	// a rollout with huge lines, such as compacted history or images, cannot
	// hold up a hook.
	maxCodexFolderReadBack = 64 << 20
	// maxCodexFolderLine is longer than any turn_context or session_meta line,
	// so longer lines are skipped without reading them again.
	maxCodexFolderLine = 1 << 20
)

// codexFolderBefore finds the folder in effect at end in r, reading back at
// most maxReadBack bytes. It finds each line's start by scanning backwards
// for newlines once, and reads only lines short enough to set a folder, so
// its cost grows with the bytes it reads back, however long the lines are.
func codexFolderBefore(r io.ReaderAt, end, maxReadBack int64) (string, error) {
	limit := max(0, end-maxReadBack)
	check := func(start, stop int64) (string, error) {
		if stop <= start || stop-start > maxCodexFolderLine {
			return "", nil
		}
		line := make([]byte, stop-start)
		if _, err := r.ReadAt(line, start); err != nil {
			return "", err
		}
		return codexLineFolder(line), nil
	}

	const chunkSize = 64 * 1024
	chunk := make([]byte, chunkSize)
	// lineEnd is where the line being looked for ends: at its newline, or at
	// end for a last line that has none.
	lineEnd := end
	for pos := end; pos > limit; {
		n := min(chunkSize, pos-limit)
		pos -= n
		if _, err := r.ReadAt(chunk[:n], pos); err != nil {
			return "", err
		}
		for i := int(n); ; {
			nl := bytes.LastIndexByte(chunk[:i], '\n')
			if nl < 0 {
				break
			}
			dir, err := check(pos+int64(nl)+1, lineEnd)
			if dir != "" || err != nil {
				return dir, err
			}
			lineEnd, i = pos+int64(nl), nl
		}
	}
	if limit > 0 {
		return "", nil
	}
	return check(0, lineEnd)
}

// codexLineFolder returns the folder a turn_context or session_meta line sets.
func codexLineFolder(line []byte) string {
	if !bytes.Contains(line, []byte(`"turn_context"`)) && !bytes.Contains(line, []byte(`"session_meta"`)) {
		return ""
	}
	var entry struct {
		Type    string `json:"type"`
		Payload struct {
			CWD string `json:"cwd"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &entry) != nil || (entry.Type != "turn_context" && entry.Type != "session_meta") {
		return ""
	}
	return cleanCWD(entry.Payload.CWD)
}

func (t codexTranscript) lastActivity(context.Context) (time.Time, error) {
	return fileModTime(t.path)
}

func (t codexTranscript) checksum(context.Context) (string, error) {
	return sha256File(t.path)
}

// codexToolNames names the response items that are tool calls but carry no
// name of their own.
var codexToolNames = map[string]string{
	"local_shell_call": "shell",
	"web_search_call":  "web_search",
	"tool_search_call": "tool_search",
}

// codexReader collects session data from rollout lines.
type codexReader struct {
	sessionID string
	// paginated rollouts do not record user_message events, so prompts come
	// from user message items instead.
	paginated bool
	data      *sessionData
	goalFound bool
	calls     map[string]toolCall
	model     string
	// text is the assistant text since the last token count, which follows
	// the response it counts.
	text string
	// cwd is the folder of the current turn, from the session_meta and
	// turn_context lines, or for a read that starts mid-rollout, from the last
	// of them before the cursor, or unknownFolder if that is not found.
	cwd string
}

type codexLine struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		CallID    string          `json:"call_id"`
		Name      string          `json:"name"`
		Namespace string          `json:"namespace"`
		Role      string          `json:"role"`
		Message   string          `json:"message"`
		Model     string          `json:"model"`
		Arguments json.RawMessage `json:"arguments"`
		Input     string          `json:"input"`
		Output    json.RawMessage `json:"output"`
		Action    json.RawMessage `json:"action"`
		Content   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Info *struct {
			LastTokenUsage struct {
				InputTokens       int `json:"input_tokens"`
				CachedInputTokens int `json:"cached_input_tokens"`
				OutputTokens      int `json:"output_tokens"`
			} `json:"last_token_usage"`
		} `json:"info"`
		CLIVersion string `json:"cli_version"`
		CWD        string `json:"cwd"`
	} `json:"payload"`
}

func (r *codexReader) parseLine(line []byte, lineOffset int64) {
	var entry codexLine
	if json.Unmarshal(line, &entry) != nil {
		return
	}
	ts, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
	if err != nil {
		ts = time.Now()
	}
	p := entry.Payload
	lineID := fmt.Sprintf("codex:%s:%d", r.sessionID, lineOffset)

	switch entry.Type {
	case "session_meta":
		r.data.StartedAt = ts
		r.data.AgentVersion = p.CLIVersion
		r.setCWD(p.CWD)
	case "turn_context":
		r.model = p.Model
		r.setCWD(p.CWD)
	case "event_msg":
		switch p.Type {
		case "user_message":
			// user_message events hold the prompt as typed, unlike user
			// message items, which also carry injected instructions.
			r.addPrompt(lineID, strings.TrimSpace(p.Message), ts)
		case "token_count":
			if p.Info == nil {
				return
			}
			u := p.Info.LastTokenUsage
			r.data.Responses = append(r.data.Responses, llmResponse{
				ID:        lineID,
				Model:     r.model,
				Usage:     tokenUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, CacheReadInputTokens: u.CachedInputTokens},
				Text:      r.text,
				Timestamp: ts,
				CWD:       r.cwd,
			})
			r.text = ""
		}
	case "response_item":
		r.parseResponseItem(p.Type, entry, lineID, ts)
	}
}

func (r *codexReader) parseResponseItem(itemType string, entry codexLine, lineID string, ts time.Time) {
	p := entry.Payload
	switch itemType {
	case "message":
		if p.Role == "assistant" {
			for _, c := range p.Content {
				if c.Type == "output_text" {
					r.text = joinLines(r.text, c.Text)
				}
			}
			return
		}
		if !r.paginated || p.Role != "user" {
			return
		}
		for _, c := range p.Content {
			// Injected context is XML-tagged or the AGENTS.md instructions.
			if c.Type == "input_text" && !strings.HasPrefix(c.Text, "# AGENTS.md") {
				r.addPrompt(lineID, strings.TrimSpace(c.Text), ts)
				return
			}
		}
	case "function_call", "custom_tool_call", "local_shell_call", "web_search_call", "tool_search_call":
		namespace := codexNamespace(p.Namespace)
		name := codexToolName(namespace, p.Name)
		if fixed, ok := codexToolNames[itemType]; ok {
			name = fixed
		}
		id := p.CallID
		if id == "" {
			id = p.ID
		}
		if id == "" {
			return
		}
		input := codexArguments(p.Arguments, p.Input, p.Action)
		call := toolCall{
			ID: id, Name: name, Namespace: namespace,
			Input: input, Timestamp: ts, CWD: r.callCWD(input),
		}
		r.calls[id] = call
		r.data.ToolCalls = append(r.data.ToolCalls, call)
	case "function_call_output", "custom_tool_call_output":
		// Codex does not record whether a call succeeded.
		result := toolResult{CallID: p.CallID, Outcome: "completed", Output: codexOutput(p.Output), Timestamp: ts, CWD: r.cwd}
		if call, ok := r.calls[p.CallID]; ok {
			result.Name = call.Name
			result.Namespace = call.Namespace
			result.Duration = ts.Sub(call.Timestamp)
			result.CWD = call.CWD
		}
		r.data.ToolResults = append(r.data.ToolResults, result)
	}
}

func (r *codexReader) addPrompt(id, text string, ts time.Time) {
	if text == "" || skipPrompt(text) {
		return
	}
	r.data.Prompts = append(r.data.Prompts, prompt{ID: id, Text: text, Timestamp: ts, CWD: r.cwd})
	if !r.goalFound {
		r.data.Goal = goalFromText(text)
		r.goalFound = true
	}
}

func (r *codexReader) setCWD(cwd string) {
	if cwd != "" {
		r.cwd = cleanCWD(cwd)
	}
}

// callCWD returns the folder a tool call ran in: a shell call's working
// directory, which can be relative to the turn's folder, or the turn's folder.
func (r *codexReader) callCWD(input json.RawMessage) string {
	var args struct {
		Workdir          string `json:"workdir"`
		WorkingDirectory string `json:"working_directory"`
	}
	// Free-text and other non-object inputs name no working directory.
	_ = json.Unmarshal(input, &args)
	dir := cmp.Or(args.Workdir, args.WorkingDirectory)
	switch {
	case dir == "":
		return r.cwd
	case filepath.IsAbs(dir):
		return cleanCWD(dir)
	case r.cwd == "" || r.cwd == unknownFolder:
		return r.cwd
	default:
		return filepath.Join(r.cwd, dir)
	}
}

// codexNamespace drops the trailing `__` separator older rollouts add, so both
// rollout shapes send the same namespace. Only the separator goes, so a server
// name ending in `_` keeps it. A namespace of only underscores becomes empty.
func codexNamespace(namespace string) string {
	if strings.Trim(namespace, "_") == "" {
		return ""
	}
	return strings.TrimSuffix(namespace, "__")
}

// codexToolName qualifies a tool name with its namespace the way Codex names
// MCP tools for the model, `mcp__<server>__<tool>`. Built-in tools have no
// namespace and keep their bare name. The namespace must already be
// normalized by codexNamespace.
func codexToolName(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "__" + name
}

// codexArguments returns a tool call's arguments as JSON: function call
// arguments are a string that holds JSON, tool search arguments are a JSON
// value, custom tool input is free text, and shell and web search calls carry
// an action object.
func codexArguments(arguments json.RawMessage, input string, action json.RawMessage) json.RawMessage {
	var text string
	isString := json.Unmarshal(arguments, &text) == nil
	switch {
	case isString && text != "" && json.Valid([]byte(text)):
		return json.RawMessage(text)
	case isString && text != "":
		return marshalString(text)
	case !isString && len(arguments) > 0 && string(arguments) != "null":
		return arguments
	case input != "":
		encoded, err := json.Marshal(map[string]string{"input": input}) //nolint:forbidigo // not output
		if err != nil {
			return nil
		}
		return encoded
	default:
		return action
	}
}

// codexOutput returns the text of a tool call's output, which is a string or a
// list of content items.
func codexOutput(output json.RawMessage) string {
	var text string
	if len(output) == 0 || json.Unmarshal(output, &text) == nil {
		return text
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(output, &items); err != nil {
		dbg.Debugf("skipping a Codex tool output that is neither text nor content items: %v", err)
		return ""
	}
	var b strings.Builder
	for _, item := range items {
		if item.Type == "input_text" || item.Type == "output_text" {
			b.WriteString(item.Text)
		}
	}
	return b.String()
}

func marshalString(s string) json.RawMessage {
	encoded, err := json.Marshal(s) //nolint:forbidigo // not output
	if err != nil {
		return nil
	}
	return encoded
}

// discoveryPausedReason pauses an agent that setup no longer enables.
func discoveryPausedReason(agent string) (string, error) {
	enabled, err := fallbacksync.DiscoveredAgents()
	if err != nil {
		return "", err
	}
	if slices.Contains(enabled, agent) {
		return "", nil
	}
	return fmt.Sprintf("%s is not enabled; run 'glab minder setup --agents %s' to enable it", agent, agent), nil
}
