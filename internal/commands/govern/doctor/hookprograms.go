package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/fallbacksync"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/opencodeplugin"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

const (
	// setupFix is for a hook or job that names glab by path, which setup
	// rewrites.
	setupFix = "Run 'glab minder setup' again with the glab you use, so the hooks and the job point at it"
	// agentPathFix is for a hook that runs a bare glab. Setup writes bare
	// glab again, so only the agent's PATH decides which glab runs.
	agentPathFix = "Put the glab you use first on the PATH that your agent starts with, because the hooks run the first glab on that PATH"
)

var pluginSpawnRe = regexp.MustCompile(`spawn\(\s*("(?:[^"\\]|\\.)*")\s*,\s*\[\s*"(minder|govern)"`)

// prober runs installed glab binaries, and remembers what each run returned so
// that a binary that several hooks or checks share starts once per question.
type prober struct {
	executor cmdutils.Executor
	versions map[string]probedVersion
	helps    map[[2]string]error
	timeout  time.Duration
}

type probedVersion struct {
	version string
	err     error
}

func newProber(executor cmdutils.Executor) *prober {
	return &prober{executor: executor, versions: map[string]probedVersion{}, helps: map[[2]string]error{}, timeout: 5 * time.Second}
}

// stoppedError reports a probe that the timeout or the caller stopped, which
// says nothing about whether the binary has the command.
type stoppedError struct{ msg string }

func (e *stoppedError) Error() string { return e.msg }

// run starts path with an environment that turns off the update check,
// telemetry, and prompts, so that it needs no network or input.
func (p *prober) run(ctx context.Context, path string, args []string, stdout, stderr io.Writer) error {
	probeCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	env := append(os.Environ(), "GLAB_CHECK_UPDATE=false", "GLAB_SEND_TELEMETRY=false", "GLAB_NO_MINDER_PROMPT=1", "NO_PROMPT=true", "NO_COLOR=1")
	err := p.executor.ExecWithIO(probeCtx, path, args, env, nil, stdout, stderr)
	switch {
	case ctx.Err() != nil:
		return &stoppedError{fmt.Sprintf("could not be checked: %v", ctx.Err())}
	case probeCtx.Err() != nil:
		return &stoppedError{fmt.Sprintf("did not finish '%s' within %s", strings.Join(args, " "), p.timeout)}
	}
	return err
}

func (p *prober) version(ctx context.Context, path string) (string, error) {
	if v, ok := p.versions[path]; ok {
		return v.version, v.err
	}
	var stdout bytes.Buffer
	err := p.run(ctx, path, []string{"version"}, &stdout, io.Discard)
	version := strings.TrimSpace(stdout.String())
	p.versions[path] = probedVersion{version, err}
	return version, err
}

// supports runs `path command --help`, which needs no token.
func (p *prober) supports(ctx context.Context, path, command string) error {
	key := [2]string{path, command}
	if err, ok := p.helps[key]; ok {
		return err
	}
	var out bytes.Buffer
	err := p.run(ctx, path, []string{command, "--help"}, &out, &out)
	var stopped *stoppedError
	switch {
	case errors.As(err, &stopped):
	case strings.Contains(strings.ToLower(out.String()), "unknown command"):
		err = fmt.Errorf("has no '%s' command", command)
	case err != nil:
		err = fmt.Errorf("could not run '%s --help': %w", command, err)
	}
	p.helps[key] = err
	return err
}

// hookProgram is a glab that a hook, plugin, or the job runs, as written in
// its configuration, and the glab command it runs. A program that the shell
// expands, other than the home directory, cannot be resolved here.
type hookProgram struct {
	user    string
	program string
	command string
	expands bool
}

const (
	claudeCodeHooks = "the Claude Code hooks"
	openCodePlugin  = "the OpenCode plugin"
	fallbackSyncJob = "the fallback sync job"
)

type shellWord struct {
	text    string
	raw     string
	expands bool
}

var errUnterminatedQuote = errors.New("unterminated quote")

// homeReference returns the length of a $HOME or ${HOME} at the start of s.
func homeReference(s string) int {
	if strings.HasPrefix(s, "${HOME}") {
		return len("${HOME}")
	}
	rest, ok := strings.CutPrefix(s, "$HOME")
	if !ok || (rest != "" && (rest[0] == '_' || rest[0] >= '0' && rest[0] <= '9' || rest[0] >= 'A' && rest[0] <= 'Z' || rest[0] >= 'a' && rest[0] <= 'z')) {
		return 0
	}
	return len("$HOME")
}

// shellWords splits the first n words of a POSIX shell command, which is how
// Claude Code runs hooks, including Git Bash on Windows. In double quotes a
// backslash only escapes $, `, ", \, and newline, so Windows paths keep their
// backslashes.
func shellWords(command, home string, n int) ([]shellWord, error) {
	var words []shellWord
	var word strings.Builder
	start, inWord, expands := 0, false, false
	begin := func(i int) {
		if !inWord {
			start, inWord = i, true
		}
	}
	expand := func(s string) int {
		if k := homeReference(s); k > 0 {
			word.WriteString(home)
			return k
		}
		expands = true
		if end := strings.IndexByte(s[1:], '`'); s[0] == '`' && end >= 0 {
			word.WriteString(s[:end+2])
			return end + 2
		}
		word.WriteByte(s[0])
		return 1
	}
	i := 0
	for i < len(command) && len(words) < n {
		c := command[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				words = append(words, shellWord{word.String(), command[start:i], expands})
				word.Reset()
				inWord, expands = false, false
			}
			i++
		case c == '\\':
			begin(i)
			i++
			if i < len(command) {
				word.WriteByte(command[i])
				i++
			}
		case c == '\'':
			begin(i)
			end := strings.IndexByte(command[i+1:], '\'')
			if end < 0 {
				return nil, errUnterminatedQuote
			}
			word.WriteString(command[i+1 : i+1+end])
			i += end + 2
		case c == '"':
			begin(i)
			i++
			for i < len(command) && command[i] != '"' {
				switch {
				case command[i] == '\\' && i+1 < len(command) && strings.IndexByte("$`\"\\\n", command[i+1]) >= 0:
					word.WriteByte(command[i+1])
					i += 2
				case command[i] == '$' || command[i] == '`':
					i += expand(command[i:])
				default:
					word.WriteByte(command[i])
					i++
				}
			}
			if i >= len(command) {
				return nil, errUnterminatedQuote
			}
			i++
		case c == '$' || c == '`':
			begin(i)
			i += expand(command[i:])
		case c == '~' && !inWord && (i+1 == len(command) || command[i+1] == '/'):
			begin(i)
			word.WriteString(home)
			i++
		default:
			begin(i)
			word.WriteByte(c)
			i++
		}
	}
	if inWord && len(words) < n {
		words = append(words, shellWord{word.String(), command[start:i], expands})
	}
	return words, nil
}

func isGlab(program, goos string) bool {
	base := strings.Trim(program[strings.LastIndexAny(program, `/\`)+1:], `"'`)
	if goos == "windows" {
		return strings.EqualFold(base, "glab") || strings.EqualFold(base, "glab.exe")
	}
	return base == "glab"
}

// claudeHookPrograms finds hooks that run glab's `minder audit sync`, or
// `govern audit sync` from before the rename, whether glab is bare or a path.
func claudeHookPrograms(home, goos string) []hookProgram {
	path, err := claudehooks.SettingsPath()
	if err != nil {
		dbg.Debugf("skipping the Claude Code hooks: %v", err)
		return nil
	}
	raw, err := claudehooks.LoadRawSettings(path)
	if err != nil {
		dbg.Debugf("skipping the Claude Code hooks: %v", err)
		return nil
	}
	hooks, err := claudehooks.HooksFromRaw(raw)
	if err != nil {
		dbg.Debugf("skipping the Claude Code hooks in %s: %v", path, err)
		return nil
	}
	var programs []hookProgram
	for _, event := range slices.Sorted(maps.Keys(hooks)) {
		for _, group := range hooks[event] {
			for _, hook := range group.Hooks {
				words, err := shellWords(hook.Command, home, 4)
				if err != nil {
					dbg.Debugf("skipping the Claude Code %s hook %q: %v", event, hook.Command, err)
					continue
				}
				if len(words) < 4 || (words[1].text != "minder" && words[1].text != "govern") || words[2].text != "audit" || words[3].text != "sync" {
					continue
				}
				program := words[0]
				switch {
				case program.expands && isGlab(program.raw, goos):
					dbg.Debugf("cannot resolve the glab that the Claude Code %s hook %q runs", event, hook.Command)
					programs = append(programs, hookProgram{user: claudeCodeHooks, program: program.raw, command: words[1].text, expands: true})
				case !program.expands && isGlab(program.text, goos):
					programs = append(programs, hookProgram{user: claudeCodeHooks, program: program.text, command: words[1].text})
				default:
					dbg.Debugf("skipping the Claude Code %s hook %q, which does not run glab", event, hook.Command)
				}
			}
		}
	}
	return programs
}

func openCodePluginProgram(goos string) []hookProgram {
	if goos == "windows" {
		return nil
	}
	path, err := opencodeplugin.Path()
	if err != nil {
		dbg.Debugf("skipping the OpenCode plugin: %v", err)
		return nil
	}
	state, err := opencodeplugin.Check(path)
	if err != nil {
		dbg.Debugf("skipping the OpenCode plugin: %v", err)
		return nil
	}
	if state != opencodeplugin.Current && state != opencodeplugin.Outdated {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		dbg.Debugf("skipping the OpenCode plugin: %v", err)
		return nil
	}
	match := pluginSpawnRe.FindSubmatch(data)
	if match == nil {
		dbg.Debugf("skipping the OpenCode plugin: %s does not start glab as expected", path)
		return nil
	}
	program, err := strconv.Unquote(string(match[1]))
	if err != nil {
		dbg.Debugf("skipping the OpenCode plugin: could not read the glab it starts from %s: %v", path, err)
		return nil
	}
	return []hookProgram{{user: openCodePlugin, program: program, command: string(match[2])}}
}

func fallbackJobProgram(goos, home string) []hookProgram {
	job, err := fallbacksync.ReadInstalled(goos, home)
	switch {
	case errors.Is(err, fallbacksync.ErrNotInstalled), errors.Is(err, fallbacksync.ErrUnsupportedOS):
		return nil
	case err != nil:
		dbg.Debugf("skipping the fallback sync job: %v", err)
		return nil
	}
	command := "minder"
	if job.Legacy {
		command = "govern"
	}
	return []hookProgram{{user: fallbackSyncJob, program: job.GlabPath, command: command}}
}

type programGroup struct {
	program string
	path    string
	command string
	users   []string
	bare    bool
	expands bool
	lookErr error
}

func (g *programGroup) subject() string {
	names := g.users
	verb := "runs"
	if len(names) > 1 || names[0] == claudeCodeHooks {
		verb = "run"
	}
	who := strings.Join(names, " and ")
	if len(names) > 2 {
		who = strings.Join(names[:len(names)-1], ", ") + ", and " + names[len(names)-1]
	}
	if !g.bare || g.lookErr != nil {
		return fmt.Sprintf("%s %s %s", who, verb, g.program)
	}
	return fmt.Sprintf("%s %s %s from PATH (%s in this shell, but the agent's PATH can differ)", who, verb, g.program, g.path)
}

func (g *programGroup) onlyJob() bool {
	return len(g.users) == 1 && g.users[0] == fallbackSyncJob
}

// groupPrograms resolves a bare program name through PATH. The agent starts
// hooks with its own PATH, which this shell's PATH only approximates.
func groupPrograms(executor cmdutils.Executor, programs []hookProgram) []*programGroup {
	type lookup struct {
		path string
		err  error
	}
	looked := map[string]lookup{}
	var groups []*programGroup
	index := map[[3]string]*programGroup{}
	for _, p := range programs {
		path, lookErr := p.program, error(nil)
		bare := !p.expands && !strings.ContainsAny(p.program, `/\`)
		if bare {
			l, ok := looked[p.program]
			if !ok {
				l.path, l.err = executor.LookPath(p.program)
				if l.err != nil {
					l.path = ""
				}
				looked[p.program] = l
			}
			path, lookErr = l.path, l.err
		}
		key := [3]string{p.program, path, p.command}
		g, ok := index[key]
		if !ok {
			g = &programGroup{program: p.program, path: path, command: p.command, bare: bare, expands: p.expands, lookErr: lookErr}
			index[key] = g
			groups = append(groups, g)
		}
		if !slices.Contains(g.users, p.user) {
			g.users = append(g.users, p.user)
		}
	}
	return groups
}

func checkHookPrograms(ctx context.Context, p *prober, goos string, running api.BuildInfo) checkResult {
	const name = "glab run by hooks"

	home, err := os.UserHomeDir()
	if err != nil {
		return checkResult{name: name, ok: false, message: fmt.Sprintf("could not determine home directory: %v", err)}
	}

	programs := slices.Concat(claudeHookPrograms(home, goos), openCodePluginProgram(goos), fallbackJobProgram(goos, home))
	if len(programs) == 0 {
		return checkResult{name: name, ok: true, message: "not installed; no hook, OpenCode plugin, or fallback sync job runs glab"}
	}

	want := fallbacksync.BuildVersion(running)
	result := checkResult{name: name, ok: true}
	var messages []string
	needsPathFix, needsSetupFix := false, false
	for _, g := range groupPrograms(p.executor, programs) {
		if g.expands {
			messages = append(messages, g.subject()+", which could not be checked because the shell expands it")
			continue
		}
		problem, warning := g.probe(ctx, p, goos, want)
		switch {
		case problem != "":
			result.ok = false
			messages = append(messages, fmt.Sprintf("%s, %s", g.subject(), problem))
		case warning != "":
			result.warn = true
			messages = append(messages, fmt.Sprintf("%s, %s", g.subject(), warning))
		default:
			messages = append(messages, g.subject())
			continue
		}
		needsPathFix = needsPathFix || g.bare
		needsSetupFix = needsSetupFix || !g.bare
	}
	result.message = strings.Join(messages, "; ")
	var fixes []string
	if needsPathFix {
		fixes = append(fixes, agentPathFix)
	}
	if needsSetupFix {
		fixes = append(fixes, setupFix)
	}
	result.fix = strings.Join(fixes, ". ")
	return result
}

// probe returns a problem that stops the hooks from syncing, or a warning
// that they run a different glab build. A glab that only the job runs is just
// asked for its minder command, because the fallback sync check already
// fails when that glab is missing or a different build: the job runs a
// pinned path, while a hook may find another glab on PATH.
func (g *programGroup) probe(ctx context.Context, p *prober, goos, want string) (string, string) {
	if g.onlyJob() {
		if _, err := os.Stat(g.path); err != nil {
			return "", ""
		}
		if err := p.supports(ctx, g.path, g.command); err != nil {
			return "which " + err.Error(), ""
		}
		return "", ""
	}
	if g.lookErr != nil {
		return fmt.Sprintf("but %s is not in this shell's PATH (the agent's PATH can differ)", g.program), ""
	}
	info, err := os.Stat(g.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "which does not exist", ""
	case err != nil:
		return fmt.Sprintf("which could not be checked: %v", err), ""
	case info.IsDir() || (goos != "windows" && info.Mode().Perm()&0o111 == 0):
		return "which is not executable", ""
	}
	if err := p.supports(ctx, g.path, g.command); err != nil {
		return "which " + err.Error(), ""
	}
	got, err := p.version(ctx, g.path)
	switch {
	case err != nil:
		return "", fmt.Sprintf("whose version could not be read: %v", err)
	case got != want:
		return "", fmt.Sprintf("which reports %q, not %q like this glab", got, want)
	}
	return "", ""
}
