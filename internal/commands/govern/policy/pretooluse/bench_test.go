//go:build !integration

package pretooluse

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// BenchmarkPreToolUse measures the hook from reading the event to printing
// the decision and recording the matches, with Git mocked.
func BenchmarkPreToolUse(b *testing.B) {
	b.Setenv("GLAB_CONFIG_DIR", b.TempDir())
	cwd := b.TempDir()
	const project = "my-group/bench"
	snapshot, err := json.Marshal(policysnapshot.Snapshot{
		SchemaVersion: policysnapshot.SchemaVersion,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Policies: []policysnapshot.Policy{
			commandPolicy("No publishing", "enforce", "block", "Publish from CI/CD.", `npm\s+publish`),
			commandPolicy("Confirm npm", "enforce", "ask_user", "", `^npm\b`),
		},
	})
	require.NoError(b, err)
	path, err := policysnapshot.PathFor(gaig.StateDir(), testHost, project)
	require.NoError(b, err)
	require.NoError(b, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(b, os.WriteFile(path, snapshot, 0o600))

	executor := cmdtest.NewMockExecutor(gomock.NewController(b))
	executor.EXPECT().
		ExecWithIO(gomock.Any(), "git", gomock.Any(), nil, nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, args, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			if args[2] != "remote" {
				return exitStatus(1)
			}
			remote := "git@" + testHost + ":" + project + ".git"
			_, err := io.WriteString(stdout, "origin\t"+remote+" (fetch)\norigin\t"+remote+" (push)\n")
			return err
		}).
		AnyTimes()
	cfg := config.NewFromString("hosts:\n  " + testHost + ":\n    token: x\n")

	for name, command := range map[string]string{"no match": "go test ./...", "match": "npm publish --tag latest"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				i++
				event, err := json.Marshal(map[string]any{
					"session_id":      fmt.Sprintf("bench-%d", i),
					"cwd":             cwd,
					"hook_event_name": "PreToolUse",
					"tool_name":       "Bash",
					"tool_input":      map[string]any{"command": command},
					"tool_use_id":     "toolu_01",
				})
				require.NoError(b, err)
				ios, _, _, _ := cmdtest.TestIOStreams()
				ios.In = io.NopCloser(strings.NewReader(string(event)))
				opts := &options{io: ios, config: func() config.Config { return cfg }, executor: executor}
				require.NoError(b, opts.run(b.Context()))
			}
		})
	}
}
