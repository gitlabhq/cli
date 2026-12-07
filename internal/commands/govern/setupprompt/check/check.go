// Package check is glab minder setup-prompt-check, which glab starts in the
// background to find out whether AI Governance is on for a repository's
// project, for the offer to run glab minder setup.
package check

import (
	"context"
	"path/filepath"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/setupoffer"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
)

// checkTimeout bounds the Git and API calls. Nobody waits for them, so it can
// allow for a slow GitLab.
const checkTimeout = 30 * time.Second

type options struct {
	executor  cmdutils.Executor
	config    func() config.Config
	apiClient func(repoHost string) (*api.Client, error)

	dir string
}

// NewCmd returns the hidden glab minder setup-prompt-check command.
func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		executor:  f.Executor(),
		config:    f.Config,
		apiClient: f.ApiClient,
	}
	cmd := &cobra.Command{
		Use:   "setup-prompt-check <dir>",
		Short: "Check whether AI Governance is on for the project of a repository. (EXPERIMENTAL)",
		Long: heredoc.Doc(`
			Find the GitLab project of the repository in <dir> the way glab resolves the repository, on a GitLab host glab has credentials for, ask GitLab whether AI Governance is on for it, and save the answer for the offer to run glab minder setup. glab starts this command in the background, so it prints nothing.
		`),
		Example: heredoc.Doc(`
			# Check the repository in the current folder
			glab minder setup-prompt-check "$PWD"
		`),
		Args:   cobra.ExactArgs(1),
		Hidden: true,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.complete(args); err != nil {
				return err
			}
			return opts.run(cmd.Context())
		},
	}
	return cmd
}

func (o *options) complete(args []string) error {
	var err error
	o.dir, err = filepath.Abs(args[0])
	return err
}

// run saves the answer into the state that glab recorded when it started the
// check, keeping when the agent was last told.
func (o *options) run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	project, governed, unanswered := o.governed(ctx)
	now := time.Now()
	c := setupoffer.ReadCache()
	state := c[o.dir]
	state.CheckedAt, state.Project, state.Governed, state.Unanswered = now, project, governed, unanswered
	c[o.dir] = state
	return c.Write(now)
}

// governed returns the path of the repository's project, whether AI
// Governance is on for it, and whether the check got no answer. A project glab
// cannot find counts as no answer, not as AI Governance off, because logging
// in or adding a remote fixes it, and the check is local and cheap to repeat.
func (o *options) governed(ctx context.Context) (string, bool, bool) {
	host, path, err := gaig.AuthenticatedProjectForDir(ctx, o.executor, o.config(), o.dir)
	if err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return "", false, true
	}
	client, err := o.apiClient(host)
	if err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return path, false, true
	}
	on, err := gaig.GovernanceOn(ctx, client, path)
	if err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return path, false, true
	}
	return path, on, false
}
