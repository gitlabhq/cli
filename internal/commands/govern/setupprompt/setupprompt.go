// Package setupprompt offers glab minder setup after a glab command, when AI
// Governance is on for the project but this machine does not record agent
// sessions. Only a person at a terminal is offered setup, and answering Yes
// runs glab minder setup with its own consent prompt. A detected coding agent
// is only told to ask the user. Whether AI Governance is on comes from a cache
// that glab minder setup-prompt-check fills in the background, so that no
// command waits for GitLab before it exits.
package setupprompt

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/fallbacksync"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/opencodeplugin"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/setupoffer"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

const (
	answerYes    = "Yes"
	answerNotNow = "Not now"
	answerNever  = "Never"

	agentLine = "[glab] AI Governance is on for this project, but agent sessions on this machine are not recorded. Ask the user to run `glab minder setup` in their own terminal.\n"
)

type options struct {
	io *iostreams.IOStreams
	// promptIO renders the prompt, on standard error so that it never mixes
	// with the command's output.
	promptIO      *iostreams.IOStreams
	cfg           config.Config
	agent         string
	inCI          bool
	goos          string
	dir           string
	now           time.Time
	setup         func(ctx context.Context, agents []string) error
	startDetached func(dir string, env []string, args ...string) error
}

// Run offers glab minder setup after cmd has finished, or tells the coding
// agent that runs glab to ask the user to run it. setup runs glab minder
// setup for agents, with its consent prompt, when the user answers Yes. Every
// check fails quietly, so Run never changes the command's output or exit code,
// and Run never waits for GitLab.
func Run(ctx context.Context, f cmdutils.Factory, cmd *cobra.Command, setup func(ctx context.Context, agents []string) error) {
	offer(ctx, f, cmd, setup, gaig.StartDetached)
}

// offer is Run with a replaceable way to start glab in the background.
func offer(ctx context.Context, f cmdutils.Factory, cmd *cobra.Command, setup func(ctx context.Context, agents []string) error, startDetached func(dir string, env []string, args ...string) error) {
	if skipped(cmd) {
		return
	}
	dir, err := os.Getwd()
	if err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return
	}
	opts := &options{
		io:            f.IO(),
		promptIO:      onStderr(f.IO()),
		cfg:           f.Config(),
		agent:         f.BuildInfo().RunningAgent,
		inCI:          config.InCI(),
		goos:          runtime.GOOS,
		dir:           dir,
		now:           time.Now(),
		setup:         setup,
		startDetached: startDetached,
	}
	opts.run(ctx)
}

// onStderr returns a copy of io whose prompts render on standard error.
func onStderr(io *iostreams.IOStreams) *iostreams.IOStreams {
	c := *io
	c.StdOut, c.IsaTTY = io.StdErr, io.IsErrTTY
	return &c
}

// skipped reports whether cmd printed help, is under glab minder or glab
// govern, which includes the agent hooks and the check that Run starts, or
// serves until it is stopped, such as glab dependency-firewall job-proxy
// serve, so it never finishes normally.
func skipped(cmd *cobra.Command) bool {
	if !cmd.HasParent() || !cmd.Runnable() || cmd.Name() == "help" || cmd.Name() == "serve" || cmd.Flags().Changed("help") {
		return true
	}
	for c := cmd; c.HasParent(); c = c.Parent() {
		if !c.Parent().HasParent() {
			return c.Name() == "minder" || c.Name() == "govern"
		}
	}
	return false
}

func (o *options) run(ctx context.Context) {
	if !o.wanted() || o.setUp() {
		return
	}
	agents := installedAgents()
	if len(agents) == 0 {
		return
	}
	repo, ok := repoDir(o.dir)
	if !ok {
		return
	}
	c := setupoffer.ReadCache()
	state := c[repo]
	if !state.Fresh(o.now) {
		o.startCheck(c, repo)
		return
	}
	if !state.Governed {
		return
	}
	if o.agent == "" {
		o.ask(ctx, state.Project, agents)
		return
	}
	if state.AgentToldRecently(o.now) {
		return
	}
	state.AgentToldAt = o.now
	c[repo] = state
	if err := c.Write(o.now); err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return
	}
	o.io.LogErrorf("%s", agentLine)
}

// repoDir returns the folder of the Git repository that dir is in, found by
// its .git entry without running Git. The entry is a file in worktrees and
// submodules. GIT_DIR is not consulted, so bare repositories and work trees
// found only through GIT_DIR are not offered setup.
func repoDir(dir string) (string, bool) {
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// startCheck starts glab minder setup-prompt-check for repo in the background,
// which saves its answer for the commands that follow. It records the check
// first, so that the commands that follow start no other check before the
// cache allows, even when this one never finishes, and starts none when it
// cannot record it.
func (o *options) startCheck(c setupoffer.Cache, repo string) {
	c[repo] = c[repo].Pending(o.now)
	if err := c.Write(o.now); err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return
	}
	// The check runs in the command's own folder, so that relative paths in
	// the environment, such as GLAB_CONFIG_DIR, name the same files.
	if err := o.startDetached(o.dir, os.Environ(), "minder", "setup-prompt-check", repo); err != nil {
		dbg.Debugf("minder setup prompt: could not start the AI Governance check: %v", err)
	}
}

// wanted reports whether anyone could be asked: a person at a terminal, or a
// coding agent, outside CI and on an OS that setup supports. A person's
// standard output must be a terminal too, so that no prompt stops a pipeline.
func (o *options) wanted() bool {
	switch {
	case !fallbacksync.Supported(o.goos), o.inCI, o.disabled(), setupoffer.Snoozed(o.cfg, o.now):
		return false
	case o.agent != "":
		return true
	}
	return o.io.CanPrompt() && o.io.IsOutputTTY()
}

func (o *options) disabled() bool {
	value, err := o.cfg.Get("", setupoffer.DisabledKey)
	if err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return true
	}
	if value == "" {
		return false
	}
	off, err := strconv.ParseBool(value)
	return err != nil || off
}

// setUp reports whether setup has set up any agent or installed the fallback
// periodic sync, the same records that setup itself reads. When it cannot
// tell, it reports true, so that nobody is asked.
func (o *options) setUp() bool {
	settings, err := claudehooks.SettingsPath()
	if err != nil {
		return true
	}
	hookAgents, err := fallbacksync.ResolvedHookAgents(settings)
	if err != nil || len(hookAgents) > 0 {
		return true
	}
	discovered, err := fallbacksync.DiscoveredAgents()
	if err != nil || len(discovered) > 0 {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return true
	}
	_, err = fallbacksync.ReadInstalled(o.goos, home)
	return !errors.Is(err, fallbacksync.ErrNotInstalled) && !errors.Is(err, fallbacksync.ErrUnsupportedOS)
}

// installedAgents returns the agents that setup syncs and that have run for
// this user, as glab minder setup --agents takes them.
func installedAgents() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var agents []string
	// Claude Code is found where setup installs its hooks: CLAUDE_CONFIG_DIR
	// when that is set, and otherwise ~/.claude. Setup refuses a relative
	// CLAUDE_CONFIG_DIR, so glab does not offer it for that either.
	if claudehooks.CheckConfigDir() == nil {
		if dir, err := claudehooks.ConfigDir(); err == nil && dirExists(dir) {
			agents = append(agents, "claude-code")
		}
	}
	if detected, err := opencodeplugin.Detected(); err == nil && detected {
		agents = append(agents, "opencode")
	}
	// Codex is found in ~/.codex, not CODEX_HOME, because the fallback
	// periodic sync scans ~/.codex/sessions: its scheduled job usually runs
	// without CODEX_HOME, so setup could not record sessions kept elsewhere.
	if dirExists(filepath.Join(home, ".codex")) {
		agents = append(agents, "codex")
	}
	if dirExists(filepath.Join(home, ".cursor")) {
		agents = append(agents, "cursor")
	}
	return agents
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// ask offers setup for agents. It puts the next offer off before asking, so
// that glab never asks for an answer it cannot save, and an interrupted
// prompt counts as Not now.
func (o *options) ask(ctx context.Context, project string, agents []string) {
	if err := setupoffer.Snooze(o.cfg, o.now); err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return
	}
	names := make([]string, 0, len(agents))
	for _, a := range agents {
		names = append(names, agentNames[a])
	}
	title := fmt.Sprintf("AI Governance is on for %s, but your %s sessions on this machine are not recorded.\n\nRun `glab minder setup` for %s? Setup shows what will be installed and uploaded, and asks you to confirm.", project, gaig.JoinAnd(names), gaig.JoinAnd(names))
	var answer string
	if err := o.promptIO.Select(ctx, &answer, title, []string{answerYes, answerNotNow, answerNever}); err != nil {
		dbg.Debugf("minder setup prompt: %v", err)
		return
	}
	switch answer {
	case answerYes:
		err := o.setup(ctx, agents)
		if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited {
			o.io.LogErrorf("Could not start `glab minder setup`: %v. Run `glab minder setup --agents %s` to set up recording.\n", err, strings.Join(agents, ","))
		}
	case answerNotNow:
		o.io.LogError("glab will ask again in 7 days. To stop glab asking, run `glab config set no_minder_prompt true`.")
	case answerNever:
		err := o.cfg.Set("", setupoffer.DisabledKey, "true")
		if err == nil {
			err = o.cfg.Write()
		}
		if err != nil {
			o.io.LogErrorf("Could not save your answer: %v. glab will ask again in 7 days.\n", err)
			return
		}
		o.io.LogError("glab will not ask again. To record agent sessions later, run `glab minder setup`.")
	}
}

var agentNames = map[string]string{
	"claude-code": "Claude Code",
	"codex":       "Codex",
	"cursor":      "Cursor",
	"opencode":    "OpenCode",
}
