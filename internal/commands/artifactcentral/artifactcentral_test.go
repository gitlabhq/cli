//go:build !integration

package artifactcentral

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestNewCmd(t *testing.T) {
	ios, _, stdout, _ := cmdtest.TestIOStreams()
	cmd := NewCmd(cmdtest.NewTestFactory(ios))
	cmd.SetOut(stdout)

	require.NoError(t, cmd.Execute())

	assert.Contains(t, stdout.String(), "status")
	assert.Contains(t, stdout.String(), "get-token")
	assert.Contains(t, stdout.String(), "login")
	assert.Contains(t, stdout.String(), "go-auth")
	assert.Contains(t, stdout.String(), "publish")
}

func TestNewCmd_NameAndAlias(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	cmd := NewCmd(cmdtest.NewTestFactory(ios))

	assert.Equal(t, "artifact-central", cmd.Name())
	assert.Contains(t, cmd.Aliases, "ac")

	// Assert on resolution, not just the Aliases field: `glab ac status` is the
	// promise that has to keep working.
	root := &cobra.Command{Use: "glab"}
	root.AddCommand(cmd)

	found, _, err := root.Find([]string{"ac", "status"})
	require.NoError(t, err)
	assert.Equal(t, "status", found.Name())
}

func TestNewLegacyCmd(t *testing.T) {
	ios, _, _, stderr := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(ios)

	root := &cobra.Command{Use: "glab"}
	root.AddCommand(NewCmd(f))
	legacy := NewLegacyCmd(f)
	root.AddCommand(legacy)

	assert.True(t, legacy.Hidden)
	assert.Equal(t, []string{"ar"}, legacy.Aliases, "the legacy command keeps 'ar' and must not take over 'ac'")

	// Installed apt systemd units run `glab artifact-registry login --apt`, and
	// `ar` has shipped as an alias since v1.113.0.
	for _, name := range []string{"artifact-registry", "ar"} {
		t.Run(name, func(t *testing.T) {
			stderr.Reset()
			found, _, err := root.Find([]string{name, "login"})
			require.NoError(t, err)
			assert.Equal(t, "login", found.Name())
			assert.Same(t, legacy, found.Parent())

			legacy.PersistentPreRun(found, nil)
			assert.Contains(t, stderr.String(), "'glab artifact-registry' is deprecated")
			assert.Contains(t, stderr.String(), "Use 'glab artifact-central' instead.")
		})
	}
}

func TestNewLegacyCmd_IsExcludedFromMCP(t *testing.T) {
	f := cmdtest.NewTestFactory(nil)

	var walk func(cmd *cobra.Command, want bool)
	walk = func(cmd *cobra.Command, want bool) {
		assert.Equal(t, want, cmd.Annotations[mcpannotations.Exclude] == "true", cmd.CommandPath())
		for _, sub := range cmd.Commands() {
			walk(sub, want)
		}
	}
	walk(NewLegacyCmd(f), true)

	current := NewCmd(f)
	for _, name := range []string{"login", "status"} {
		cmd, _, err := current.Find([]string{name})
		require.NoError(t, err)
		assert.NotEqual(t, "true", cmd.Annotations[mcpannotations.Exclude], cmd.CommandPath())
	}
}
