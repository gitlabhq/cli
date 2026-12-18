// Package fallbacksync manages the scheduled job that runs
// `glab minder audit sync --all` when agent hooks fail to sync a session.
// On Linux, InstalledClaudeConfigDir asks systemctl when it can. Otherwise, and
// always for ReadInstalled, glab reads only the unit it wrote to
// ~/.config/systemd/user and that unit's own drop-ins, and returns an
// *OverrideError when another unit or drop-in under ~/.config/systemd/user or
// user.control can change the job. It does not check the user manager's
// environment (user.conf) or aliases of the unit.
package fallbacksync

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/opencodeplugin"
	"gitlab.com/gitlab-org/cli/internal/commands/version"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/systemd"
)

const (
	launchdLabel       = "com.gitlab.glab-govern-audit-sync"
	systemdServiceName = "glab-govern-audit-sync.service"
	systemdTimerName   = "glab-govern-audit-sync.timer"

	// Interval is how often the scheduled job runs.
	Interval = 30 * time.Minute
)

// ErrUnsupportedOS is returned on platforms without launchd or systemd.
var ErrUnsupportedOS = errors.New("fallback periodic sync is supported only on macOS and Linux")

// Unit is a file that makes up the scheduled job.
type Unit struct {
	Path    string
	Content string
}

// Job is what the scheduled job runs.
type Job struct {
	GlabPath string
	// ConfigDir is passed to the job as GLAB_CONFIG_DIR. launchd and systemd
	// start jobs without the user's shell environment, so without it a
	// custom GLAB_CONFIG_DIR or XDG_CONFIG_HOME would point the job at a
	// different directory from the hooks.
	ConfigDir string
	// ClaudeConfigDir is passed to the job as CLAUDE_CONFIG_DIR when set, so
	// the job reads the same Claude Code settings that setup wrote.
	ClaudeConfigDir string
}

// Supported reports whether the scheduled job can be installed on goos.
func Supported(goos string) bool {
	return goos == "darwin" || goos == "linux"
}

// InvalidJobError is returned for a job value that cannot be saved in the
// job's files. Install returns it before it changes anything.
type InvalidJobError struct {
	Value string
}

func (e *InvalidJobError) Error() string {
	return fmt.Sprintf("%q contains a control character or invalid UTF-8, which cannot be saved in the job's files", e.Value)
}

// RemovedError is returned by Install when it removed the previous job but
// could not load the new one. Its other errors, except PartlyReplacedError,
// leave the previous job's files as they were.
type RemovedError struct {
	Err error
	// MayStillRun reports that launchd or systemd may still run the
	// previous job, as glab could not confirm that it unloaded it.
	MayStillRun bool
}

func (e *RemovedError) Error() string { return e.Err.Error() }

func (e *RemovedError) Unwrap() error { return e.Err }

// PartlyReplacedError is returned by Install when moving a new file into
// place failed after an earlier one was moved, so that the previous job's
// files are partly replaced.
type PartlyReplacedError struct {
	Err error
}

func (e *PartlyReplacedError) Error() string { return e.Err.Error() }

func (e *PartlyReplacedError) Unwrap() error { return e.Err }

// Units returns the files that define the scheduled job on goos.
func Units(goos, home string, job Job) ([]Unit, error) {
	for _, v := range []string{job.GlabPath, job.ConfigDir, job.ClaudeConfigDir} {
		if strings.ContainsFunc(v, unicode.IsControl) || !utf8.ValidString(v) {
			return nil, &InvalidJobError{Value: v}
		}
	}
	switch goos {
	case "darwin":
		return []Unit{{Path: launchdPlistPath(home), Content: launchdPlist(job)}}, nil
	case "linux":
		dir := systemdDir(home)
		return []Unit{
			{Path: filepath.Join(dir, systemdServiceName), Content: systemdService(job)},
			{Path: filepath.Join(dir, systemdTimerName), Content: systemdTimer()},
		}, nil
	default:
		return nil, ErrUnsupportedOS
	}
}

// Description names the scheduled job for prompts and help text.
func Description(goos string) string {
	switch goos {
	case "darwin":
		return fmt.Sprintf("a launchd agent (%s)", launchdPlistPath("~"))
	case "linux":
		return fmt.Sprintf("a systemd user timer (%s)", filepath.Join(systemdDir("~"), systemdTimerName))
	default:
		return "a scheduled job"
	}
}

func launchdPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
}

func systemdDir(home string) string {
	return filepath.Join(home, ".config", "systemd", "user")
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func launchdPlist(job Job) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
        <string>minder</string>
        <string>audit</string>
        <string>sync</string>
        <string>--all</string>
        <string>--silent</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>GLAB_CONFIG_DIR</key>
        <string>%s</string>%s
    </dict>
    <key>StartInterval</key>
    <integer>%d</integer>
    <key>RunAtLoad</key>
    <false/>
</dict>
</plist>
`, launchdLabel, xmlEscape(job.GlabPath), xmlEscape(job.ConfigDir), launchdClaudeConfigDir(job), int(Interval.Seconds()))
}

func launchdClaudeConfigDir(job Job) string {
	if job.ClaudeConfigDir == "" {
		return ""
	}
	return "\n        <key>CLAUDE_CONFIG_DIR</key>\n        <string>" + xmlEscape(job.ClaudeConfigDir) + "</string>"
}

// systemdService defines the job's service. systemd does not substitute
// $VAR in the executable, only in the arguments, so its $ is not escaped.
// It is in argv[0], which glab does not read.
func systemdService(job Job) string {
	return fmt.Sprintf(`[Unit]
Description=GitLab AI agent governance fallback sync

[Service]
Type=oneshot
Environment="GLAB_CONFIG_DIR=%s"
%sExecStart="%s" minder audit sync --all --silent
`, systemd.Quote(job.ConfigDir), systemdClaudeConfigDir(job), systemd.Quote(job.GlabPath))
}

func systemdClaudeConfigDir(job Job) string {
	if job.ClaudeConfigDir == "" {
		return ""
	}
	return `Environment="CLAUDE_CONFIG_DIR=` + systemd.Quote(job.ClaudeConfigDir) + "\"\n"
}

func systemdTimer() string {
	return fmt.Sprintf(`[Unit]
Description=GitLab AI agent governance fallback sync timer

[Timer]
OnBootSec=5min
OnUnitActiveSec=%dmin

[Install]
WantedBy=timers.target
`, int(Interval.Minutes()))
}

// Install writes the job's files and loads the job, replacing any existing one.
func Install(ctx context.Context, executor cmdutils.Executor, goos, home string, job Job, uid int) error {
	units, err := Units(goos, home, job)
	if err != nil {
		return err
	}
	previous := previousJobMayExist(goos, home, units)
	if err := writeUnits(units); err != nil {
		return err
	}

	if reloaded, err := load(ctx, executor, goos, units, uid); err != nil {
		// Leaving the files would make doctor report a half-installed job,
		// for example where there is no user launchd domain or systemd bus.
		return removeUnloaded(ctx, executor, goos, units, uid, previous || reloaded, err)
	}
	return nil
}

// previousJobMayExist reports whether any of the job's files exist, or on
// systemd the link that enabling its timer leaves, which outlives unit files
// removed by hand. It reports true when it cannot tell.
func previousJobMayExist(goos, home string, units []Unit) bool {
	paths := make([]string, 0, len(units)+1)
	for _, u := range units {
		paths = append(paths, u.Path)
	}
	if goos != "darwin" {
		paths = append(paths, filepath.Join(systemdDir(home), "timers.target.wants", systemdTimerName))
	}
	return slices.ContainsFunc(paths, func(path string) bool {
		_, err := os.Lstat(path)
		return !errors.Is(err, fs.ErrNotExist)
	})
}

// writeUnits writes every unit to a temporary file before it replaces any,
// so that a failed write leaves the previous job's files as they were.
func writeUnits(units []Unit) error {
	temps := make([]string, 0, len(units))
	defer func() {
		for _, t := range temps {
			_ = os.Remove(t)
		}
	}()
	for _, u := range units {
		dir := filepath.Dir(u.Path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("could not create %s: %w", dir, err)
		}
		f, err := os.CreateTemp(dir, "."+filepath.Base(u.Path)+".*")
		if err != nil {
			return fmt.Errorf("could not write %s: %w", u.Path, err)
		}
		temps = append(temps, f.Name())
		_, err = f.WriteString(u.Content)
		err = errors.Join(err, f.Chmod(0o644), f.Close())
		if err != nil {
			return fmt.Errorf("could not write %s: %w", u.Path, err)
		}
	}
	for i, u := range units {
		if err := os.Rename(temps[i], u.Path); err != nil {
			err = fmt.Errorf("could not write %s: %w", u.Path, err)
			if i > 0 {
				return &PartlyReplacedError{Err: err}
			}
			return err
		}
	}
	temps = nil
	return nil
}

// removeUnloaded removes the files of a job that did not load. systemd
// keeps running a timer it has loaded until it is disabled and its files
// are reloaded, so that is done too, and launchd is asked whether it still
// has the job. mayBeLoaded is false when systemd read none of the job's
// files, as when there was no previous job and the first reload failed:
// then nothing of glab's can still run, even if systemd cannot be reached.
func removeUnloaded(ctx context.Context, executor cmdutils.Executor, goos string, units []Unit, uid int, mayBeLoaded bool, loadErr error) error {
	removed := &RemovedError{Err: loadErr}
	if goos != "darwin" {
		if err := run(ctx, executor, "systemctl", "--user", "disable", "--now", systemdTimerName); err != nil {
			dbg.Debugf("could not disable the job that did not load: %v", err)
			removed.MayStillRun = mayBeLoaded
		}
	}
	for _, u := range units {
		if err := os.Remove(u.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removed.Err = errors.Join(removed.Err, err)
		}
	}
	switch goos {
	case "darwin":
		// launchctl print exits non-zero when the label is not loaded.
		_, err := executor.ExecWithCombinedOutput(ctx, "launchctl", []string{"print", launchdTarget(uid)}, nil)
		removed.MayStillRun = removed.MayStillRun || !exited(err)
	default:
		if err := run(ctx, executor, "systemctl", "--user", "daemon-reload"); err != nil {
			dbg.Debugf("could not reload systemd after removing the job: %v", err)
			removed.MayStillRun = removed.MayStillRun || mayBeLoaded
		}
	}
	return removed
}

// load loads the job. It reports whether the service manager may have read
// the job's files, which systemd has not when its first reload fails.
func load(ctx context.Context, executor cmdutils.Executor, goos string, units []Unit, uid int) (bool, error) {
	switch goos {
	case "darwin":
		// bootstrap fails if the label is already loaded, and bootout fails if it is not.
		_, _ = executor.ExecWithCombinedOutput(ctx, "launchctl", []string{"bootout", launchdTarget(uid)}, nil)
		return true, run(ctx, executor, "launchctl", "bootstrap", fmt.Sprintf("gui/%d", uid), units[0].Path)
	default:
		if err := run(ctx, executor, "systemctl", "--user", "daemon-reload"); err != nil {
			return false, err
		}
		return true, run(ctx, executor, "systemctl", "--user", "enable", "--now", systemdTimerName)
	}
}

// Uninstall unloads the job and removes its files. It reports whether any
// files were removed.
func Uninstall(ctx context.Context, executor cmdutils.Executor, goos, home string, uid int) (bool, error) {
	units, err := Units(goos, home, Job{})
	if err != nil {
		return false, err
	}

	// Unloading fails when the job is not loaded, which is the state we want.
	switch goos {
	case "darwin":
		_, _ = executor.ExecWithCombinedOutput(ctx, "launchctl", []string{"bootout", launchdTarget(uid)}, nil)
	default:
		_, _ = executor.ExecWithCombinedOutput(ctx, "systemctl", []string{"--user", "disable", "--now", systemdTimerName}, nil)
	}

	removed := false
	for _, u := range units {
		err := os.Remove(u.Path)
		switch {
		case err == nil:
			removed = true
		case errors.Is(err, fs.ErrNotExist):
		default:
			return removed, fmt.Errorf("could not remove %s: %w", u.Path, err)
		}
	}

	if removed && goos == "linux" {
		if err := run(ctx, executor, "systemctl", "--user", "daemon-reload"); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

func launchdTarget(uid int) string {
	return fmt.Sprintf("gui/%d/%s", uid, launchdLabel)
}

func run(ctx context.Context, executor cmdutils.Executor, name string, args ...string) error {
	if out, err := executor.ExecWithCombinedOutput(ctx, name, args, nil); err != nil {
		return fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out)
	}
	return nil
}

// ErrNotInstalled is returned by ReadInstalled and InstalledBinary when the
// job's files are absent.
var ErrNotInstalled = errors.New("fallback periodic sync is not installed")

// InstalledBinary returns the glab path that the installed job runs.
func InstalledBinary(goos, home string) (string, error) {
	job, err := ReadInstalled(goos, home)
	return job.GlabPath, err
}

// Installed describes the installed job.
type Installed struct {
	// GlabPath is the glab that the job runs.
	GlabPath string
	// Legacy reports whether the job runs glab govern, as jobs that glab
	// versions before the rename to glab minder installed do.
	Legacy bool
}

// ReadInstalled reads the installed job. On systemd, it never asks systemctl:
// it reads the first ExecStart= of the service in ~/.config/systemd/user, after
// the service's own drop-ins. It returns an *OverrideError when another unit or
// drop-in under ~/.config/systemd/user or user.control can change the job, and
// an error for what glab might read differently from systemd.
func ReadInstalled(goos, home string) (Installed, error) {
	data, err := readJob(goos, home)
	if err != nil {
		return Installed{}, err
	}
	if goos == "darwin" {
		path, err := plistProgram(data)
		return Installed{GlabPath: path, Legacy: strings.Contains(string(data), "<string>govern</string>")}, err
	}
	files, err := systemdServiceFiles(home)
	if err != nil {
		return Installed{}, err
	}
	settings, err := systemdServiceSettings(files)
	if err != nil {
		return Installed{}, err
	}
	commands := systemdValues(settings, "ExecStart")
	if len(commands) == 0 {
		return Installed{}, fmt.Errorf("could not find ExecStart in %s", filepath.Join(systemdDir(home), systemdServiceName))
	}
	path, err := systemdExecPath(commands[0])
	if err != nil {
		return Installed{}, fmt.Errorf("could not read ExecStart=%s: %w", commands[0], err)
	}
	words, err := systemdWords(commands[0], 4)
	legacy := err == nil && len(words) == 4 && slices.Equal(words[1:], []string{"govern", "audit", "sync"})
	return Installed{GlabPath: path, Legacy: legacy}, nil
}

// InstalledClaudeConfigDir returns the CLAUDE_CONFIG_DIR that the installed
// job runs with, or "" if it has none. On systemd, it asks systemctl for the
// loaded service's environment when executor is not nil, which covers every
// drop-in. Otherwise, or when systemctl cannot tell, it reads only the service
// in ~/.config/systemd/user and its own drop-ins. It then returns an
// *OverrideError when another unit or drop-in under ~/.config/systemd/user or
// user.control can change the job, and an error for what glab might read
// differently from systemd and for EnvironmentFile=, UnsetEnvironment= or
// PassEnvironment=. Neither reads the user manager's own environment.
func InstalledClaudeConfigDir(ctx context.Context, executor cmdutils.Executor, goos, home string) (string, error) {
	data, err := readJob(goos, home)
	if err != nil {
		return "", err
	}
	var dir string
	switch {
	case goos == "darwin":
		if dir, err = plistEnv(data, "CLAUDE_CONFIG_DIR"); err != nil {
			return "", err
		}
	case executor != nil:
		v, ok, err := systemctlEnv(ctx, executor, "CLAUDE_CONFIG_DIR")
		if err != nil {
			return "", fmt.Errorf("could not read CLAUDE_CONFIG_DIR: %w", err)
		}
		if ok {
			dir = v
			break
		}
		fallthrough
	default:
		files, err := systemdServiceFiles(home)
		if err != nil {
			return "", err
		}
		if dir, err = systemdEnv(files, "CLAUDE_CONFIG_DIR"); err != nil {
			return "", fmt.Errorf("could not read CLAUDE_CONFIG_DIR: %w", err)
		}
	}
	if dir != "" && !filepath.IsAbs(dir) {
		return "", fmt.Errorf("CLAUDE_CONFIG_DIR is not an absolute path: %q", dir)
	}
	return dir, nil
}

// readJob reads the job's main file: the plist, or the systemd service.
func readJob(goos, home string) ([]byte, error) {
	units, err := Units(goos, home, Job{})
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(units[0].Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotInstalled
	}
	return data, err
}

// plistNode is an element of a plist, with its children in order, which a
// dictionary needs to pair each key with its value.
type plistNode struct {
	XMLName xml.Name
	Text    string      `xml:",chardata"`
	Nodes   []plistNode `xml:",any"`
}

// plistEnv returns the value of name in the EnvironmentVariables dictionary
// of a launchd plist, or "" if it has none.
func plistEnv(data []byte, name string) (string, error) {
	var doc struct {
		Dict plistNode `xml:"dict"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("could not parse plist: %w", err)
	}
	env, ok := plistValue(doc.Dict, "EnvironmentVariables")
	if !ok || env.XMLName.Local != "dict" {
		return "", nil
	}
	if v, ok := plistValue(env, name); ok && v.XMLName.Local == "string" {
		return v.Text, nil
	}
	return "", nil
}

// plistValue returns the value of key in dict.
func plistValue(dict plistNode, key string) (plistNode, bool) {
	for i := 0; i+1 < len(dict.Nodes); i++ {
		if dict.Nodes[i].XMLName.Local == "key" && dict.Nodes[i].Text == key {
			return dict.Nodes[i+1], true
		}
	}
	return plistNode{}, false
}

func plistProgram(data []byte) (string, error) {
	var doc struct {
		Dict struct {
			Keys   []string `xml:"key"`
			Arrays []struct {
				Strings []string `xml:"string"`
			} `xml:"array"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("could not parse plist: %w", err)
	}
	if len(doc.Dict.Arrays) == 0 || len(doc.Dict.Arrays[0].Strings) == 0 {
		return "", errors.New("plist has no ProgramArguments")
	}
	return doc.Dict.Arrays[0].Strings[0], nil
}

// JobState is what the system reports about the installed job.
type JobState struct {
	Loaded bool
	// Ran reports whether the job has finished at least once since it was loaded.
	Ran      bool
	ExitCode int
}

// State asks launchd or systemd whether the job is loaded and how its last
// run exited. It catches runs that fail before they can write a Status, such
// as a glab binary that does not support --all.
func State(ctx context.Context, executor cmdutils.Executor, goos string, uid int) (JobState, error) {
	switch goos {
	case "darwin":
		out, err := executor.ExecWithCombinedOutput(ctx, "launchctl", []string{"print", launchdTarget(uid)}, nil)
		if exited(err) {
			// launchctl print exits non-zero when the label is not loaded.
			return JobState{}, nil
		}
		if err != nil {
			return JobState{}, fmt.Errorf("launchctl print: %w", err)
		}
		return launchdState(string(out)), nil
	case "linux":
		_, err := executor.ExecWithCombinedOutput(ctx, "systemctl", []string{"--user", "is-active", "--quiet", systemdTimerName}, nil)
		if exited(err) {
			return JobState{}, nil
		}
		if err != nil {
			return JobState{}, fmt.Errorf("systemctl --user is-active: %w", err)
		}
		out, err := executor.ExecWithCombinedOutput(ctx, "systemctl", []string{"--user", "show", systemdServiceName, "--property=ExecMainStartTimestampMonotonic,ExecMainStatus"}, nil)
		if err != nil {
			return JobState{}, fmt.Errorf("systemctl --user show %s: %w\n%s", systemdServiceName, err, out)
		}
		return systemdState(string(out)), nil
	default:
		return JobState{}, ErrUnsupportedOS
	}
}

// exited reports whether err is a command exiting with a non-zero status, as
// opposed to the command failing to start.
func exited(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr)
}

func launchdState(out string) JobState {
	state := JobState{Loaded: true}
	for line := range strings.Lines(out) {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "last exit code = ")
		if !ok {
			continue
		}
		// The value is "(never exited)" before the first run.
		first, _, _ := strings.Cut(value, " ")
		if code, err := strconv.Atoi(first); err == nil {
			state.Ran = true
			state.ExitCode = code
		}
		break
	}
	return state
}

func systemdState(out string) JobState {
	state := JobState{Loaded: true}
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "ExecMainStartTimestampMonotonic":
			state.Ran = value != "" && value != "0"
		case "ExecMainStatus":
			state.ExitCode, _ = strconv.Atoi(value)
		}
	}
	return state
}

// Status records the outcome of the most recent `glab minder audit sync --all` run.
type Status struct {
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Paused     []string  `json:"paused,omitempty"`
	// GovernanceNotEnabled lists the projects, as host/path, whose activity
	// was not uploaded because GitLab has AI Governance or external agent
	// capture turned off for them. That activity is dropped, not uploaded
	// once they are turned on. These are expected for a user who works in many
	// projects, so they are not errors.
	GovernanceNotEnabled []string `json:"governance_not_enabled,omitempty"`
	// ProjectNotFound lists the projects, as host/path, that GitLab answered
	// 404 for: deleted, renamed, or not visible to the user. Like
	// GovernanceNotEnabled, these are expected and are not errors.
	ProjectNotFound []string `json:"project_not_found,omitempty"`
	// NoToken lists the GitLab hosts the run found no token for and could not
	// sync a session on. It looked up their projects anonymously, so their
	// private projects are in ProjectNotFound too.
	NoToken []string `json:"no_token,omitempty"`
	// AgentTypeNotSupported lists agent types a GitLab host does not accept
	// yet, as "<agent> on <host>". Their sessions are not uploaded, then or
	// after an upgrade.
	AgentTypeNotSupported []string `json:"agent_type_not_supported,omitempty"`
	// Skipped explains why discovered sessions were not synced, for example
	// a Cursor workspace that matches several directories.
	Skipped           []string `json:"skipped,omitempty"`
	SessionsSynced    int      `json:"sessions_synced"`
	SessionsCompleted int      `json:"sessions_completed"`
	EventsPosted      int      `json:"events_posted"`
	// EventsTooLarge counts events skipped because GitLab cannot accept them.
	EventsTooLarge int      `json:"events_too_large,omitempty"`
	Errors         []string `json:"errors,omitempty"`
}

// ErrNoStatus is returned by ReadStatus when no run has been recorded.
var ErrNoStatus = errors.New("no fallback sync run recorded")

func statusPath() string {
	return filepath.Join(gaig.StateDir(), "fallback-sync-status.json")
}

// WriteStatus replaces the recorded status of the last run.
func WriteStatus(s Status) error {
	path := statusPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(s) //nolint:forbidigo // writing to disk, not stdout
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// ReadStatus returns the recorded status of the last run.
func ReadStatus() (*Status, error) {
	data, err := os.ReadFile(statusPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoStatus
	}
	if err != nil {
		return nil, err
	}
	var s Status
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("could not parse fallback sync status: %w", err)
	}
	return &s, nil
}

// DiscoverableAgents are the agents whose sessions the scheduled job can find
// by scanning their transcripts, without hooks.
var DiscoverableAgents = []string{"codex", "cursor"}

// HookAgents are the agents that glab installs a hook or plugin for, which
// syncs their sessions as they run.
var HookAgents = []string{"claude-code", "opencode"}

func discoveredAgentsPath() string {
	return filepath.Join(gaig.StateDir(), "discovered-agents.json")
}

func hookAgentsPath() string {
	return filepath.Join(gaig.StateDir(), "hook-agents.json")
}

// SetDiscoveredAgents replaces the agents whose sessions the scheduled job
// discovers.
func SetDiscoveredAgents(agents []string) error {
	return writeJSON(discoveredAgentsPath(), agents)
}

// agentsListError is an error reading a file in which setup lists the agents
// it set up. Uninstalling removes those files.
type agentsListError struct{ err error }

func (e *agentsListError) Error() string { return e.err.Error() }

func (e *agentsListError) Unwrap() error { return e.err }

// AgentsReadFix says how to fix err, an error working out which agents are set
// up. Uninstalling only helps when setup's own lists are unreadable, because
// it doesn't change the Claude Code settings or the OpenCode plugin.
func AgentsReadFix(err error) string {
	if errors.As(err, new(*agentsListError)) {
		return "fix it, or run 'glab minder setup --uninstall' to start again"
	}
	return "fix it, then run 'glab minder setup' again"
}

// DiscoveredAgents returns the agents whose sessions the scheduled job
// discovers. None are discovered until setup enables them.
func DiscoveredAgents() ([]string, error) {
	agents, _, err := readAgents(discoveredAgentsPath())
	return agents, err
}

// SetHookAgents records the agents setup installed a hook or plugin for.
func SetHookAgents(agents []string) error {
	return writeJSON(hookAgentsPath(), agents)
}

// ForgetHookAgents forgets the agents recorded by SetHookAgents.
func ForgetHookAgents() error {
	return ignoreNotExist(os.Remove(hookAgentsPath()))
}

// RecordedHookAgents returns the agents setup recorded with SetHookAgents, and
// false if setup has recorded nothing. ResolvedHookAgents also covers glab
// versions that did not record them.
func RecordedHookAgents() ([]string, bool, error) {
	return readAgents(hookAgentsPath())
}

// ResolvedHookAgents returns the agents that setup has set up a hook or plugin
// for. glab versions that did not record them are judged by what is installed:
// the Claude Code hooks in the settings file at claudeSettings, and the
// OpenCode plugin.
func ResolvedHookAgents(claudeSettings string) ([]string, error) {
	agents, recorded, err := RecordedHookAgents()
	if err != nil || recorded {
		return agents, err
	}

	agents = []string{}
	claude, err := claudehooks.SyncHookInstalled(claudeSettings)
	if err != nil {
		return nil, err
	}
	if claude {
		agents = append(agents, "claude-code")
	}
	plugin, err := opencodeplugin.Path()
	if err != nil {
		return nil, err
	}
	switch state, err := opencodeplugin.Check(plugin); {
	case err != nil:
		return nil, err
	case state == opencodeplugin.Current, state == opencodeplugin.Outdated:
		agents = append(agents, "opencode")
	}
	return agents, nil
}

// DefaultHookAgents returns the agents a setup without --agents sets up: those
// set up earlier, or Claude Code when no agent is set up at all.
func DefaultHookAgents(setUp, discovered []string) []string {
	if len(setUp) == 0 && len(discovered) == 0 {
		return []string{"claude-code"}
	}
	return setUp
}

// AgentSetup records when setup first set up an agent.
type AgentSetup struct {
	SetUpAt time.Time `json:"set_up_at"`
	// History reports that the user agreed to upload the agent's activity
	// from before SetUpAt too.
	History bool `json:"history,omitempty"`
	// ClaudeSettings are the absolute settings files setup wrote glab's
	// Claude Code hooks to. Uninstall reads them; records from older glab
	// versions do not have them.
	ClaudeSettings []string `json:"claude_settings,omitempty"`
}

// AgentSetups are the recorded setups, by agent. Agents set up by glab
// versions that did not record them are missing.
type AgentSetups map[string]AgentSetup

// UploadsFrom returns the time from which agent's activity is uploaded, or the
// zero time when there is no such limit: the user opted in to its history, or
// setup did not record it. Uploading history for an agent set up before glab
// recorded setups keeps what that user agreed to, until they run setup again.
func (s AgentSetups) UploadsFrom(agent string) time.Time {
	setup, ok := s[agent]
	if !ok || setup.History {
		return time.Time{}
	}
	return setup.SetUpAt
}

func agentSetupsPath() string {
	return filepath.Join(gaig.StateDir(), "agent-setups.json")
}

// ReadAgentSetups returns the recorded agent setups.
func ReadAgentSetups() (AgentSetups, error) {
	setups := AgentSetups{}
	if _, err := readJSON(agentSetupsPath(), &setups); err != nil {
		return nil, err
	}
	return setups, nil
}

// SetAgentSetups replaces the recorded agent setups.
func SetAgentSetups(setups AgentSetups) error {
	return writeJSON(agentSetupsPath(), setups)
}

func readAgents(path string) ([]string, bool, error) {
	var agents []string
	recorded, err := readJSON(path, &agents)
	if err != nil {
		return nil, false, err
	}
	return agents, recorded, nil
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(v) //nolint:forbidigo // writing to disk, not stdout
	if err != nil {
		return err
	}
	return gaig.WriteFileAtomic(path, data)
}

func ignoreNotExist(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// readJSON decodes the file at path into v, and reports false if there is no
// such file.
func readJSON(path string, v any) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, &agentsListError{err}
	}
	if err := json.Unmarshal(data, v); err != nil {
		return false, &agentsListError{fmt.Errorf("could not parse %s: %w", path, err)}
	}
	return true, nil
}

// BuildVersion returns what `glab version` prints for the build described by
// info.
func BuildVersion(info api.BuildInfo) string {
	return strings.TrimSpace(version.Scheme(info.Version, info.Commit))
}

// BinaryVersion runs `glab version` with the glab binary at path.
func BinaryVersion(ctx context.Context, executor cmdutils.Executor, path string) (string, error) {
	var stdout bytes.Buffer
	if err := executor.ExecWithIO(ctx, path, []string{"version"}, nil, nil, &stdout, io.Discard); err != nil {
		return "", err
	}
	return strings.TrimSpace(stdout.String()), nil
}
