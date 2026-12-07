//go:build !integration

package toolcallmatcher

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
)

// vectorSnapshot holds one enforced policy per shared vector file, which is
// more rules than a project is expected to have.
func vectorSnapshot(b *testing.B) []byte {
	b.Helper()
	snapshot := snapshotWith()
	for i, path := range vectorPaths(b) {
		rule := readVectors(b, path).rule()
		policy := policyWith(fmt.Sprintf("Policy %d", i), "enforce", "block", "Blocked", rule)
		policy.ID = uint64(i + 1)
		snapshot.Policies = append(snapshot.Policies, policy)
	}
	encoded, err := json.Marshal(snapshot)
	require.NoError(b, err)
	return encoded
}

func benchmarkCalls(cwd string) map[string]func() Call {
	return map[string]func() Call{
		"command": func() Call {
			return Call{Target: TargetCommand, Commands: CommandForms(`cd packages/ui && NODE_ENV=production npm run build && bash -c 'npm test -- --ci' | tee build.log`)}
		},
		"file": func() Call {
			return Call{Target: TargetFile, FileOperation: OperationEdit, FilePaths: FilePathForms("src/config/settings.go", cwd)}
		},
		"mcp": func() Call {
			return Call{Target: TargetMCP, MCPServer: "postgres", MCPTool: "query", MCPInput: `{"sql":"SELECT id, name FROM users WHERE created_at > now() - interval '1 day'"}`}
		},
	}
}

// BenchmarkDecide measures what the hook does on every tool call after it has
// read the snapshot file: parse it, compile its patterns, normalise the call,
// and decide it.
func BenchmarkDecide(b *testing.B) {
	encoded := vectorSnapshot(b)
	for name, call := range benchmarkCalls(b.TempDir()) {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				snapshot, err := policysnapshot.Parse(encoded)
				if err != nil {
					b.Fatal(err)
				}
				matcher, skipped := Compile(snapshot)
				if len(skipped) > 0 {
					b.Fatal(skipped)
				}
				if verdict := matcher.Decide(call()); verdict.Decision != DecisionAllow {
					b.Fatalf("the benchmark call must not match, got %s", verdict.Decision)
				}
			}
		})
	}
}

// BenchmarkDecideCompiled excludes parsing, compiling, and normalising the
// call, to show the cost of matching alone.
func BenchmarkDecideCompiled(b *testing.B) {
	snapshot, err := policysnapshot.Parse(vectorSnapshot(b))
	require.NoError(b, err)
	matcher, skipped := Compile(snapshot)
	require.Empty(b, skipped)
	for name, call := range benchmarkCalls(b.TempDir()) {
		b.Run(name, func(b *testing.B) {
			normalised := call()
			b.ReportAllocs()
			for b.Loop() {
				matcher.Decide(normalised)
			}
		})
	}
}
