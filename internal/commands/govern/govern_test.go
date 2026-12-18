//go:build !integration

package govern

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestAddSubcommands_AttachesGovernanceCommands(t *testing.T) {
	f := cmdtest.NewTestFactory(nil)
	cmd := &cobra.Command{Use: "minder <command>"}
	AddSubcommands(cmd, f)

	for _, args := range [][]string{{"audit", "sync"}, {"doctor"}, {"policy", "pre-tool-use"}, {"session", "attribution-headers"}, {"session", "start"}, {"session", "end"}, {"setup"}, {"setup-prompt-check"}} {
		found, _, err := cmd.Find(args)
		if assert.NoError(t, err) {
			assert.Equal(t, args[len(args)-1], found.Name())
		}
	}
	check, _, err := cmd.Find([]string{"setup-prompt-check"})
	if assert.NoError(t, err) {
		assert.True(t, check.Hidden, "glab starts it in the background, and people do not run it")
	}
}

func TestNewLegacyCmd_RunsTheGovernanceCommands(t *testing.T) {
	f := cmdtest.NewTestFactory(nil)
	legacy := NewLegacyCmd(f)

	assert.Equal(t, "govern", legacy.Name())
	assert.True(t, legacy.Hidden, "glab govern is not listed, but the hooks earlier glab versions installed still run it")

	for _, args := range [][]string{{"audit", "sync"}, {"doctor"}, {"setup"}} {
		cmd, _, err := legacy.Find(args)
		if assert.NoError(t, err) {
			assert.Equal(t, args[len(args)-1], cmd.Name())
		}
	}
	_, _, err := legacy.Find([]string{"setup-prompt-check"})
	require.Error(t, err, "only this glab starts the check, and it runs glab minder")

	_, _, err = legacy.Find([]string{"session", "start"})
	require.ErrorContains(t, err, `unknown command "session"`, "no released glab installed a hook that runs glab govern session")

	_, _, err = legacy.Find([]string{"policy", "pre-tool-use"})
	assert.ErrorContains(t, err, `unknown command "policy"`, "glab govern has only the commands that earlier glab versions installed")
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
}

func TestAddSubcommands_HidesThePolicyHookFromHelpAndMCP(t *testing.T) {
	f := cmdtest.NewTestFactory(nil)
	cmd := &cobra.Command{Use: "minder <command>"}
	AddSubcommands(cmd, f)

	policy, _, err := cmd.Find([]string{"policy"})
	if assert.NoError(t, err) {
		assert.True(t, policy.Hidden, "tool-call policies are an experiment")
		assert.Equal(t, "true", policy.Annotations[mcpannotations.Exclude])
	}
	hook, _, err := cmd.Find([]string{"policy", "pre-tool-use"})
	if assert.NoError(t, err) {
		assert.Equal(t, "true", hook.Annotations[mcpannotations.Exclude], "an agent hook is not a tool for an agent")
	}
}

func TestAddSubcommands_HidesTheSessionHooksFromHelpAndMCP(t *testing.T) {
	f := cmdtest.NewTestFactory(nil)
	cmd := &cobra.Command{Use: "minder <command>"}
	AddSubcommands(cmd, f)

	session, _, err := cmd.Find([]string{"session"})
	require.NoError(t, err)
	assert.Equal(t, "true", session.Annotations[mcpannotations.Exclude])
	assert.True(t, session.Hidden, "Claude Code runs its subcommands, not a person")
	assert.Len(t, session.Commands(), 3)
	for _, sub := range session.Commands() {
		assert.True(t, sub.Hidden, sub.CommandPath())
		assert.Equal(t, "true", sub.Annotations[mcpannotations.Exclude], "an agent hook or headers helper is not a tool for an agent: "+sub.CommandPath())
	}
}
