//go:build !integration

package toolcallmatcher

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
)

type policyVector struct {
	Command   string `json:"command"`
	Operation string `json:"operation"`
	Path      string `json:"path"`
	Server    string `json:"server"`
	Tool      string `json:"tool"`
	Input     string `json:"input"`
	Matches   bool   `json:"matches"`
}

type policyVectors struct {
	Target          string         `json:"target"`
	BlockedPatterns []string       `json:"blocked_patterns"`
	Operations      []string       `json:"operations"`
	PathPatterns    []string       `json:"path_patterns"`
	ServerPatterns  []string       `json:"server_patterns"`
	ToolPatterns    []string       `json:"tool_patterns"`
	InputPatterns   []string       `json:"input_patterns"`
	Vectors         []policyVector `json:"vectors"`
}

func (vectors policyVectors) rule() policysnapshot.Rule {
	return policysnapshot.Rule{
		Target:          vectors.Target,
		BlockedPatterns: vectors.BlockedPatterns,
		Operations:      vectors.Operations,
		PathPatterns:    vectors.PathPatterns,
		ServerPatterns:  vectors.ServerPatterns,
		ToolPatterns:    vectors.ToolPatterns,
		InputPatterns:   vectors.InputPatterns,
	}
}

func (vector policyVector) subject() string {
	switch {
	case vector.Command != "":
		return vector.Command
	case vector.Path != "":
		return vector.Operation + " " + vector.Path
	default:
		return vector.Server + " " + vector.Tool + " " + vector.Input
	}
}

func readJSON(tb testing.TB, path string, into any) {
	tb.Helper()
	encoded, err := os.ReadFile(path)
	require.NoError(tb, err)
	require.NoError(tb, json.Unmarshal(encoded, into))
}

func readVectors(tb testing.TB, path string) policyVectors {
	tb.Helper()
	var vectors policyVectors
	readJSON(tb, path, &vectors)
	if vectors.Target == "" {
		vectors.Target = TargetCommand
	}
	return vectors
}

func vectorPaths(tb testing.TB) []string {
	tb.Helper()
	paths, err := filepath.Glob("testdata/*policy_*_vectors.json")
	require.NoError(tb, err)
	require.NotEmpty(tb, paths)
	return paths
}

func TestDecide_MatchesTheVectors(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the vectors use Unix absolute paths, which are relative on Windows")
	}

	for _, foldCase := range []bool{false, true} {
		for _, path := range vectorPaths(t) {
			name := fmt.Sprintf("%s/foldcase=%t", filepath.Base(path), foldCase)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				vectors := readVectors(t, path)
				assertVectors(t, name, policyWith("Vectors", "enforce", "block", "Blocked", vectors.rule()), DecisionDeny, vectors.Target, vectors.Vectors, foldCase)
			})
		}
	}
}

// catalogEntry is a preset of the tool call policy catalog. testdata/catalog
// is a copy of gems/gitlab-policy-store/lib/gitlab/policy_store/tool_call_catalog
// in gitlab-org/gitlab, where each vector's matches is what glab enforces.
type catalogEntry struct {
	ID      string         `json:"id"`
	Value   policyVectors  `json:"value"`
	Action  string         `json:"action"`
	Message string         `json:"message"`
	Vectors []policyVector `json:"vectors"`
}

func TestDecide_MatchesTheCatalogVectors(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the vectors use Unix absolute paths, which are relative on Windows")
	}
	paths, err := filepath.Glob("testdata/catalog/*.json")
	require.NoError(t, err)
	require.NotEmpty(t, paths)

	for _, foldCase := range []bool{false, true} {
		for _, path := range paths {
			name := fmt.Sprintf("catalog/%s/foldcase=%t", filepath.Base(path), foldCase)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				var entry catalogEntry
				readJSON(t, path, &entry)
				require.NotEmpty(t, entry.Vectors)
				decision, ok := map[string]string{"block": DecisionDeny, "ask_user": DecisionAsk}[entry.Action]
				require.True(t, ok, "unknown action %q", entry.Action)
				assertVectors(t, name, policyWith(entry.ID, "enforce", entry.Action, entry.Message, entry.Value.rule()), decision, entry.Value.Target, entry.Vectors, foldCase)
			})
		}
	}
}

// assertVectors normalises each vector call as the hook does, with /repo as
// the working directory and /Users/dev as the home folder, and with the
// case-insensitive path forms that the hook adds on macOS and Windows when
// foldCase is set. It expects decision for the vectors that match and allow
// for the rest.
func assertVectors(t *testing.T, name string, policy policysnapshot.Policy, decision, target string, vectors []policyVector, foldCase bool) {
	t.Helper()
	matcher, skipped := Compile(snapshotWith(policy))
	require.Empty(t, skipped)

	for _, vector := range vectors {
		call := Call{
			Target:        target,
			Commands:      CommandForms(vector.Command),
			FileOperation: vector.Operation,
			FilePaths:     filePathForms(vector.Path, "/repo", "/Users/dev", foldCase),
			MCPServer:     vector.Server,
			MCPTool:       vector.Tool,
			MCPInput:      vector.Input,
		}
		want := DecisionAllow
		if vector.Matches {
			want = decision
		}
		assert.Equal(t, want, matcher.Decide(call).Decision, "%s: %s", name, vector.subject())
	}
}

func TestCleanPath_CleansAsGitLabDoes(t *testing.T) {
	t.Parallel()
	var cleaning struct {
		Cases []struct {
			Path    string `json:"path"`
			Cleaned string `json:"cleaned"`
		} `json:"cases"`
	}
	readJSON(t, "testdata/path_cleaning_cases.json", &cleaning)
	require.NotEmpty(t, cleaning.Cases)

	for _, pathCase := range cleaning.Cases {
		assert.Equal(t, pathCase.Cleaned, cleanPath(pathCase.Path), "cleaning %q", pathCase.Path)
	}
}
