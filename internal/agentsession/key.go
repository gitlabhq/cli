package agentsession

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

const (
	sessionFileVersion = 1
	// sessionLockWait bounds how long a hook waits for another that is
	// writing or removing a session file.
	sessionLockWait = time.Second
)

// HookInput is what Claude Code sends a command hook on stdin.
type HookInput struct {
	SessionID string `json:"session_id"`
}

// maxHookInput bounds how much of a hook's input is read.
const maxHookInput = 1 << 20

// ReadHookInput reads a command hook's input. The session ID comes from it,
// not from CLAUDE_CODE_SESSION_ID; a different value in the environment is
// only logged for debugging.
func ReadHookInput(r io.Reader) (HookInput, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxHookInput))
	if err != nil {
		return HookInput{}, err
	}
	var in HookInput
	if err := json.Unmarshal(data, &in); err != nil {
		return HookInput{}, err
	}
	if env := os.Getenv("CLAUDE_CODE_SESSION_ID"); env != "" && env != in.SessionID {
		dbg.Debugf("CLAUDE_CODE_SESSION_ID %s differs from the hook input's session %s; using the hook input", env, in.SessionID)
	}
	return in, nil
}

// sessionFile names the session a Claude Code process runs. It is the
// contract between the SessionStart hook and the headers helper, so it is
// versioned.
//
// Hosts and containers that share a glab config directory share the files.
// So that the same PID on each of them gets its own file, a file is named by
// the boot and PID namespace as well as the PID, and a file that records
// another PID namespace is not read or removed.
type sessionFile struct {
	V            int    `json:"v"`
	SessionID    string `json:"session_id"`
	ParentStart  int64  `json:"parent_start"`
	PIDNamespace string `json:"pid_namespace,omitempty"`
}

func sessionDir(stateDir string) string {
	return filepath.Join(stateDir, "claude-sessions")
}

func (s *system) sessionPath(stateDir string, pid int) string {
	return filepath.Join(sessionDir(stateDir), s.sessionFileName(pid))
}

// sessionFileName is <scope>.<pid>.json, or <pid>.json where neither the
// boot nor the PID namespace is known.
func (s *system) sessionFileName(pid int) string {
	name := strconv.Itoa(pid) + ".json"
	if scope := s.fileScope(); scope != "" {
		name = scope + "." + name
	}
	return name
}

// fileScope names this boot of this host and this PID namespace, with only
// the characters a file name can safely hold.
func (s *system) fileScope() string {
	scope := s.bootSession()
	if ns := s.pidNamespace(); ns != "" {
		scope += "-" + ns
	}
	return strings.Map(func(r rune) rune {
		if r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return r
		}
		return -1
	}, scope)
}

// staleScopeAge is how old the files of another boot or PID namespace are
// when they are swept. glab cannot see whether their processes still run,
// and Claude Code rewrites a session's file on every SessionStart, such as
// after /compact.
const staleScopeAge = 30 * 24 * time.Hour

// validSessionID rejects IDs that could escape a directory, as the audit
// sync cursor does.
func validSessionID(id string) error {
	if id == "" || strings.ContainsAny(id, "/\\.") {
		return fmt.Errorf("invalid session ID: %q", id)
	}
	return nil
}

// RecordSessionStart writes the session file for the Claude Code process
// that ran the SessionStart hook, replacing the file of an earlier session
// of that process (after /clear or a resume). It also removes the files of
// processes that have exited. It makes no network request.
func RecordSessionStart(stateDir string, in HookInput) error {
	return osSystem().recordSessionStart(stateDir, in)
}

func (s *system) recordSessionStart(stateDir string, in HookInput) error {
	if err := validSessionID(in.SessionID); err != nil {
		return err
	}
	p, err := s.agentParent()
	if err != nil {
		return err
	}
	dir, err := s.privateSessionDir(stateDir)
	if err != nil {
		return err
	}
	// The file is written even without the lock, because a missing file
	// costs the session its attribution, and is then read back to check it.
	// Only the sweep needs the lock.
	unlock, lockErr := config.LockFile(filepath.Join(dir, ".lock"), sessionLockWait)
	switch {
	case lockErr == nil:
		defer unlock()
		s.sweepSessionFiles(stateDir)
	case !errors.Is(lockErr, config.ErrLockTimeout):
		s.sweepWithoutLock(stateDir, lockErr)
	}
	ns := s.pidNamespace()
	data, err := json.Marshal(sessionFile{ //nolint:forbidigo // serializing to disk, not stdout
		V:            sessionFileVersion,
		SessionID:    in.SessionID,
		ParentStart:  p.start,
		PIDNamespace: ns,
	})
	if err != nil {
		return err
	}
	path := s.sessionPath(stateDir, p.pid)
	if err := writePrivateFile(path, data); err != nil || lockErr == nil {
		return err
	}
	if f, err := s.readSessionFile(path); err != nil || f.SessionID != in.SessionID || f.ParentStart != p.start || f.PIDNamespace != ns {
		return writePrivateFile(path, data)
	}
	return nil
}

// sweepWithoutLock sweeps when the session lock cannot be taken at all, as
// on a file system without locks, where nothing would sweep otherwise. The
// lock can only narrow the race with a hook writing for a reused PID there.
func (s *system) sweepWithoutLock(stateDir string, lockErr error) {
	dbg.Debugf("sweeping session files without the session lock: %v", lockErr)
	s.sweepSessionFiles(stateDir)
}

// RecordSessionEnd removes the session file of the Claude Code process that
// ran the SessionEnd hook, but only if it still names the ending session:
// after /clear, the SessionStart hook of the new session may already have
// replaced it.
func RecordSessionEnd(stateDir string, in HookInput) error {
	return osSystem().recordSessionEnd(stateDir, in)
}

func (s *system) recordSessionEnd(stateDir string, in HookInput) error {
	if err := validSessionID(in.SessionID); err != nil {
		return err
	}
	p, err := s.agentParent()
	if err != nil {
		return err
	}
	dir, err := s.privateSessionDir(stateDir)
	if err != nil {
		return err
	}
	unlock, err := config.LockFile(filepath.Join(dir, ".lock"), sessionLockWait)
	if err != nil {
		return err
	}
	defer unlock()
	path := s.sessionPath(stateDir, p.pid)
	f, err := s.readSessionFile(path)
	if errors.Is(err, errNoSessionFile) {
		return nil
	}
	if err != nil {
		return err
	}
	if f.SessionID != in.SessionID || f.ParentStart != p.start || f.PIDNamespace != s.pidNamespace() {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// privateSessionDir creates the session directory, or tightens it, and
// checks that it is private, so that no other user can choose the session.
func (s *system) privateSessionDir(stateDir string) (string, error) {
	dir := sessionDir(stateDir)
	if err := ensurePrivateDir(dir); err != nil {
		return "", err
	}
	if !s.dirIsPrivate(dir) {
		return "", fmt.Errorf("%s is not a directory that only you can write", dir)
	}
	return dir, nil
}

// sweepSessionFiles removes the files of processes that have exited, or
// whose PID now belongs to a process with a different start time. The files
// of another boot or PID namespace, whose processes it cannot see, it
// removes only once they are staleScopeAge old.
func (s *system) sweepSessionFiles(stateDir string) {
	scope := s.fileScope()
	dir := sessionDir(stateDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		name := de.Name()
		rest, ok := strings.CutSuffix(name, ".json")
		owner, pidStr := "", rest
		if before, after, found := strings.CutLast(rest, "."); found {
			owner, pidStr = before, after
		}
		pid, err := strconv.Atoi(pidStr)
		if !ok || err != nil {
			continue
		}
		path := filepath.Join(dir, name)
		if owner != scope {
			if info, err := de.Info(); err == nil && time.Since(info.ModTime()) > staleScopeAge {
				_ = os.Remove(path)
			}
			continue
		}
		var stored struct {
			ParentStart int64 `json:"parent_start"`
		}
		data, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(data, &stored)
		}
		if err != nil || !s.alive(agentProcess{pid: pid, start: stored.ParentStart}) {
			_ = os.Remove(path)
		}
	}
}

var (
	errNoSessionFile        = errors.New("no session file from the SessionStart hook")
	errSessionDirNotPrivate = errors.New("the session directory is not private to this user")
)

// readSessionFile reads a session file only if no other user could have
// written it. The directory may have been writable by others before it was
// tightened. The error says why the file was not used, and is
// errNoSessionFile when there is none.
func (s *system) readSessionFile(path string) (sessionFile, error) {
	if !s.fileIsPrivate(path) {
		_, err := os.Lstat(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return sessionFile{}, errNoSessionFile
		case err != nil:
			return sessionFile{}, fmt.Errorf("check the session file: %w", err)
		}
		return sessionFile{}, errors.New("the session file is not a regular 0600 file of this user")
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return sessionFile{}, errNoSessionFile
	}
	if err != nil {
		return sessionFile{}, fmt.Errorf("read the session file: %w", err)
	}
	var f sessionFile
	if err := json.Unmarshal(data, &f); err != nil {
		return sessionFile{}, fmt.Errorf("parse the session file: %w", err)
	}
	if f.V != sessionFileVersion {
		return sessionFile{}, fmt.Errorf("the session file has version %d, not %d", f.V, sessionFileVersion)
	}
	// The ID stays out of the error, which reaches the helper's stderr.
	if validSessionID(f.SessionID) != nil {
		return sessionFile{}, errors.New("the session file has an invalid session ID")
	}
	return f, nil
}

// sessionFor returns the session file of p, if the session directory is
// private and the file is p's, not that of an exited process whose PID was
// reused. Otherwise the error says why, and is errNoSessionFile or
// errSessionDirNotPrivate when there is nothing to report.
func (s *system) sessionFor(stateDir string, p agentProcess) (sessionFile, error) {
	if !s.dirIsPrivate(sessionDir(stateDir)) {
		return sessionFile{}, errSessionDirNotPrivate
	}
	f, err := s.readSessionFile(s.sessionPath(stateDir, p.pid))
	switch {
	case err != nil:
		return sessionFile{}, err
	case f.ParentStart != p.start:
		return sessionFile{}, errors.New("the session file belongs to an earlier process with the same PID")
	case f.PIDNamespace != s.pidNamespace():
		return sessionFile{}, errors.New("the session file is from another PID namespace")
	}
	return f, nil
}

// SessionID returns the ID of the Claude Code session this process runs
// in, from the file the SessionStart hook wrote. Claude Code can run a
// headers helper before that hook, so it waits for the file, but not past
// ctx's deadline.
//
// CLAUDE_CODE_SESSION_ID never changes the ID: in a headers helper it is
// unset, or inherited from the session that launched Claude Code.
func SessionID(ctx context.Context, stateDir string) (string, error) {
	return osSystem().sessionID(ctx, stateDir)
}

func noSessionReason(err error) string {
	if errors.Is(err, errNoSessionFile) || errors.Is(err, errSessionDirNotPrivate) {
		return errNoSessionFile.Error()
	}
	return fmt.Sprintf("the session file was rejected: %v", err)
}

func (s *system) sessionID(ctx context.Context, stateDir string) (string, error) {
	p, err := s.agentParent()
	if err != nil {
		return "", fmt.Errorf("could not find the Claude Code process: %w", err)
	}
	f, err := s.sessionFor(stateDir, p)
	if err == nil {
		return recordedSessionID(f), nil
	}
	if _, dirErr := s.privateSessionDir(stateDir); dirErr != nil {
		// No session file there can be trusted, so waiting would not help.
		return "", fmt.Errorf("the SessionStart hook recorded no session: %s; %w", noSessionReason(err), dirErr)
	}
	deadline := time.Now().Add(s.pollTimeout)
poll:
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			break poll
		case <-time.After(s.pollInterval):
		}
		if f, err = s.sessionFor(stateDir, p); err == nil {
			return recordedSessionID(f), nil
		}
	}
	return "", fmt.Errorf("the SessionStart hook recorded no session: %s", noSessionReason(err))
}

func recordedSessionID(f sessionFile) string {
	if env := os.Getenv("CLAUDE_CODE_SESSION_ID"); env != "" && env != f.SessionID {
		dbg.Debugf("CLAUDE_CODE_SESSION_ID %s differs from the recorded session %s; using the recorded session", env, f.SessionID)
	}
	return f.SessionID
}
