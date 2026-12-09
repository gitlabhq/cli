//go:build !integration

package fetch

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
	// A host set in the environment would pick which remote is the project,
	// and a token would log glab in to GitLab.com.
	for _, key := range append(config.EnvKeyEquivalence("host"), config.EnvKeyEquivalence("token")...) {
		os.Unsetenv(key)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}
