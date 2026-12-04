//go:build !integration

package commands

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestNoArgsCommandsDisableFileCompletion(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	factory := cmdutils.NewFactory(ios, false, config.NewBlankConfig(), api.BuildInfo{Version: "v1.0.0", Commit: "abcdefgh"})
	root := NewCmdRoot(factory)

	var missing []string
	walkCommandTree(root, []string{}, func(cmd *cobra.Command, path []string) {
		if !cmd.Runnable() || cmd.Args == nil || cmd.ValidArgsFunction != nil {
			return
		}
		if cmd.Args(cmd, nil) == nil && cmd.Args(cmd, []string{"x"}) != nil {
			missing = append(missing, "glab "+strings.Join(path, " "))
		}
	})

	assert.Empty(t, missing, "commands that take no arguments must set ValidArgsFunction: cobra.NoFileCompletions. Missing:\n  - %s", strings.Join(missing, "\n  - "))
}

func TestBoolFlagsHaveCompletions(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	factory := cmdutils.NewFactory(ios, false, config.NewBlankConfig(), api.BuildInfo{Version: "v1.0.0", Commit: "abcdefgh"})
	root := NewCmdRoot(factory)

	var missing []string
	walkCommandTree(root, []string{}, func(cmd *cobra.Command, path []string) {
		cmd.LocalFlags().VisitAll(func(flag *pflag.Flag) {
			if flag.Value.Type() != "bool" {
				return
			}
			if _, ok := cmd.GetFlagCompletionFunc(flag.Name); !ok {
				missing = append(missing, "glab "+strings.Join(path, " ")+" --"+flag.Name)
			}
		})
	})

	assert.Empty(t, missing, "bool flags must have a completion function set. Missing:\n  - %s", strings.Join(missing, "\n  - "))
}

func TestBoolFlagCompletion(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	factory := cmdutils.NewFactory(ios, false, config.NewBlankConfig(), api.BuildInfo{Version: "v1.0.0", Commit: "abcdefgh"})
	root := NewCmdRoot(factory)

	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"__complete", "mr", "list", "--draft="})

	require.NoError(t, root.Execute())
	assert.Equal(t, fmt.Sprintf("true\nfalse\n:%d\n", cobra.ShellCompDirectiveNoFileComp), out.String())
}
