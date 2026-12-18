// Package end implements `glab minder session end`, the Claude Code
// SessionEnd hook that removes the session's record.
package end

import (
	"context"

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
		Use:   "end",
		Short: "Remove the record of an ended Claude Code session. (EXPERIMENTAL)",
		Long: heredoc.Doc(`
			Read the SessionEnd hook input from standard input and remove the session record that glab minder session start wrote, if it still names the ending session. After /clear, the new session's record is left in place.

			Claude Code runs it as a SessionEnd hook. It prints nothing, makes no network request, and always succeeds.
		`) + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Remove the record of a session by hand, with the input Claude Code gives the hook
			$ echo '{"session_id":"0f8e6c1a-4b2d-4c3e-9a7b-5d6e7f8a9b0c"}' | glab minder session end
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
		dbg.Debugf("could not read the SessionEnd hook input: %v", err)
		return nil
	}
	if err := agentsession.RecordSessionEnd(o.stateDir, in); err != nil {
		dbg.Debugf("could not remove the session record: %v", err)
	}
	return nil
}
