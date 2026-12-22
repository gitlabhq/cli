package cilog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/fsx"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/verdict"
)

type Session struct {
	StartedAt string `json:"startedAt"`
	Command   string `json:"command"`
}

type Log struct {
	SchemaVersion int             `json:"schemaVersion"`
	Session       Session         `json:"session"`
	Entries       []verdict.Entry `json:"entries"`
	Pauses        []Pause         `json:"rateLimitPauses,omitempty"`
	// Warnings are the job-level proxy's warnings raised after it became
	// ready. Its own output never reaches the job log, so ci-summary prints
	// them.
	Warnings []string `json:"proxyWarnings,omitempty"`

	seen         map[string]struct{}
	seenPauses   map[Pause]struct{}
	seenWarnings map[string]struct{}
}

// Pause is one pause of the Dependency Firewall checks while GitLab rate
// limited them. A run writes its pauses so ci-summary can explain a job that
// stalled while its package manager waited.
type Pause struct {
	Start   string `json:"start"`
	Seconds int    `json:"seconds"`
	Limit   string `json:"limit,omitempty"`
}

// NewPause returns the record of a pause that started at start and lasted wait.
func NewPause(start time.Time, wait time.Duration, limit string) Pause {
	return Pause{
		Start:   start.UTC().Format(time.RFC3339Nano),
		Seconds: int(wait.Round(time.Second) / time.Second),
		Limit:   limit,
	}
}

// DirEnv names a directory whose CI log ci-summary reads in addition to the
// working directory's. `job-proxy start` sets it to where the job-level proxy
// writes, so a job that changes directory before ci-summary still sees blocks.
const DirEnv = "GLAB_DF_CI_LOG_DIR"

func Path(baseDir string) string {
	return filepath.Join(baseDir, ".gitlab", "df", "ci-log.json")
}

// LockPath is the sidecar advisory-lock file guarding the Load -> Append ->
// Save sequence against concurrent "glab df run" invocations in one job. It is
// kept separate from the log file so the lock never conflicts with Save's
// whole-file atomic rename, which replaces the log's inode.
func LockPath(baseDir string) string {
	return filepath.Join(baseDir, ".gitlab", "df", "ci-log.lock")
}

func New(command string) *Log {
	return &Log{
		SchemaVersion: 1,
		Session:       Session{StartedAt: time.Now().UTC().Format(time.RFC3339), Command: command},
		seen:          map[string]struct{}{},
	}
}

func Load(baseDir string) (*Log, error) {
	l := &Log{SchemaVersion: 1, seen: map[string]struct{}{}}
	raw, err := os.ReadFile(Path(baseDir))
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, l); err != nil {
		return nil, err
	}
	l.seen = map[string]struct{}{}
	for _, e := range l.Entries {
		l.seen[e.Key()] = struct{}{}
	}
	l.seenPauses = map[Pause]struct{}{}
	for _, p := range l.Pauses {
		l.seenPauses[p] = struct{}{}
	}
	l.seenWarnings = map[string]struct{}{}
	for _, w := range l.Warnings {
		l.seenWarnings[w] = struct{}{}
	}
	return l, nil
}

func (l *Log) Append(e verdict.Entry) {
	if l.seen == nil {
		l.seen = map[string]struct{}{}
	}
	if _, ok := l.seen[e.Key()]; ok {
		return
	}
	if e.Timestamp == "" {
		e.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	l.seen[e.Key()] = struct{}{}
	l.Entries = append(l.Entries, e)
}

// AppendPause records p unless the log already holds it, so a writer that
// re-writes its whole record keeps one copy.
func (l *Log) AppendPause(p Pause) {
	if l.seenPauses == nil {
		l.seenPauses = map[Pause]struct{}{}
	}
	if _, ok := l.seenPauses[p]; ok {
		return
	}
	l.seenPauses[p] = struct{}{}
	l.Pauses = append(l.Pauses, p)
}

// AppendWarning records w unless the log already holds it.
func (l *Log) AppendWarning(w string) {
	if l.seenWarnings == nil {
		l.seenWarnings = map[string]struct{}{}
	}
	if _, ok := l.seenWarnings[w]; ok {
		return
	}
	l.seenWarnings[w] = struct{}{}
	l.Warnings = append(l.Warnings, w)
}

// Save writes the CI log atomically with owner-only (0o600) permissions.
// The log records which packages a shared CI runner requested and how the
// firewall ruled on each; ci-summary reads it back to set the job's exit
// code. A co-tenant who can rewrite the log could flip that gate, so the
// file must not be left group/world-writable even when an earlier run (or a
// pre-planted file) created it with a looser mode. WriteOwnerOnly enforces
// 0o600 on every rewrite; WriteJSONFile cannot, because renameio.WriteFile
// preserves a pre-existing target's mode.
func Save(baseDir string, l *Log) error {
	path := Path(baseDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(l, "", "  ") //nolint:forbidigo // serializing the CI log to disk, not stdout output
	if err != nil {
		return err
	}
	return fsx.WriteOwnerOnly(path, append(raw, '\n'))
}
