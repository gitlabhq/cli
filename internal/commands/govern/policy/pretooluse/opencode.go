package pretooluse

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/toolcallmatcher"
)

const (
	openCodeShellTool = "shell"
	openCodePatchTool = "patch"
)

var openCodeFileOperations = map[string]string{
	"read":  toolcallmatcher.OperationRead,
	"grep":  toolcallmatcher.OperationRead,
	"write": toolcallmatcher.OperationWrite,
	"edit":  toolcallmatcher.OperationEdit,
}

// openCodeEvent is what the glab plugin for OpenCode writes for a
// tool.execute.before hook. Directory is the folder of the OpenCode session,
// which OpenCode resolves relative file paths from.
type openCodeEvent struct {
	Tool      string          `json:"tool"`
	Input     json.RawMessage `json:"input"`
	Directory string          `json:"directory"`
}

type openCodeInput struct {
	Command   string `json:"command"`
	Workdir   string `json:"workdir"`
	Path      string `json:"path"`
	PatchText string `json:"patchText"`
}

// openCodeOutput is what the plugin reads. It refuses the call with Message
// when Decision is deny.
type openCodeOutput struct {
	Decision string `json:"decision"`
	Message  string `json:"message"`
}

// readOpenCodeRequest returns nil, and no error, for a call no rule reads.
func readOpenCodeRequest(r io.Reader) (*request, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("could not read the hook event: %w", err)
	}
	var event openCodeEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return nil, fmt.Errorf("could not parse the hook event: %w", err)
	}
	_, isFileTool := openCodeFileOperations[event.Tool]
	if (event.Tool != openCodeShellTool && event.Tool != openCodePatchTool && !isFileTool) || len(event.Input) == 0 {
		return nil, nil
	}
	var input openCodeInput
	if err := json.Unmarshal(event.Input, &input); err != nil {
		return nil, fmt.Errorf("could not parse the %s tool input: %w", event.Tool, err)
	}
	dir, err := workingDir(event.Directory)
	if err != nil {
		return nil, err
	}

	req := &request{cwd: dir, projectDir: dir, toolName: event.Tool}
	switch event.Tool {
	case openCodeShellTool:
		if input.Command == "" {
			return nil, nil
		}
		if input.Workdir != "" {
			req.cwd = absolutePath(input.Workdir, dir)
		}
		req.calls = []toolcallmatcher.Call{{Target: toolcallmatcher.TargetCommand, Commands: toolcallmatcher.CommandForms(input.Command)}}
	case openCodePatchTool:
		req.calls = patchCalls(input.PatchText, dir)
	default:
		if input.Path != "" {
			req.calls = []toolcallmatcher.Call{fileCall(openCodeFileOperations[event.Tool], input.Path, dir)}
		}
	}
	if len(req.calls) == 0 {
		return nil, nil
	}
	return req, nil
}

func absolutePath(path, dir string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}

func fileCall(operation, path, dir string) toolcallmatcher.Call {
	return toolcallmatcher.Call{
		Target:        toolcallmatcher.TargetFile,
		FileOperation: operation,
		FilePaths:     toolcallmatcher.FilePathForms(path, dir),
	}
}

// patchCalls reads only the file headers of an OpenCode patch, the way
// OpenCode finds the files to change. A header OpenCode would reject still
// gets checked, which can only refuse more.
func patchCalls(patch, dir string) []toolcallmatcher.Call {
	var calls []toolcallmatcher.Call
	var updated string
	for line := range strings.Lines(patch) {
		line = trimPatchSpace(line)
		if path, ok := patchPath(line, "*** Add File:"); ok {
			calls = append(calls, fileCall(toolcallmatcher.OperationWrite, path, dir))
		}
		if path, ok := patchPath(line, "*** Delete File:"); ok {
			calls = append(calls, fileCall(toolcallmatcher.OperationDelete, path, dir))
		}
		if path, ok := patchPath(line, "*** Update File:"); ok {
			calls = append(calls, fileCall(toolcallmatcher.OperationEdit, path, dir))
			updated = path
		}
		// A move removes the updated file from where it was.
		if path, ok := patchPath(line, "*** Move to:"); ok {
			if updated != "" {
				calls = append(calls, fileCall(toolcallmatcher.OperationDelete, updated, dir))
			}
			calls = append(calls, fileCall(toolcallmatcher.OperationWrite, path, dir))
		}
	}
	return calls
}

func patchPath(line, header string) (string, bool) {
	path, ok := strings.CutPrefix(line, header)
	path = trimPatchSpace(path)
	return path, ok && path != ""
}

// trimPatchSpace trims at least what OpenCode trims from a patch line with
// JavaScript's trim, which also removes a byte order mark. Trimming less
// would let a header hide a file from the hook.
func trimPatchSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' })
}

// openCodeOutputFor blocks a call that a policy asks about too, because
// OpenCode cannot ask the developer from tool.execute.before, and letting the
// call run would ignore the policy.
func openCodeOutputFor(toolName string, verdict toolcallmatcher.Verdict) *openCodeOutput {
	deciding := verdict.Deciding()
	policies := policyNames(deciding)
	switch verdict.Decision {
	case toolcallmatcher.DecisionDeny:
		return &openCodeOutput{
			Decision: toolcallmatcher.DecisionDeny,
			Message:  withMessages("Blocked by "+policies, deciding),
		}
	case toolcallmatcher.DecisionAsk:
		return &openCodeOutput{
			Decision: toolcallmatcher.DecisionDeny,
			Message:  withMessages(fmt.Sprintf("Blocked, because %s needs the developer to confirm this %s call, and glab cannot ask in OpenCode", policies, toolName), deciding),
		}
	default:
		return nil
	}
}
