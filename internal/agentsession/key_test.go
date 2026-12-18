//go:build !integration

package agentsession

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/config"
)

type fakeProc struct {
	ppid  int
	start int64
	comm  string
}

// fakeProcs is a process table, safe for concurrent use. A nil procs map
// fails every lookup with err.
type fakeProcs struct {
	mu    sync.Mutex
	procs map[int]fakeProc
	err   error
}

func (f *fakeProcs) parent(pid int) (int, int64, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return 0, 0, "", f.err
	}
	p, ok := f.procs[pid]
	if !ok {
		return 0, 0, "", errors.New("no such process")
	}
	return p.ppid, p.start, p.comm, nil
}

func (f *fakeProcs) set(pid int, p fakeProc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.procs[pid] = p
}

// testSystem is a system for the test: glab (pid 500) runs directly under
// claude (200, started at 1234), as the probe saw, which runs under a login
// shell (100). Another claude (300) runs too. Start times count from boot,
// as on Linux.
func testSystem(t *testing.T) (*system, *fakeProcs) {
	t.Helper()
	f := &fakeProcs{procs: map[int]fakeProc{
		500: {ppid: 200, start: 5000, comm: "glab"},
		200: {ppid: 100, start: 1234, comm: "claude"},
		300: {ppid: 100, start: 2000, comm: "claude"},
		100: {ppid: 1, start: 1000, comm: "-zsh"},
	}}
	s := osSystem()
	s.procs, s.selfPID = f, func() int { return 500 }
	s.bootID = func() string { return "boot-1" }
	s.pidNamespace = func() string { return "" }
	s.bootSession = func() string { return "host-1" }
	return s, f
}

var claudeProc = agentProcess{pid: 200, start: 1234}

func sessionKey(t *testing.T, s *system, o KeyOptions) Key {
	t.Helper()
	key, err := s.sessionKey(t.Context(), o)
	require.NoError(t, err)
	return key
}

func TestAgentParent(t *testing.T) {
	t.Run("is the parent", func(t *testing.T) {
		s, _ := testSystem(t)
		p, err := s.agentParent()
		require.NoError(t, err)
		assert.Equal(t, claudeProc, p)
	})

	t.Run("steps over a shell", func(t *testing.T) {
		s, f := testSystem(t)
		f.set(500, fakeProc{ppid: 400, start: 5000, comm: "glab"})
		f.set(400, fakeProc{ppid: 200, start: 4000, comm: "/bin/sh"})
		p, err := s.agentParent()
		require.NoError(t, err)
		assert.Equal(t, claudeProc, p)
	})

	t.Run("steps over a chain of shells", func(t *testing.T) {
		s, f := testSystem(t)
		f.set(500, fakeProc{ppid: 410, start: 5000, comm: "glab"})
		f.set(410, fakeProc{ppid: 400, start: 4100, comm: "bash"})
		f.set(400, fakeProc{ppid: 200, start: 4000, comm: "sh"})
		p, err := s.agentParent()
		require.NoError(t, err)
		assert.Equal(t, claudeProc, p, "claude, then sh, then a wrapper bash, then glab gives claude")
	})

	t.Run("gives up after maxShellWalk shells", func(t *testing.T) {
		s, f := testSystem(t)
		f.set(500, fakeProc{ppid: 400, start: 5000, comm: "glab"})
		pid := 400
		for range maxShellWalk {
			f.set(pid, fakeProc{ppid: pid - 1, start: int64(pid), comm: "bash"})
			pid--
		}
		f.set(pid, fakeProc{ppid: 100, start: 1234, comm: "claude"})
		_, err := s.agentParent()
		require.ErrorContains(t, err, "no ancestor within 6 levels", "claude is past the cap")
	})

	t.Run("an npm install runs as node", func(t *testing.T) {
		s, f := testSystem(t)
		f.set(200, fakeProc{ppid: 100, start: 1234, comm: "node"})
		p, err := s.agentParent()
		require.NoError(t, err)
		assert.Equal(t, claudeProc, p)
	})
}

func writeSession(t *testing.T, s *system, stateDir string, pid int, f sessionFile) {
	t.Helper()
	f.V = sessionFileVersion
	data, err := json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, ensurePrivateDir(sessionDir(stateDir)))
	require.NoError(t, writePrivateFile(s.sessionPath(stateDir, pid), data))
}

func TestSessionKey(t *testing.T) {
	sessionUUID := "0f4c2d6a-8a1e-4b7f-9c3d-1e2f3a4b5c6d"

	t.Run("the file for the parent gives the hook key", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})

		assert.Equal(t, Key{Value: sessionUUID, Source: SourceHook, SessionID: sessionUUID}, sessionKey(t, s, KeyOptions{StateDir: state}))
	})

	t.Run("another PID's file is never read", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 100 * time.Millisecond
		state := t.TempDir()
		writeSession(t, s, state, 300, sessionFile{SessionID: sessionUUID, ParentStart: 2000})

		key := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.Equal(t, SourceFallback, key.Source)
		assert.NotEqual(t, sessionUUID, key.Value)
	})

	t.Run("a missing session directory falls back and says so", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()

		key := sessionKey(t, s, KeyOptions{StateDir: state})
		assert.Equal(t, SourceFallback, key.Source)
		assert.Equal(t, "no session file from the SessionStart hook", key.Reason)
	})

	t.Run("a missing session file falls back and says so", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))

		key := sessionKey(t, s, KeyOptions{StateDir: state})
		assert.Equal(t, SourceFallback, key.Source)
		assert.Equal(t, "no session file from the SessionStart hook", key.Reason)
	})

	t.Run("a reused PID falls back and says why", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 999})

		key := sessionKey(t, s, KeyOptions{StateDir: state})
		assert.Equal(t, SourceFallback, key.Source)
		assert.Equal(t, "the session file was rejected: the session file belongs to an earlier process with the same PID", key.Reason)
	})

	t.Run("a file another user may have written falls back and says why", func(t *testing.T) {
		s, _ := testSystem(t)
		s.fileIsPrivate = func(string) bool { return false }
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})

		key := sessionKey(t, s, KeyOptions{StateDir: state})
		assert.Equal(t, SourceFallback, key.Source)
		assert.Equal(t, "the session file was rejected: the session file is not a regular 0600 file of this user", key.Reason)
	})

	for _, tc := range []struct {
		name, data, reason string
	}{
		{"not JSON", "{", "the session file was rejected: parse the session file: unexpected end of JSON input"},
		{"another version", `{"v":99}`, fmt.Sprintf("the session file was rejected: the session file has version 99, not %d", sessionFileVersion)},
		{"an invalid session ID", fmt.Sprintf(`{"v":%d,"session_id":"secret.id"}`, sessionFileVersion), "the session file was rejected: the session file has an invalid session ID"},
	} {
		t.Run("a session file with "+tc.name+" falls back and says why", func(t *testing.T) {
			s, _ := testSystem(t)
			state := t.TempDir()
			require.NoError(t, ensurePrivateDir(sessionDir(state)))
			require.NoError(t, writePrivateFile(s.sessionPath(state, 200), []byte(tc.data)))

			key := sessionKey(t, s, KeyOptions{StateDir: state})
			assert.Equal(t, SourceFallback, key.Source)
			assert.Equal(t, tc.reason, key.Reason)
			assert.NotContains(t, key.Reason, "secret")
		})
	}

	t.Run("a file in a directory others can write is ignored", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("session files are not used on Windows")
		}
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		require.NoError(t, os.Chmod(sessionDir(state), 0o777))

		assert.Equal(t, SourceFallback, sessionKey(t, s, KeyOptions{StateDir: state}).Source)
	})

	t.Run("a file that another user may have written is ignored, even by a waiting run", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 100 * time.Millisecond
		s.fileIsPrivate = func(string) bool { return false }
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})

		key := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.Equal(t, SourceFallback, key.Source, "tightening the directory does not make a planted file trustworthy")
	})

	t.Run("a file readable by others is ignored", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("session files are not used on Windows")
		}
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		require.NoError(t, os.Chmod(s.sessionPath(state, 200), 0o644))

		assert.Equal(t, SourceFallback, sessionKey(t, s, KeyOptions{StateDir: state}).Source)
	})

	t.Run("a run cut short records no wait", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		key, err := s.sessionKey(ctx, KeyOptions{StateDir: state, Wait: true})
		require.NoError(t, err)
		assert.Equal(t, SourceFallback, key.Source)
		assert.NoFileExists(t, s.fallbackPath(state, 200), "a signal during the poll must not stop later runs from waiting")
	})

	t.Run("a run that does not wait records no wait", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()

		assert.Equal(t, SourceFallback, sessionKey(t, s, KeyOptions{StateDir: state}).Source)
		assert.NoFileExists(t, s.fallbackPath(state, 200), "a run that does not wait must not stop the helper from waiting")
	})

	t.Run("a marker of another version is not honoured", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 100 * time.Millisecond
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		require.NoError(t, writePrivateFile(s.fallbackPath(state, 200), []byte(`{"v":2,"parent_start":1234}`)))

		start := time.Now()
		sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.GreaterOrEqual(t, time.Since(start), s.pollTimeout)
	})

	t.Run("recording a wait sweeps the files of exited processes", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		require.NoError(t, writePrivateFile(s.fallbackPath(state, 999), []byte(`{"v":1,"parent_start":1}`)))

		s.markFallback(state, claudeProc)
		assert.NoFileExists(t, s.fallbackPath(state, 999), "markers pile up when the SessionStart hook never runs")
		assert.FileExists(t, s.fallbackPath(state, 200))
	})

	t.Run("recording a wait sweeps only while holding the session lock", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		require.NoError(t, writePrivateFile(s.sessionPath(state, 999), []byte(`{"v":1,"parent_start":1}`)))
		unlock, err := config.LockFile(filepath.Join(sessionDir(state), ".lock"), 0)
		require.NoError(t, err)

		s.markFallback(state, claudeProc)
		assert.FileExists(t, s.sessionPath(state, 999), "a SessionStart hook holding the lock may be writing this file for a reused PID")
		assert.FileExists(t, s.fallbackPath(state, 200), "the marker is written without the lock")

		unlock()
		s.markFallback(state, claudeProc)
		assert.NoFileExists(t, s.sessionPath(state, 999))
	})

	t.Run("a marker that another user may have written is not honoured", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 100 * time.Millisecond
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		require.NoError(t, os.WriteFile(s.fallbackPath(state, 200), []byte(`{"v":1,"parent_start":1234}`), 0o600))
		require.NoError(t, os.Chmod(s.fallbackPath(state, 200), 0o644))

		start := time.Now()
		sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.GreaterOrEqual(t, time.Since(start), s.pollTimeout, "the first run still waits for the session file")
	})

	t.Run("a file written while polling gives the hook key", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		data, err := json.Marshal(sessionFile{V: 1, SessionID: sessionUUID, ParentStart: 1234})
		require.NoError(t, err)
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		written := make(chan error, 1)
		go func() {
			time.Sleep(200 * time.Millisecond)
			written <- writePrivateFile(s.sessionPath(state, 200), data)
		}()

		start := time.Now()
		key := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		require.NoError(t, <-written)
		assert.Equal(t, Key{Value: sessionUUID, Source: SourceHook, SessionID: sessionUUID}, key)
		assert.Less(t, time.Since(start), s.pollTimeout)
	})

	t.Run("a file rejected while polling says why", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 1500 * time.Millisecond
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		written := make(chan error, 1)
		go func() {
			time.Sleep(100 * time.Millisecond)
			written <- writePrivateFile(s.sessionPath(state, 200), []byte("{"))
		}()

		key := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		require.NoError(t, <-written)
		assert.Equal(t, SourceFallback, key.Source)
		assert.Equal(t, "the session file was rejected: parse the session file: unexpected end of JSON input", key.Reason)
	})

	t.Run("no file after polling gives a fallback that is kept", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 400 * time.Millisecond
		state := t.TempDir()

		start := time.Now()
		first := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.GreaterOrEqual(t, time.Since(start), s.pollTimeout)
		assert.Equal(t, SourceFallback, first.Source)
		_, err := uuid.Parse(first.Value)
		require.NoError(t, err)
		assert.FileExists(t, s.fallbackPath(state, 200), "the first run records that it waited")

		start = time.Now()
		second := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.Less(t, time.Since(start), s.pollTimeout/2, "a reconnect or retry does not wait again")
		assert.Equal(t, first.Value, second.Value, "the fallback key is the same for the same Claude Code process")

		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		assert.Equal(t, Key{Value: sessionUUID, Source: SourceHook, SessionID: sessionUUID}, sessionKey(t, s, KeyOptions{StateDir: state}), "a later call switches to the hook key")
	})

	t.Run("an existing fallback is not polled for", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		s.markFallback(state, claudeProc)

		start := time.Now()
		key := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.Equal(t, s.fallbackKey(claudeProc), key.Value)
		assert.Less(t, time.Since(start), s.pollTimeout/2, "a process that settled on the fallback does not wait again")

		s.pollTimeout = 100 * time.Millisecond
		s.markFallback(state, agentProcess{pid: 200, start: 999})
		start = time.Now()
		sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.GreaterOrEqual(t, time.Since(start), s.pollTimeout, "the marker of an exited process whose PID was reused does not count")
	})

	t.Run("a directory that is not private gives one key per process", func(t *testing.T) {
		s, _ := testSystem(t)
		s.dirIsPrivate = func(string) bool { return false }
		state := t.TempDir()

		start := time.Now()
		first := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		second := sessionKey(t, s, KeyOptions{StateDir: state, Wait: true})
		assert.Less(t, time.Since(start), s.pollTimeout/2, "no file there can be trusted, so nothing is waited for")
		assert.Equal(t, SourceFallback, first.Source)
		assert.Contains(t, first.Reason, "is not a directory that only you can write")
		assert.Equal(t, first.Value, second.Value, "a bind mount or a filesystem that ignores chmod does not get a new session row on every run")
		assert.NoFileExists(t, s.fallbackPath(state, 200))
	})

	t.Run("polling stops at the deadline", func(t *testing.T) {
		s, _ := testSystem(t)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		key, err := s.sessionKey(ctx, KeyOptions{StateDir: t.TempDir(), Wait: true})
		require.NoError(t, err)
		assert.Equal(t, SourceFallback, key.Source)
		assert.Less(t, time.Since(start), s.pollTimeout/2)
	})

	t.Run("the fallback key of a reused PID is not reused", func(t *testing.T) {
		s, f := testSystem(t)
		state := t.TempDir()
		first := sessionKey(t, s, KeyOptions{StateDir: state})
		f.set(200, fakeProc{ppid: 100, start: 7777, comm: "claude"})

		assert.NotEqual(t, first.Value, sessionKey(t, s, KeyOptions{StateDir: state}).Value)
	})

	t.Run("concurrent helpers agree on one fallback key", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 50 * time.Millisecond
		state := t.TempDir()
		const n = 8
		keys := make([]string, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				key, err := s.sessionKey(t.Context(), KeyOptions{StateDir: state, Wait: true})
				assert.NoError(t, err)
				keys[i] = key.Value
			})
		}
		wg.Wait()
		for i := range n {
			assert.Equal(t, keys[0], keys[i])
		}
	})

	t.Run("a rewritten file after /clear changes the key", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		require.Equal(t, sessionUUID, sessionKey(t, s, KeyOptions{StateDir: state}).Value)

		cleared := uuid.NewString()
		writeSession(t, s, state, 200, sessionFile{SessionID: cleared, Source: "clear", ParentStart: 1234})
		assert.Equal(t, cleared, sessionKey(t, s, KeyOptions{StateDir: state}).Value)
	})

	t.Run("CLAUDE_CODE_SESSION_ID never changes the key", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		inherited := uuid.NewString()
		t.Setenv("CLAUDE_CODE_SESSION_ID", inherited)

		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		assert.Equal(t, Key{Value: sessionUUID, Source: SourceHook, SessionID: sessionUUID}, sessionKey(t, s, KeyOptions{StateDir: state}))

		key := sessionKey(t, s, KeyOptions{StateDir: t.TempDir()})
		assert.Equal(t, SourceFallback, key.Source)
		assert.NotEqual(t, inherited, key.Value, "without a file, the variable is not used either")
	})

	t.Run("a non-UUID session ID gives a derived UUID", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: "not-a-uuid", ParentStart: 1234})

		want := uuid.NewSHA1(uuid.NameSpaceDNS, []byte("gaig.gitlab.com/claude-code/not-a-uuid")).String()
		assert.Equal(t, Key{Value: want, Source: SourceHook, SessionID: "not-a-uuid"}, sessionKey(t, s, KeyOptions{StateDir: state}), "the mint needs a UUID; audit sync keys with the ID as recorded")
	})

	t.Run("a failed parent lookup fails closed", func(t *testing.T) {
		s, f := testSystem(t)
		f.set(500, fakeProc{ppid: 999, comm: "glab"})
		_, err := s.sessionKey(t.Context(), KeyOptions{StateDir: t.TempDir()})
		require.ErrorContains(t, err, "could not find the Claude Code process")
	})

	t.Run("an unsupported platform fails closed", func(t *testing.T) {
		s, f := testSystem(t)
		f.err = errUnsupported
		_, err := s.sessionKey(t.Context(), KeyOptions{StateDir: t.TempDir()})
		require.ErrorIs(t, err, errUnsupported)
	})
}

func TestFallbackKey(t *testing.T) {
	s, _ := testSystem(t)

	key := s.fallbackKey(claudeProc)
	_, err := uuid.Parse(key)
	require.NoError(t, err)
	assert.Equal(t, key, s.fallbackKey(claudeProc), "the same process always gets the same key")
	assert.NotEqual(t, key, s.fallbackKey(agentProcess{pid: 300, start: 1234}), "another PID")
	assert.NotEqual(t, key, s.fallbackKey(agentProcess{pid: 200, start: 1235}), "a reused PID")

	s.bootID = func() string { return "boot-2" }
	assert.NotEqual(t, key, s.fallbackKey(claudeProc), "the same PID and start time after a reboot on Linux")

	s.bootID = func() string { return "boot-1" }
	s.pidNamespace = func() string { return "pid:[4026532001]" }
	inContainer := s.fallbackKey(claudeProc)
	assert.NotEqual(t, key, inContainer, "the same PID and start time in another container on the host")
	s.pidNamespace = func() string { return "pid:[4026532002]" }
	assert.NotEqual(t, inContainer, s.fallbackKey(claudeProc), "another container")
}

// The derivation is pinned, because the C1 checks recompute fallback keys
// independently. Without a PID namespace, as on macOS, it is unchanged.
func TestFallbackKey_Derivation(t *testing.T) {
	s, _ := testSystem(t)
	assert.Equal(t, uuid.NewSHA1(uuid.NameSpaceDNS, []byte("gaig.gitlab.com/claude-code/fallback/boot-1/200/1234")).String(), s.fallbackKey(claudeProc))
	s.pidNamespace = func() string { return "pid:[4026531836]" }
	assert.Equal(t, uuid.NewSHA1(uuid.NameSpaceDNS, []byte("gaig.gitlab.com/claude-code/fallback/boot-1/pid:[4026531836]/200/1234")).String(), s.fallbackKey(claudeProc))
}

func TestRecordSessionStart(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	t.Run("writes the file for the parent", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1", Source: "startup"}, now))

		path := s.sessionPath(state, 200)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.JSONEq(t, `{"v":1,"session_id":"sess-1","source":"startup","written_at":"2026-10-20T12:00:00Z","parent_start":1234}`, string(data))
		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			info, err = os.Stat(sessionDir(state))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
		}
	})

	t.Run("overwrites on clear and resume", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		for _, in := range []HookInput{{SessionID: "sess-1", Source: "startup"}, {SessionID: "sess-2", Source: "clear"}, {SessionID: "sess-3", Source: "resume"}} {
			require.NoError(t, s.recordSessionStart(state, in, now))
			f, err := s.readSessionFile(s.sessionPath(state, 200))
			require.NoError(t, err)
			assert.Equal(t, in.SessionID, f.SessionID)
		}
	})

	t.Run("sweeps files of exited and reused processes", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 999, sessionFile{SessionID: "gone", ParentStart: 1})
		writeSession(t, s, state, 100, sessionFile{SessionID: "reused", ParentStart: 1})
		writeSession(t, s, state, 300, sessionFile{SessionID: "alive", ParentStart: 2000})
		require.NoError(t, os.WriteFile(s.fallbackPath(state, 999), []byte(`{"v":1,"key":"x","parent_start":1}`), 0o600))
		require.NoError(t, os.WriteFile(s.fallbackPath(state, 300), []byte(`{"v":1,"key":"x","parent_start":2000}`), 0o600))

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}, now))
		assert.NoFileExists(t, s.sessionPath(state, 999))
		assert.NoFileExists(t, s.sessionPath(state, 100))
		assert.NoFileExists(t, s.fallbackPath(state, 999))
		assert.FileExists(t, s.sessionPath(state, 300))
		assert.FileExists(t, s.fallbackPath(state, 300))
		assert.FileExists(t, s.sessionPath(state, 200))
	})

	t.Run("writes and checks the file without the lock", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		require.NoError(t, writePrivateFile(s.sessionPath(state, 999), []byte(`{"v":1,"parent_start":1}`)))
		unlock, err := config.LockFile(filepath.Join(sessionDir(state), ".lock"), 0)
		require.NoError(t, err)
		defer unlock()

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}, now))
		f, err := s.readSessionFile(s.sessionPath(state, 200))
		require.NoError(t, err)
		assert.Equal(t, "sess-1", f.SessionID)
		assert.FileExists(t, s.sessionPath(state, 999), "the sweep needs the lock")
	})

	t.Run("refuses a directory that is not private", func(t *testing.T) {
		s, _ := testSystem(t)
		s.dirIsPrivate = func(string) bool { return false }
		state := t.TempDir()

		require.ErrorContains(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}, now), "is not a directory that only you can write")
		assert.NoFileExists(t, s.sessionPath(state, 200))
	})

	t.Run("rejects a session ID with path characters", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		for _, id := range []string{"", "../x", "a/b", `a\b`, "a.b"} {
			require.Error(t, s.recordSessionStart(state, HookInput{SessionID: id}, now), id)
		}
		assert.NoDirExists(t, sessionDir(state))
	})
}

// Containers that share a glab config directory share the session files,
// so a file from another PID namespace is not this namespace's to read,
// remove or sweep.
func TestSessionFiles_PIDNamespaces(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	sessionUUID := "0f4c2d6a-8a1e-4b7f-9c3d-1e2f3a4b5c6d"
	const ours, theirs = "pid:[4026532002]", "pid:[4026532001]"

	t.Run("a session file from another namespace is not read", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pidNamespace = func() string { return ours }
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234, PIDNamespace: theirs})
		assert.Equal(t, SourceFallback, sessionKey(t, s, KeyOptions{StateDir: state}).Source, "the same PID and start time in another container")

		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234, PIDNamespace: ours})
		assert.Equal(t, SourceHook, sessionKey(t, s, KeyOptions{StateDir: state}).Source)
	})

	t.Run("the hook writes the namespace", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pidNamespace = func() string { return ours }
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: sessionUUID}, now))
		assert.Equal(t, Key{Value: sessionUUID, Source: SourceHook, SessionID: sessionUUID}, sessionKey(t, s, KeyOptions{StateDir: state}))
		data, err := os.ReadFile(s.sessionPath(state, 200))
		require.NoError(t, err)
		assert.Contains(t, string(data), `"pid_namespace":"pid:[4026532002]"`)
		assert.Equal(t, "host-1-pid4026532002.200.json", filepath.Base(s.sessionPath(state, 200)), "the file is named by the boot and the namespace")
	})

	t.Run("the end of a session leaves another namespace's file", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pidNamespace = func() string { return ours }
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: "sess-1", ParentStart: 1234, PIDNamespace: theirs})
		require.NoError(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}))
		assert.FileExists(t, s.sessionPath(state, 200))
	})

	t.Run("the same PID in two namespaces keeps two files", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		s.pidNamespace = func() string { return theirs }
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "11111111-1111-4111-8111-111111111111"}, now))
		theirFile := s.sessionPath(state, 200)
		s.pidNamespace = func() string { return ours }
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: sessionUUID}, now))

		assert.NotEqual(t, theirFile, s.sessionPath(state, 200))
		assert.Equal(t, Key{Value: sessionUUID, Source: SourceHook, SessionID: sessionUUID}, sessionKey(t, s, KeyOptions{StateDir: state}))
		s.pidNamespace = func() string { return theirs }
		assert.Equal(t, Key{Value: "11111111-1111-4111-8111-111111111111", Source: SourceHook, SessionID: "11111111-1111-4111-8111-111111111111"}, sessionKey(t, s, KeyOptions{StateDir: state}), "the other container's file is still there")
	})

	t.Run("the same PID on two hosts keeps two files", func(t *testing.T) {
		s, _ := testSystem(t)
		// The initial PID namespace has the same inode on every host.
		s.pidNamespace = func() string { return "pid:[4026531836]" }
		state := t.TempDir()
		s.bootSession = func() string { return "host-2" }
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "11111111-1111-4111-8111-111111111111"}, now))
		s.bootSession = func() string { return "host-1" }
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: sessionUUID}, now))

		assert.Equal(t, Key{Value: sessionUUID, Source: SourceHook, SessionID: sessionUUID}, sessionKey(t, s, KeyOptions{StateDir: state}))
		s.bootSession = func() string { return "host-2" }
		assert.Equal(t, "11111111-1111-4111-8111-111111111111", sessionKey(t, s, KeyOptions{StateDir: state}).SessionID, "a sweep on host-1 leaves the files of host-2")
	})

	t.Run("a sweep leaves the recent files of another namespace or boot", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		s.pidNamespace = func() string { return theirs }
		writeSession(t, s, state, 999, sessionFile{SessionID: "theirs", ParentStart: 1, PIDNamespace: theirs})
		require.NoError(t, writePrivateFile(s.fallbackPath(state, 996), []byte(`{"v":1,"parent_start":1,"pid_namespace":"`+theirs+`"}`)))
		theirs999, theirs996 := s.sessionPath(state, 999), s.fallbackPath(state, 996)
		require.NoError(t, writePrivateFile(filepath.Join(sessionDir(state), "995.json"), []byte(`{"v":1,"parent_start":1}`)))
		s.pidNamespace = func() string { return ours }
		writeSession(t, s, state, 998, sessionFile{SessionID: "ours", ParentStart: 1, PIDNamespace: ours})
		writeSession(t, s, state, 997, sessionFile{SessionID: "unknown", ParentStart: 1})

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}, now))
		assert.FileExists(t, theirs999, "its process may be alive in its own namespace")
		assert.FileExists(t, theirs996)
		assert.FileExists(t, filepath.Join(sessionDir(state), "995.json"), "a file named by PID alone may be another glab's")
		assert.NoFileExists(t, s.sessionPath(state, 998))
		assert.NoFileExists(t, s.sessionPath(state, 997), "a file without a namespace is swept as before")
	})

	t.Run("a sweep removes the old files of another namespace or boot", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		s.pidNamespace = func() string { return theirs }
		writeSession(t, s, state, 999, sessionFile{SessionID: "old", ParentStart: 1, PIDNamespace: theirs})
		writeSession(t, s, state, 998, sessionFile{SessionID: "recent", ParentStart: 1, PIDNamespace: theirs})
		old, recent := s.sessionPath(state, 999), s.sessionPath(state, 998)
		legacy := filepath.Join(sessionDir(state), "997.fallback.json")
		require.NoError(t, writePrivateFile(legacy, []byte(`{"v":1,"parent_start":1}`)))
		for path, age := range map[string]time.Duration{old: staleScopeAge + time.Hour, recent: staleScopeAge - time.Hour, legacy: staleScopeAge + time.Hour} {
			require.NoError(t, os.Chtimes(path, time.Now().Add(-age), time.Now().Add(-age)))
		}
		s.pidNamespace = func() string { return ours }

		s.markFallback(state, claudeProc)
		assert.NoFileExists(t, old, "a container that has gone leaves its files")
		assert.NoFileExists(t, legacy)
		assert.FileExists(t, recent)
	})

	t.Run("the hook rewrites a file that another namespace replaced while it wrote", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pidNamespace = func() string { return ours }
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		// Opening the lock file then fails, so the file is read back.
		require.NoError(t, os.Mkdir(filepath.Join(sessionDir(state), ".lock"), 0o700))
		path := s.sessionPath(state, 200)
		replaced := false
		oldPrivate := s.fileIsPrivate
		s.fileIsPrivate = func(p string) bool {
			if p == path && !replaced {
				replaced = true
				data := []byte(`{"v":1,"session_id":"` + sessionUUID + `","parent_start":1234,"pid_namespace":"` + theirs + `"}`)
				require.NoError(t, writePrivateFile(p, data))
			}
			return oldPrivate(p)
		}

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: sessionUUID}, now))
		require.True(t, replaced)
		f, err := s.readSessionFile(path)
		require.NoError(t, err)
		assert.Equal(t, ours, f.PIDNamespace)
	})

	t.Run("a marker from another namespace is not honoured", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pidNamespace = func() string { return ours }
		s.pollTimeout = 100 * time.Millisecond
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		require.NoError(t, writePrivateFile(s.fallbackPath(state, 200), []byte(`{"v":1,"parent_start":1234,"pid_namespace":"`+theirs+`"}`)))
		assert.False(t, s.hasFallback(state, claudeProc))

		s.markFallback(state, claudeProc)
		assert.True(t, s.hasFallback(state, claudeProc), "the marker records this namespace")
	})
}

// On a file system without locks, the session lock always fails, and the
// files of exited processes are still swept.
func TestSessionFiles_SweptWhereLocksFail(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	for name, record := range map[string]func(s *system, state string){
		"by the SessionStart hook": func(s *system, state string) {
			require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}, now))
		},
		"by a recorded wait": func(s *system, state string) { s.markFallback(state, claudeProc) },
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := testSystem(t)
			state := t.TempDir()
			require.NoError(t, ensurePrivateDir(sessionDir(state)))
			require.NoError(t, os.Mkdir(filepath.Join(sessionDir(state), ".lock"), 0o700), "opening the lock file then fails")
			require.NoError(t, writePrivateFile(s.sessionPath(state, 999), []byte(`{"v":1,"parent_start":1}`)))

			record(s, state)
			assert.NoFileExists(t, s.sessionPath(state, 999))
		})
	}
}

func TestRecordSessionEnd(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	t.Run("deletes the file of the ending session", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}, now))
		require.NoError(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}))
		assert.NoFileExists(t, s.sessionPath(state, 200))
	})

	t.Run("keeps the new session's file after /clear", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}, now))
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-2", Source: "clear"}, now))
		require.NoError(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}))

		f, err := s.readSessionFile(s.sessionPath(state, 200))
		require.NoError(t, err)
		assert.Equal(t, "sess-2", f.SessionID)
	})

	t.Run("does nothing without a file", func(t *testing.T) {
		s, _ := testSystem(t)
		require.NoError(t, s.recordSessionEnd(t.TempDir(), HookInput{SessionID: "sess-1"}))
	})

	t.Run("reports a session file it rejects and keeps it", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		require.NoError(t, writePrivateFile(s.sessionPath(state, 200), []byte("{")))

		require.ErrorContains(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}), "parse the session file")
		assert.FileExists(t, s.sessionPath(state, 200))
	})

	t.Run("waits for the lock", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}, now))
		unlock, err := config.LockFile(filepath.Join(sessionDir(state), ".lock"), 0)
		require.NoError(t, err)
		defer unlock()

		require.ErrorIs(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}), config.ErrLockTimeout)
		assert.FileExists(t, s.sessionPath(state, 200))
	})

	t.Run("rejects a session ID with path characters", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.Error(t, s.recordSessionEnd(state, HookInput{SessionID: "../x"}))
		assert.NoDirExists(t, sessionDir(state))
	})
}

func TestOSProcs(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("the process table is read only on darwin and linux")
	}
	ppid, start, comm, err := osProcs{}.parent(os.Getpid())
	require.NoError(t, err)
	assert.Equal(t, os.Getppid(), ppid)
	assert.NotZero(t, start)
	assert.NotEmpty(t, comm)

	_, parentStart, _, err := osProcs{}.parent(ppid)
	require.NoError(t, err)
	assert.NotZero(t, parentStart)
	assert.LessOrEqual(t, parentStart, start, "a parent starts before its child")

	s := osSystem()
	p, err := s.agentParent()
	require.NoError(t, err)
	assert.NotZero(t, p.start)
	if runtime.GOOS == "linux" {
		// Some sandboxes hide these; the key then does without them.
		if _, err := os.Stat("/proc/sys/kernel/random/boot_id"); err == nil {
			_, err := uuid.Parse(s.bootID())
			require.NoError(t, err, "the kernel's boot ID")
			assert.Equal(t, s.bootID(), processBootSession())
		}
		if _, err := os.Lstat("/proc/self/ns/pid"); err == nil {
			assert.Regexp(t, `^pid:\[[0-9]+\]$`, s.pidNamespace())
		}
	} else {
		assert.Empty(t, s.bootID(), "start times on macOS are wall-clock times")
		assert.Empty(t, s.pidNamespace())
		_, err := uuid.Parse(processBootSession())
		require.NoError(t, err, "the boot session UUID, which names the session files")
	}
}
