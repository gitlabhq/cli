package config

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

const (
	// lockFilename is the advisory lock file that serializes credential writes
	// across concurrent glab processes. It sits beside config.yml and is never
	// itself rewritten, so it is unaffected by renameio's atomic replace of
	// config.yml.
	lockFilename = "config.lock"
	// lockPollInterval is how often a blocked acquire retries the lock.
	lockPollInterval = 20 * time.Millisecond
)

// lockTimeout bounds how long acquireLock waits for another process to release
// the lock before giving up, so a wedged holder cannot block a command forever.
// It is a var so tests can shorten it.
var lockTimeout = 3 * time.Second

// fileLock is a cross-process advisory lock scoped to a config directory. The OS
// releases it automatically when the process exits, so a crashed holder never
// leaves a stale lock behind (no manual staleness detection required).
type fileLock struct {
	unlock func()
}

// acquireLock takes an exclusive cross-process lock for the config directory,
// polling up to lockTimeout. An empty dir (in-memory config) returns a nil lock
// and no error. On timeout it returns ErrLockTimeout so the caller can decide to
// proceed unlocked rather than fail.
func acquireLock(dir string) (*fileLock, error) {
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	unlock, err := LockFile(filepath.Join(dir, lockFilename), lockTimeout)
	if err != nil {
		return nil, err
	}
	return &fileLock{unlock: unlock}, nil
}

// release unlocks and closes the lock file. A nil lock (in-memory config) is a
// no-op.
func (l *fileLock) release() {
	if l == nil || l.unlock == nil {
		return
	}
	l.unlock()
}

// ErrLockTimeout signals that LockFile could not take the lock in time.
var ErrLockTimeout = errors.New("timed out waiting for lock")

// LockFile takes an exclusive cross-process lock on the file at path,
// creating it with mode 0600 if needed, and polls for up to timeout. A zero
// or negative timeout tries once. The returned function releases the lock;
// the OS also releases it when the process exits.
func LockFile(path string, timeout time.Duration) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(timeout)
	for {
		locked, err := tryFlock(f)
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		if locked {
			return func() {
				funlock(f)
				_ = f.Close()
			}, nil
		}
		if !time.Now().Before(deadline) {
			return nil, errors.Join(ErrLockTimeout, f.Close())
		}
		time.Sleep(min(lockPollInterval, time.Until(deadline)))
	}
}

// withLock runs fn while holding the config-directory lock. If the lock cannot
// be acquired within the timeout, fn still runs (unlocked) so a wedged peer
// never blocks a command; the degraded path is logged for GLAB_DEBUG.
func withLock(dir string, fn func() error) error {
	lock, err := acquireLock(dir)
	if err != nil {
		dbg.Debugf("config: proceeding without lock for %q: %v", dir, err)
		return fn()
	}
	defer lock.release()
	return fn()
}
