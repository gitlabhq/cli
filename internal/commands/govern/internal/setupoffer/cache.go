package setupoffer

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"time"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

const (
	governanceTTL = 24 * time.Hour
	// failureTTL is how long glab waits to check again after a check that
	// got no answer, such as a timeout, a server error, or a project glab
	// could not find, or that never finished.
	failureTTL = time.Hour
)

// RepoState is what glab remembers about the repository in a folder, so that
// it asks GitLab and tells an agent at most once a day.
type RepoState struct {
	CheckedAt time.Time `json:"checked_at"`
	Governed  bool      `json:"governed"`
	// Project is the path of the GitLab project that the check found.
	Project     string    `json:"project,omitempty"`
	AgentToldAt time.Time `json:"agent_told_at,omitzero"`
	// Unanswered reports that the check got no answer, or has not finished
	// yet.
	Unanswered bool `json:"unanswered,omitempty"`
}

// Pending returns s with a check started at now and not yet answered.
func (s RepoState) Pending(now time.Time) RepoState {
	return RepoState{CheckedAt: now, Unanswered: true, AgentToldAt: s.AgentToldAt}
}

// Fresh reports whether the check needs no repeating at now.
func (s RepoState) Fresh(now time.Time) bool {
	ttl := governanceTTL
	if s.Unanswered {
		ttl = failureTTL
	}
	return within(now.Sub(s.CheckedAt), ttl)
}

// AgentToldRecently reports whether an agent was told to ask for setup less
// than a day before now.
func (s RepoState) AgentToldRecently(now time.Time) bool {
	return within(now.Sub(s.AgentToldAt), governanceTTL)
}

// within reports whether age is less than ttl. A negative age, from a clock
// that was set back, would otherwise keep an entry fresh for as long as the
// clock is wrong.
func within(age, ttl time.Duration) bool {
	return age >= 0 && age < ttl
}

// Cache maps the folder of each repository to what glab remembers about it.
type Cache map[string]RepoState

func cachePath() string {
	return filepath.Join(config.ConfigDir(), "minder-prompt.json")
}

// ReadCache returns the saved cache, or an empty one when there is none or it
// cannot be read.
func ReadCache() Cache {
	c := Cache{}
	data, err := os.ReadFile(cachePath())
	if errors.Is(err, fs.ErrNotExist) {
		return c
	}
	if err == nil {
		err = json.Unmarshal(data, &c)
	}
	if err != nil || c == nil {
		dbg.Debugf("minder setup prompt: ignoring %s: %v", cachePath(), err)
		return Cache{}
	}
	return c
}

// Write forgets the repositories that need neither a check nor an agent line
// skipped, so the file does not grow with every repository the user works in.
//
// Nothing locks the file between ReadCache and Write, so commands that run at
// the same time can each start a check, or drop another's entry. That costs
// at most another check, or another agent line, and the next write corrects
// the file, so the cache is not worth a lock.
func (c Cache) Write(now time.Time) error {
	maps.DeleteFunc(c, func(_ string, s RepoState) bool {
		return !s.Fresh(now) && !s.AgentToldRecently(now)
	})
	data, err := json.Marshal(c) //nolint:forbidigo // writing to disk, not stdout
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cachePath()), 0o700); err != nil {
		return err
	}
	return gaig.WriteFileAtomic(cachePath(), data)
}
