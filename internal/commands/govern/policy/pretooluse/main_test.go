//go:build !integration

package pretooluse

import (
	"os"
	"testing"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestMain(m *testing.M) {
	cleanup := cmdtest.IsolateConfig()
	// A run inside Claude Code must not point every test at its own project.
	os.Unsetenv(claudehooks.ProjectDirEnv)
	// A host set in the environment would pick which remote is the project.
	for _, key := range config.EnvKeyEquivalence("host") {
		os.Unsetenv(key)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}
