//go:build !integration

package df

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestNewCmdHasSubcommands(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	factory := cmdtest.NewTestFactory(ios)

	cmd := NewCmd(factory)

	assert.Equal(t, "dependency-firewall", cmd.Name())
	assert.Contains(t, cmd.Aliases, "df")

	assert.True(t, cmd.HasSubCommands())

	subcommandNames := make([]string, 0, len(cmd.Commands()))
	for _, subcmd := range cmd.Commands() {
		subcommandNames = append(subcommandNames, subcmd.Name())
	}

	for _, name := range []string{"npm", "pnpm", "yarn", "pip", "uv", "twine", "pipenv", "poetry", "maven", "gradle", "gem", "bundle", "cargo", "go", "package", "ci-summary"} {
		assert.Contains(t, subcommandNames, name)
	}
}

// None of the df subcommands should advertise --repo. ci-summary resolves no
// GitLab project, and the package-manager wrappers forward every argument
// verbatim to the underlying binary (DisableFlagParsing), resolving the
// project from the git remote instead. Advertising a flag that cannot affect
// the outcome is worse than not having it.
func TestNoRepoOverrideAdvertised(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	cmd := NewCmd(cmdtest.NewTestFactory(ios))

	assert.Nil(t, cmd.PersistentFlags().Lookup("repo"),
		"the df parent must not enable --repo for its subcommands")

	for _, subcmd := range cmd.Commands() {
		// LocalFlags is what help and gen-docs render.
		assert.Nil(t, subcmd.LocalFlags().Lookup("repo"),
			"%s does not use a GitLab project, so it must not advertise --repo", subcmd.Name())
	}
}

// Without the alias, mvn matches no subcommand and the df parent parses
// Maven's -D options as its own flags.
func TestMvnResolvesToMaven(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	cmd := NewCmd(cmdtest.NewTestFactory(ios))

	found, args, err := cmd.Find([]string{"mvn", "clean", "install", "-Dmaven.repo.local=.m2/repository", "-s", "settings.xml"})

	require.NoError(t, err)
	assert.Equal(t, "maven", found.Name())
	assert.Equal(t, []string{"clean", "install", "-Dmaven.repo.local=.m2/repository", "-s", "settings.xml"}, args)
}

// newRoot mounts df under a root, as in the binary: cobra already rejects an
// unknown argument on a root command, so a bare df would hide the bug.
func newRoot(t *testing.T) *cobra.Command {
	t.Helper()
	ios, _, _, _ := cmdtest.TestIOStreams()
	root := &cobra.Command{Use: "glab", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(NewCmd(cmdtest.NewTestFactory(ios)))
	return root
}

// A mistyped package manager must fail the job, not print help and exit 0.
func TestUnknownSubcommandFails(t *testing.T) {
	root := newRoot(t)
	root.SetArgs([]string{"df", "nmp", "install"})

	err := root.Execute()

	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown command "nmp" for "glab dependency-firewall"`)
}

func TestBareCommandShowsHelpWithoutError(t *testing.T) {
	root := newRoot(t)
	root.SetArgs([]string{"df"})

	require.NoError(t, root.Execute())
}

func TestOtherNamesResolveToTheirCommand(t *testing.T) {
	for name, want := range map[string]string{"pip3": "pip", "python": "pip", "python3": "pip", "bundler": "bundle", "mvnw": "maven", "gradlew": "gradle"} {
		t.Run(name, func(t *testing.T) {
			ios, _, _, _ := cmdtest.TestIOStreams()
			cmd := NewCmd(cmdtest.NewTestFactory(ios))

			found, _, err := cmd.Find([]string{name, "install"})

			require.NoError(t, err)
			assert.Equal(t, want, found.Name())
		})
	}
}
