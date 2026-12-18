// Package start implements `glab minder session start`, the Claude Code
// SessionStart hook that records which session a Claude Code process runs.
package start

import (
	"context"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/agentsession"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

type options struct {
	io       *iostreams.IOStreams
	stateDir string
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:       f.IO(),
		stateDir: gaig.StateDir(),
	}

	cmd := &cobra.Command{
		Use:   "start",
		Short: "Record a Claude Code session for its MCP headers helper. (EXPERIMENTAL)",
		Long: heredoc.Doc(`
			Read the SessionStart hook input from standard input and record the session ID for the Claude Code process that runs the hook, so that an MCP headers helper, which Claude Code runs without a session ID, finds the session.

			Claude Code runs it as a SessionStart hook. It prints nothing, makes no network request, and always succeeds, so a failure never blocks the session.
		`) + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Record a session by hand, with the input Claude Code gives the hook
			$ echo '{"session_id":"0f8e6c1a-4b2d-4c3e-9a7b-5d6e7f8a9b0c","source":"startup"}' | glab minder session start
		`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Hidden:            true,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return opts.run(cmd.Context())
		},
	}

	return cmd
}

// run always succeeds, so that a failure never blocks the session.
func (o *options) run(_ context.Context) error {
	in, err := agentsession.ReadHookInput(o.io.In)
	if err != nil {
		dbg.Debugf("could not read the SessionStart hook input: %v", err)
		return nil
	}
	if err := agentsession.RecordSessionStart(o.stateDir, in, time.Now()); err != nil {
		dbg.Debugf("could not record the session: %v", err)
	}
	return nil
}
