//go:build !integration

package setupprompt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"git.sr.ht/~timofurrer/ugh"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/fallbacksync"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/setupoffer"
	setupCmd "gitlab.com/gitlab-org/cli/internal/commands/govern/setup"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

const (
	testTitle     = "AI Governance is on for group/project"
	wantAgentLine = "[glab] AI Governance is on for this project, but agent sessions on this machine are not recorded. Ask the user to run `glab minder setup` in their own terminal.\n"
)

var testNow = time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

// detachedStart is a start of glab in the background.
type detachedStart struct {
	dir  string
	args []string
}

type testEnv struct {
	t    *testing.T
	home string
	// repo is the folder of the repository that the command runs in.
	repo        string
	opts        *options
	stdout      *bytes.Buffer
	stderr      *bytes.Buffer
	setupAgents [][]string
	setupErr    error
	started     []detachedStart
	startErr    error
}

// newTestEnv returns options under which a person at a terminal is asked: a
// repository whose project has AI Governance on, as the last check found,
// Claude Code installed, and nothing set up.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(home, "glab"))
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("GLAB_NO_MINDER_PROMPT", "")
	require.NoError(t, os.Unsetenv("GLAB_NO_MINDER_PROMPT"))
	require.NoError(t, os.Mkdir(filepath.Join(home, ".claude"), 0o755))
	repo := filepath.Join(home, "work")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))

	ios, _, stdout, stderr := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(true))
	env := &testEnv{t: t, home: home, repo: repo, stdout: stdout, stderr: stderr}
	env.opts = &options{
		io:       ios,
		promptIO: ios,
		cfg:      config.NewFromStringInDir("", filepath.Join(home, "glab")),
		goos:     "linux",
		dir:      repo,
		now:      testNow,
		setup: func(_ context.Context, agents []string) error {
			env.setupAgents = append(env.setupAgents, agents)
			return env.setupErr
		},
		startDetached: env.startDetached,
	}
	env.saveState(setupoffer.RepoState{CheckedAt: env.opts.now, Governed: true, Project: "group/project"})
	return env
}

func (e *testEnv) startDetached(dir string, _ []string, args ...string) error {
	e.started = append(e.started, detachedStart{dir: dir, args: args})
	return e.startErr
}

func (e *testEnv) saveState(state setupoffer.RepoState) {
	e.t.Helper()
	require.NoError(e.t, setupoffer.Cache{e.repo: state}.Write(e.opts.now))
}

func (e *testEnv) state() setupoffer.RepoState {
	e.t.Helper()
	return setupoffer.ReadCache()[e.repo]
}

func (e *testEnv) snoozedAt() string {
	e.t.Helper()
	value, err := e.opts.cfg.Get("", setupoffer.SnoozedAtKey)
	require.NoError(e.t, err)
	return value
}

// runUnasked runs opts with a deadline, so that a prompt that should not
// appear fails the test instead of waiting for an answer. A prompt would put
// the next offer off before it shows.
func (e *testEnv) runUnasked(t *testing.T) {
	t.Helper()
	snoozedAt := e.snoozedAt()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	e.opts.run(ctx)
	assert.Equal(t, snoozedAt, e.snoozedAt(), "nobody is asked")
	assert.Empty(t, e.stdout.String())
	assert.Empty(t, e.stderr.String(), "nobody is asked or told anything")
	assert.Empty(t, e.setupAgents)
}

// promptContext ends a prompt that the console does not answer, so that the
// test fails instead of waiting for it.
func promptContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// blockConfigDir makes the glab configuration directory impossible to create,
// even for root, so that nothing can be saved in it.
func (e *testEnv) blockConfigDir() {
	e.t.Helper()
	blocker := filepath.Join(e.home, "blocker")
	require.NoError(e.t, os.WriteFile(blocker, nil, 0o600))
	e.t.Setenv("GLAB_CONFIG_DIR", filepath.Join(blocker, "glab"))
}

func TestRun_Gates(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(e *testEnv)
	}{
		{
			name:    "in CI",
			arrange: func(e *testEnv) { e.opts.inCI = true },
		},
		{
			name:    "without a terminal",
			arrange: func(e *testEnv) { e.opts.io.IsInTTY = false },
		},
		{
			name:    "with standard output piped",
			arrange: func(e *testEnv) { e.opts.io.IsaTTY = false },
		},
		{
			name:    "with prompts turned off",
			arrange: func(e *testEnv) { e.opts.io.SetPrompt("true") },
		},
		{
			name:    "on Windows",
			arrange: func(e *testEnv) { e.opts.goos = "windows" },
		},
		{
			name:    "on another OS that setup does not support",
			arrange: func(e *testEnv) { e.opts.goos = "freebsd" },
		},
		{
			name: "outside a Git repository",
			arrange: func(e *testEnv) {
				require.NoError(e.t, os.Remove(filepath.Join(e.repo, ".git")))
			},
		},
		{
			name: "with AI Governance off",
			arrange: func(e *testEnv) {
				e.saveState(setupoffer.RepoState{CheckedAt: e.opts.now, Project: "group/project"})
			},
		},
		{
			name: "while a check runs",
			arrange: func(e *testEnv) {
				e.saveState(setupoffer.RepoState{}.Pending(e.opts.now))
			},
		},
		{
			name: "in another clone while its check runs",
			arrange: func(e *testEnv) {
				e.opts.dir = filepath.Join(e.home, "other")
				require.NoError(e.t, os.MkdirAll(filepath.Join(e.opts.dir, ".git"), 0o755))
				require.NoError(e.t, setupoffer.Cache{
					e.repo:     {CheckedAt: e.opts.now, Governed: true, Project: "group/project"},
					e.opts.dir: setupoffer.RepoState{}.Pending(e.opts.now),
				}.Write(e.opts.now))
			},
		},
		{
			name: "without an agent installed",
			arrange: func(e *testEnv) {
				require.NoError(e.t, os.Remove(filepath.Join(e.home, ".claude")))
			},
		},
		{
			name: "with Claude Code only in ~/.claude while CLAUDE_CONFIG_DIR is set elsewhere",
			arrange: func(e *testEnv) {
				e.t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(e.home, "claude-config"))
			},
		},
		{
			name: "with a relative CLAUDE_CONFIG_DIR",
			arrange: func(e *testEnv) {
				e.t.Setenv("CLAUDE_CONFIG_DIR", ".claude")
				e.t.Chdir(e.home)
			},
		},
		{
			name: "with hooks set up",
			arrange: func(e *testEnv) {
				require.NoError(e.t, fallbacksync.SetHookAgents([]string{"claude-code"}))
			},
		},
		{
			name: "with session discovery set up",
			arrange: func(e *testEnv) {
				require.NoError(e.t, fallbacksync.SetHookAgents(nil))
				require.NoError(e.t, fallbacksync.SetDiscoveredAgents([]string{"codex"}))
			},
		},
		{
			name: "with the fallback periodic sync installed",
			arrange: func(e *testEnv) {
				units, err := fallbacksync.Units("linux", e.home, fallbacksync.Job{GlabPath: "/usr/bin/glab"})
				require.NoError(e.t, err)
				require.NoError(e.t, os.MkdirAll(filepath.Dir(units[0].Path), 0o755))
				require.NoError(e.t, os.WriteFile(units[0].Path, []byte("ExecStart=\"/usr/bin/glab\" minder audit sync --all\n"), 0o644))
			},
		},
		{
			name: "after Not now in the last 7 days",
			arrange: func(e *testEnv) {
				require.NoError(e.t, e.opts.cfg.Set("", setupoffer.SnoozedAtKey, e.opts.now.Add(-6*24*time.Hour).Format(time.RFC3339)))
			},
		},
		{
			name: "after Never",
			arrange: func(e *testEnv) {
				require.NoError(e.t, e.opts.cfg.Set("", setupoffer.DisabledKey, "true"))
			},
		},
		{
			name:    "with GLAB_NO_MINDER_PROMPT",
			arrange: func(e *testEnv) { e.t.Setenv("GLAB_NO_MINDER_PROMPT", "true") },
		},
		{
			name:    "when the cache cannot be saved",
			arrange: func(e *testEnv) { e.blockConfigDir() },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t)
			tt.arrange(e)

			e.runUnasked(t)

			assert.Empty(t, e.started, "no check starts")
		})
	}
}

func TestRun_StartsACheck(t *testing.T) {
	tests := []struct {
		name string
		// last is the state of the repository before the command, if any.
		last *setupoffer.RepoState
		// dir is where the command runs, relative to the repository.
		dir string
	}{
		{name: "without an answer"},
		{name: "in a folder of the repository", dir: filepath.Join("internal", "commands")},
		{name: "a day after AI Governance was on", last: &setupoffer.RepoState{CheckedAt: testNow.Add(-24 * time.Hour), Governed: true, Project: "group/project"}},
		{name: "a day after AI Governance was off", last: &setupoffer.RepoState{CheckedAt: testNow.Add(-24 * time.Hour)}},
		{name: "an hour after a check got no answer", last: &setupoffer.RepoState{CheckedAt: testNow.Add(-time.Hour), Unanswered: true}},
		{name: "an hour after a check that never finished", last: new(setupoffer.RepoState{}.Pending(testNow.Add(-time.Hour)))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t)
			require.NoError(t, setupoffer.Cache{}.Write(e.opts.now))
			if tt.last != nil {
				e.saveState(*tt.last)
			}
			e.opts.dir = filepath.Join(e.repo, tt.dir)
			require.NoError(t, os.MkdirAll(e.opts.dir, 0o755))

			e.runUnasked(t)

			assert.Equal(t, []detachedStart{{dir: e.opts.dir, args: []string{"minder", "setup-prompt-check", e.repo}}}, e.started,
				"the check runs where the command ran, for the repository")
			assert.Equal(t, setupoffer.RepoState{CheckedAt: e.opts.now, Unanswered: true}, e.state(),
				"the check is recorded before it starts")

			e.started = nil
			e.opts.now = e.opts.now.Add(time.Hour - time.Minute)
			e.runUnasked(t)
			assert.Empty(t, e.started, "no other check starts while one may run")
		})
	}
}

func TestRun_StartsNoCheckBeforeTheAnswerExpires(t *testing.T) {
	tests := []struct {
		name  string
		state setupoffer.RepoState
		ttl   time.Duration
	}{
		{name: "AI Governance off for a day", state: setupoffer.RepoState{CheckedAt: testNow}, ttl: 24 * time.Hour},
		{name: "no answer for an hour", state: setupoffer.RepoState{CheckedAt: testNow, Unanswered: true}, ttl: time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t)
			e.saveState(tt.state)

			e.opts.now = testNow.Add(tt.ttl - time.Minute)
			e.runUnasked(t)
			assert.Empty(t, e.started, "the answer is cached")

			e.opts.now = testNow.Add(tt.ttl)
			e.runUnasked(t)
			assert.Len(t, e.started, 1, "the answer is checked again")
		})
	}
}

// A worktree or submodule has a .git file instead of a folder.
func TestRun_FindsARepositoryWithAGitFile(t *testing.T) {
	e := newTestEnv(t)
	require.NoError(t, os.Remove(filepath.Join(e.repo, ".git")))
	require.NoError(t, os.WriteFile(filepath.Join(e.repo, ".git"), []byte("gitdir: /elsewhere\n"), 0o600))
	console := ugh.New(t)
	console.Expect(ugh.Select(testTitle)).Do(ugh.SelectOption(answerNotNow))
	promptIO, cleanup := cmdtest.TestIOStreamsWithConsole(t, console)
	e.opts.promptIO = promptIO

	e.opts.run(promptContext(t))
	cleanup()

	assert.Empty(t, e.started)
	assert.Contains(t, e.stderr.String(), "glab will ask again in 7 days.")
}

func TestRun_KeepsWhenTheAgentWasToldWhenItStartsACheck(t *testing.T) {
	e := newTestEnv(t)
	told := e.opts.now.Add(-time.Hour)
	e.saveState(setupoffer.RepoState{CheckedAt: e.opts.now.Add(-24 * time.Hour), Governed: true, AgentToldAt: told})
	e.opts.agent = "codex"

	e.runUnasked(t)

	assert.Len(t, e.started, 1)
	assert.Equal(t, told, e.state().AgentToldAt)
}

func TestRun_SaysNothingWhenTheCheckCannotStart(t *testing.T) {
	e := newTestEnv(t)
	require.NoError(t, setupoffer.Cache{}.Write(e.opts.now))
	e.startErr = errors.New("fork/exec glab: no such file or directory")

	e.runUnasked(t)

	assert.Len(t, e.started, 1)
	assert.True(t, e.state().Unanswered, "the failed start counts as a check that got no answer")
}

// The cache is saved, but the answer could not be, so nobody is asked.
func TestRun_NoPromptWhenTheAnswerCannotBeSaved(t *testing.T) {
	e := newTestEnv(t)
	require.NoError(t, os.MkdirAll(filepath.Join(config.ConfigDir(), "config.yml", "blocker"), 0o755))
	require.Error(t, e.opts.cfg.Write(), "the configuration cannot be saved")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	e.opts.run(ctx)

	assert.Empty(t, e.stdout.String(), "no prompt is shown")
	assert.Empty(t, e.stderr.String())
	assert.Empty(t, e.setupAgents)
}

func TestRun_Answers(t *testing.T) {
	tests := []struct {
		name          string
		answer        string
		installed     []string
		wantTitle     string
		wantSetup     [][]string
		setupErr      error
		wantNever     bool
		wantStderr    string
		snoozedBefore bool
		// claudeConfigDir sets CLAUDE_CONFIG_DIR to a directory outside ~/.claude.
		claudeConfigDir bool
	}{
		{
			name:      "Yes runs setup for the agents found",
			answer:    answerYes,
			wantTitle: "AI Governance is on for group/project, but your Claude Code sessions",
			wantSetup: [][]string{{"claude-code"}},
		},
		{
			name:            "Yes finds Claude Code in CLAUDE_CONFIG_DIR",
			answer:          answerYes,
			installed:       []string{},
			claudeConfigDir: true,
			wantTitle:       "AI Governance is on for group/project, but your Claude Code sessions",
			wantSetup:       [][]string{{"claude-code"}},
		},
		{
			name:      "Yes names and sets up only the agents found",
			answer:    answerYes,
			installed: []string{".codex", ".cursor"},
			wantTitle: "your Codex and Cursor sessions",
			wantSetup: [][]string{{"codex", "cursor"}},
		},
		{
			name:      "Yes names the command it runs",
			answer:    answerYes,
			wantTitle: "setup` for Claude Code? Setup shows",
			wantSetup: [][]string{{"claude-code"}},
		},
		{
			name:       "Yes says when setup cannot start",
			answer:     answerYes,
			setupErr:   errors.New("fork/exec glab: no such file or directory"),
			wantSetup:  [][]string{{"claude-code"}},
			wantStderr: "Could not start `glab minder setup`: fork/exec glab: no such file or directory. Run `glab minder setup --agents claude-code` to set up recording.\n",
		},
		{
			name:      "Yes leaves a failed setup to report itself",
			answer:    answerYes,
			setupErr:  &exec.ExitError{},
			wantSetup: [][]string{{"claude-code"}},
		},
		{
			name:       "Not now asks again in 7 days",
			answer:     answerNotNow,
			wantStderr: "glab will ask again in 7 days. To stop glab asking, run `glab config set no_minder_prompt true`.\n",
		},
		{
			name:       "Never stops asking",
			answer:     answerNever,
			wantNever:  true,
			wantStderr: "glab will not ask again. To record agent sessions later, run `glab minder setup`.\n",
		},
		{
			name:          "a Not now from over 7 days ago asks again",
			answer:        answerNotNow,
			snoozedBefore: true,
			wantStderr:    "glab will ask again in 7 days.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t)
			if tt.installed != nil {
				require.NoError(t, os.Remove(filepath.Join(e.home, ".claude")))
				for _, dir := range tt.installed {
					require.NoError(t, os.Mkdir(filepath.Join(e.home, dir), 0o755))
				}
			}
			if tt.claudeConfigDir {
				dir := filepath.Join(e.home, "claude-config")
				require.NoError(t, os.Mkdir(dir, 0o755))
				t.Setenv("CLAUDE_CONFIG_DIR", dir)
			}
			if tt.snoozedBefore {
				require.NoError(t, e.opts.cfg.Set("", setupoffer.SnoozedAtKey, e.opts.now.Add(-8*24*time.Hour).Format(time.RFC3339)))
			}
			e.setupErr = tt.setupErr
			title := tt.wantTitle
			if title == "" {
				title = testTitle
			}
			console := ugh.New(t)
			console.Expect(ugh.Select(title)).Do(ugh.SelectOption(tt.answer))
			promptIO, cleanup := cmdtest.TestIOStreamsWithConsole(t, console)
			e.opts.promptIO = promptIO

			e.opts.run(promptContext(t))
			cleanup()

			assert.Equal(t, tt.wantSetup, e.setupAgents)
			if tt.wantStderr == "" {
				assert.Empty(t, e.stderr.String())
			} else {
				assert.Contains(t, e.stderr.String(), tt.wantStderr)
			}
			assert.Equal(t, e.opts.now.Format(time.RFC3339), e.snoozedAt(), "every offer puts the next one off")
			never, err := e.opts.cfg.Get("", setupoffer.DisabledKey)
			require.NoError(t, err)
			assert.Equal(t, tt.wantNever, never == "true")

			e.stderr.Reset()
			e.setupAgents = nil
			e.runUnasked(t)
		})
	}
}

// Yes runs setup without --yes, so setup asks for consent before it installs
// anything.
func TestRun_YesShowsSetupConsentPrompt(t *testing.T) {
	e := newTestEnv(t)
	console := ugh.New(t)
	console.Expect(ugh.Select(testTitle)).Do(ugh.SelectOption(answerYes))
	console.Expect(ugh.Confirm("glab will install agent session hooks in ~/.claude/settings.json")).Do(ugh.Reject)
	promptIO, cleanup := cmdtest.TestIOStreamsWithConsole(t, console)
	e.opts.promptIO = promptIO
	runSetup := cmdtest.SetupCmdForTest(t, setupCmd.NewCmd, true, cmdtest.WithIOStreamsOverride(promptIO))
	e.opts.setup = func(_ context.Context, agents []string) error {
		assert.Equal(t, []string{"claude-code"}, agents)
		_, err := runSetup("--agents claude-code")
		return err
	}

	e.opts.run(promptContext(t))
	cleanup()

	assert.NoFileExists(t, filepath.Join(e.home, ".claude", "settings.json"), "declining the consent prompt installs nothing")
}

func TestRun_AgentLine(t *testing.T) {
	tests := []struct {
		name     string
		agent    string
		arrange  func(e *testEnv)
		wantLine bool
	}{
		{name: "an agent is told", agent: "claude-code", wantLine: true},
		{name: "an IDE terminal is not an agent", agent: ""},
		{
			name:    "not when governance is off",
			agent:   "codex",
			arrange: func(e *testEnv) { e.saveState(setupoffer.RepoState{CheckedAt: e.opts.now}) },
		},
		{
			name:    "not after Never",
			agent:   "codex",
			arrange: func(e *testEnv) { require.NoError(e.t, e.opts.cfg.Set("", setupoffer.DisabledKey, "true")) },
		},
		{
			name:    "not in CI",
			agent:   "codex",
			arrange: func(e *testEnv) { e.opts.inCI = true },
		},
		{
			name:    "not when it cannot be recorded",
			agent:   "codex",
			arrange: func(e *testEnv) { e.blockConfigDir() },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t)
			ios, _, stdout, stderr := cmdtest.TestIOStreams()
			e.opts.io, e.opts.promptIO, e.stdout, e.stderr = ios, ios, stdout, stderr
			e.opts.agent = tt.agent
			if tt.arrange != nil {
				tt.arrange(e)
			}

			e.opts.run(t.Context())

			assert.Empty(t, stdout.String())
			if !tt.wantLine {
				assert.Empty(t, stderr.String())
				return
			}
			assert.Equal(t, wantAgentLine, stderr.String())

			stderr.Reset()
			e.opts.now = e.opts.now.Add(23 * time.Hour)
			e.opts.run(t.Context())
			assert.Empty(t, stderr.String(), "at most once a day for each repository")

			e.opts.now = e.opts.now.Add(2 * time.Hour)
			state := e.state()
			state.CheckedAt = e.opts.now
			e.saveState(state)
			e.opts.run(t.Context())
			assert.Equal(t, wantAgentLine, stderr.String())
			assert.Empty(t, e.setupAgents)
		})
	}
}

func TestRun_LeavesTheCommandAlone(t *testing.T) {
	e := newTestEnv(t)
	t.Setenv("CI", "")
	t.Setenv("GITLAB_CI", "")
	t.Chdir(e.repo)
	tests := []struct {
		name     string
		cmd      func() *cobra.Command
		wantLine bool
	}{
		{name: "after another command", cmd: func() *cobra.Command { return commandAt("mr", "list") }, wantLine: true},
		{name: "never after glab minder", cmd: func() *cobra.Command { return commandAt("minder", "audit", "sync") }},
		{name: "never after the check it starts", cmd: func() *cobra.Command { return commandAt("minder", "setup-prompt-check") }},
		{name: "never after glab govern", cmd: func() *cobra.Command { return commandAt("govern", "audit", "sync") }},
		{name: "never after a command that serves until stopped", cmd: func() *cobra.Command { return commandAt("dependency-firewall", "job-proxy", "serve") }},
		{name: "never after glab mcp serve", cmd: func() *cobra.Command { return commandAt("mcp", "serve") }},
		{name: "never after glab help", cmd: func() *cobra.Command { return commandAt("help") }},
		{name: "never after glab alone", cmd: func() *cobra.Command { return commandAt("mr", "list").Root() }},
		{name: "never after a command group's help", cmd: func() *cobra.Command { return commandAt("mr", "list").Parent() }},
		{
			name: "never after --help",
			cmd: func() *cobra.Command {
				cmd := commandAt("mr", "list")
				cmd.Flags().Bool("help", false, "")
				require.NoError(t, cmd.Flags().Set("help", "true"))
				return cmd
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			require.NoError(t, setupoffer.Cache{e.repo: {CheckedAt: now, Governed: true, Project: "group/project"}}.Write(now))
			ios, _, stdout, stderr := cmdtest.TestIOStreams()
			_, err := io.WriteString(ios.StdOut, "command output\n")
			require.NoError(t, err)
			f := cmdtest.NewTestFactory(ios,
				cmdtest.WithConfig(e.opts.cfg),
				cmdtest.WithBuildInfo(api.BuildInfo{RunningAgent: "claude-code"}),
			)
			var ran bool

			offer(t.Context(), f, tt.cmd(), func(context.Context, []string) error {
				ran = true
				return nil
			}, e.startDetached)

			assert.Equal(t, "command output\n", stdout.String())
			if tt.wantLine {
				assert.Equal(t, wantAgentLine, stderr.String())
			} else {
				assert.Empty(t, stderr.String())
			}
			assert.False(t, ran)
			assert.Empty(t, e.started)
		})
	}
}

// Run leaves the check to the glab it starts, so that no command waits for
// Git or GitLab before it exits.
func TestRun_RunsNeitherGitNorRequests(t *testing.T) {
	e := newTestEnv(t)
	require.NoError(t, setupoffer.Cache{}.Write(e.opts.now))
	t.Setenv("CI", "")
	t.Setenv("GITLAB_CI", "")
	t.Chdir(e.repo)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	t.Cleanup(server.Close)
	lab, err := gitlab.NewClient("test-token", gitlab.WithBaseURL(server.URL+"/api/v4"))
	require.NoError(t, err)
	ios, _, stdout, stderr := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(ios,
		cmdtest.WithConfig(e.opts.cfg),
		cmdtest.WithExecutor(cmdtest.NewMockExecutor(gomock.NewController(t))),
		cmdtest.WithApiClient(cmdtest.NewTestApiClient(t, nil, "test-token", "gitlab.example.com", api.WithGitLabClient(lab))),
		cmdtest.WithBuildInfo(api.BuildInfo{RunningAgent: "claude-code"}),
	)

	offer(t.Context(), f, commandAt("mr", "list"), func(context.Context, []string) error { return nil }, e.startDetached)

	assert.Equal(t, []detachedStart{{dir: e.repo, args: []string{"minder", "setup-prompt-check", e.repo}}}, e.started)
	assert.Zero(t, requests.Load())
	assert.Empty(t, stdout.String())
	assert.Empty(t, stderr.String())
}

// commandAt returns the runnable command at path in a command tree under
// glab.
func commandAt(path ...string) *cobra.Command {
	cmd := &cobra.Command{Use: "glab"}
	for _, name := range path {
		child := &cobra.Command{Use: name}
		cmd.AddCommand(child)
		cmd = child
	}
	cmd.Run = func(*cobra.Command, []string) {}
	return cmd
}

func TestOnStderr(t *testing.T) {
	ios, _, stdout, stderr := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(true))
	ios.IsErrTTY = false

	promptIO := onStderr(ios)
	_, err := io.WriteString(promptIO.StdOut, "prompt")
	require.NoError(t, err)

	assert.Empty(t, stdout.String())
	assert.Equal(t, "prompt", stderr.String())
	assert.False(t, promptIO.IsaTTY)
	assert.True(t, ios.IsaTTY, "the command's streams are unchanged")
}
