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

// fakeProcs is a process table. A nil procs map fails every lookup with err.
type fakeProcs struct {
	procs map[int]fakeProc
	err   error
}

func (f *fakeProcs) parent(pid int) (int, int64, string, error) {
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
	f.procs[pid] = p
}

// testSystem is a system for the test: glab (pid 500) runs directly under
// claude (200, started at 1234), as the probe saw, which runs under a login
// shell (100). Another claude (300) runs too. Start times count from boot,
// as on Linux. It never waits for a session file; the tests of the wait set
// pollTimeout.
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
	s.pidNamespace = func() string { return "" }
	s.bootSession = func() string { return "host-1" }
	s.pollTimeout = 0
	return s, f
}

var claudeProc = agentProcess{pid: 200, start: 1234}

const noSession = "the SessionStart hook recorded no session: "

func sessionID(t *testing.T, s *system, stateDir string) string {
	t.Helper()
	id, err := s.sessionID(t.Context(), stateDir)
	require.NoError(t, err)
	return id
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

func TestSessionID(t *testing.T) {
	sessionUUID := "0f4c2d6a-8a1e-4b7f-9c3d-1e2f3a4b5c6d"

	t.Run("the file for the parent gives the session ID", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})

		assert.Equal(t, sessionUUID, sessionID(t, s, state))
	})

	t.Run("another PID's file is never read", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 100 * time.Millisecond
		state := t.TempDir()
		writeSession(t, s, state, 300, sessionFile{SessionID: sessionUUID, ParentStart: 2000})

		_, err := s.sessionID(t.Context(), state)
		require.EqualError(t, err, noSession+"no session file from the SessionStart hook")
	})

	t.Run("a missing session directory gives no session and says so", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()

		_, err := s.sessionID(t.Context(), state)
		require.EqualError(t, err, noSession+"no session file from the SessionStart hook")
	})

	t.Run("a missing session file gives no session and says so", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))

		_, err := s.sessionID(t.Context(), state)
		require.EqualError(t, err, noSession+"no session file from the SessionStart hook")
	})

	t.Run("a reused PID gives no session and says why", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 999})

		_, err := s.sessionID(t.Context(), state)
		require.EqualError(t, err, noSession+"the session file was rejected: the session file belongs to an earlier process with the same PID")
	})

	t.Run("a file another user may have written gives no session and says why", func(t *testing.T) {
		s, _ := testSystem(t)
		s.fileIsPrivate = func(string) bool { return false }
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})

		_, err := s.sessionID(t.Context(), state)
		require.EqualError(t, err, noSession+"the session file was rejected: the session file is not a regular 0600 file of this user")
	})

	for _, tc := range []struct {
		name, data, reason string
	}{
		{"not JSON", "{", "the session file was rejected: parse the session file: unexpected end of JSON input"},
		{"another version", `{"v":99}`, fmt.Sprintf("the session file was rejected: the session file has version 99, not %d", sessionFileVersion)},
		{"an invalid session ID", fmt.Sprintf(`{"v":%d,"session_id":"secret.id"}`, sessionFileVersion), "the session file was rejected: the session file has an invalid session ID"},
	} {
		t.Run("a session file with "+tc.name+" gives no session and says why", func(t *testing.T) {
			s, _ := testSystem(t)
			state := t.TempDir()
			require.NoError(t, ensurePrivateDir(sessionDir(state)))
			require.NoError(t, writePrivateFile(s.sessionPath(state, 200), []byte(tc.data)))

			_, err := s.sessionID(t.Context(), state)
			require.EqualError(t, err, noSession+tc.reason)
			assert.NotContains(t, err.Error(), "secret")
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

		_, err := s.sessionFor(state, claudeProc)
		require.ErrorIs(t, err, errSessionDirNotPrivate)
	})

	t.Run("a file that another user may have written is ignored, even by a waiting run", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 100 * time.Millisecond
		s.fileIsPrivate = func(string) bool { return false }
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})

		_, err := s.sessionID(t.Context(), state)
		require.ErrorContains(t, err, "is not a regular 0600 file of this user", "tightening the directory does not make a planted file trustworthy")
	})

	t.Run("a file readable by others is ignored", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("session files are not used on Windows")
		}
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		require.NoError(t, os.Chmod(s.sessionPath(state, 200), 0o644))

		_, err := s.sessionID(t.Context(), state)
		require.ErrorContains(t, err, "is not a regular 0600 file of this user")
	})

	t.Run("a file written while polling gives the session ID", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 2 * time.Second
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
		id := sessionID(t, s, state)
		require.NoError(t, <-written)
		assert.Equal(t, sessionUUID, id)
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

		_, err := s.sessionID(t.Context(), state)
		require.NoError(t, <-written)
		require.EqualError(t, err, noSession+"the session file was rejected: parse the session file: unexpected end of JSON input")
	})

	t.Run("no file after polling gives no session", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 400 * time.Millisecond
		state := t.TempDir()

		start := time.Now()
		_, err := s.sessionID(t.Context(), state)
		require.EqualError(t, err, noSession+"no session file from the SessionStart hook")
		assert.GreaterOrEqual(t, time.Since(start), s.pollTimeout)

		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		assert.Equal(t, sessionUUID, sessionID(t, s, state), "a later run finds the session")
	})

	t.Run("a directory that is not private is not waited for", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 2 * time.Second
		s.dirIsPrivate = func(string) bool { return false }
		state := t.TempDir()

		start := time.Now()
		_, err := s.sessionID(t.Context(), state)
		require.EqualError(t, err, noSession+"no session file from the SessionStart hook; "+sessionDir(state)+" is not a directory that only you can write")
		assert.Less(t, time.Since(start), s.pollTimeout/2, "no file there can be trusted, so nothing is waited for")
	})

	t.Run("polling stops at the deadline", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 2 * time.Second
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := s.sessionID(ctx, t.TempDir())
		require.EqualError(t, err, noSession+"no session file from the SessionStart hook")
		assert.Less(t, time.Since(start), s.pollTimeout/2)
	})

	t.Run("a rewritten file after /clear changes the session ID", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		require.Equal(t, sessionUUID, sessionID(t, s, state))

		cleared := uuid.NewString()
		writeSession(t, s, state, 200, sessionFile{SessionID: cleared, ParentStart: 1234})
		assert.Equal(t, cleared, sessionID(t, s, state))
	})

	t.Run("CLAUDE_CODE_SESSION_ID never changes the session ID", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		inherited := uuid.NewString()
		t.Setenv("CLAUDE_CODE_SESSION_ID", inherited)

		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234})
		assert.Equal(t, sessionUUID, sessionID(t, s, state))

		_, err := s.sessionID(t.Context(), t.TempDir())
		require.Error(t, err, "without a file, the variable is not used either")
	})

	t.Run("a session ID that is not a UUID is returned as recorded", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: "not-a-uuid", ParentStart: 1234})

		assert.Equal(t, "not-a-uuid", sessionID(t, s, state), "audit sync keys the GitLab session with the ID as recorded")
	})

	t.Run("a failed parent lookup fails closed", func(t *testing.T) {
		s, f := testSystem(t)
		f.set(500, fakeProc{ppid: 999, comm: "glab"})
		_, err := s.sessionID(t.Context(), t.TempDir())
		require.ErrorContains(t, err, "could not find the Claude Code process")
	})

	t.Run("an unsupported platform fails closed", func(t *testing.T) {
		s, f := testSystem(t)
		f.err = errUnsupported
		_, err := s.sessionID(t.Context(), t.TempDir())
		require.ErrorIs(t, err, errUnsupported)
	})
}

func TestRecordSessionStart(t *testing.T) {
	t.Run("writes the file for the parent", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))

		path := s.sessionPath(state, 200)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.JSONEq(t, `{"v":1,"session_id":"sess-1","parent_start":1234}`, string(data))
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
		for _, id := range []string{"sess-1", "sess-2", "sess-3"} {
			require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: id}))
			f, err := s.readSessionFile(s.sessionPath(state, 200))
			require.NoError(t, err)
			assert.Equal(t, id, f.SessionID)
		}
	})

	t.Run("sweeps files of exited and reused processes", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, s, state, 999, sessionFile{SessionID: "gone", ParentStart: 1})
		writeSession(t, s, state, 100, sessionFile{SessionID: "reused", ParentStart: 1})
		writeSession(t, s, state, 300, sessionFile{SessionID: "alive", ParentStart: 2000})

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		assert.NoFileExists(t, s.sessionPath(state, 999))
		assert.NoFileExists(t, s.sessionPath(state, 100))
		assert.FileExists(t, s.sessionPath(state, 300))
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

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		f, err := s.readSessionFile(s.sessionPath(state, 200))
		require.NoError(t, err)
		assert.Equal(t, "sess-1", f.SessionID)
		assert.FileExists(t, s.sessionPath(state, 999), "the sweep needs the lock")
	})

	t.Run("refuses a directory that is not private", func(t *testing.T) {
		s, _ := testSystem(t)
		s.dirIsPrivate = func(string) bool { return false }
		state := t.TempDir()

		require.ErrorContains(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}), "is not a directory that only you can write")
		assert.NoFileExists(t, s.sessionPath(state, 200))
	})

	t.Run("rejects a session ID with path characters", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		for _, id := range []string{"", "../x", "a/b", `a\b`, "a.b"} {
			require.Error(t, s.recordSessionStart(state, HookInput{SessionID: id}), id)
		}
		assert.NoDirExists(t, sessionDir(state))
	})
}

// Containers that share a glab config directory share the session files,
// so a file from another PID namespace is not this namespace's to read,
// remove or sweep.
func TestSessionFiles_PIDNamespaces(t *testing.T) {
	sessionUUID := "0f4c2d6a-8a1e-4b7f-9c3d-1e2f3a4b5c6d"
	const ours, theirs = "pid:[4026532002]", "pid:[4026532001]"

	t.Run("a session file from another namespace is not read", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pidNamespace = func() string { return ours }
		state := t.TempDir()
		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234, PIDNamespace: theirs})
		_, err := s.sessionID(t.Context(), state)
		require.ErrorContains(t, err, "the session file is from another PID namespace", "the same PID and start time in another container")

		writeSession(t, s, state, 200, sessionFile{SessionID: sessionUUID, ParentStart: 1234, PIDNamespace: ours})
		assert.Equal(t, sessionUUID, sessionID(t, s, state))
	})

	t.Run("the hook writes the namespace", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pidNamespace = func() string { return ours }
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: sessionUUID}))
		assert.Equal(t, sessionUUID, sessionID(t, s, state))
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
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "11111111-1111-4111-8111-111111111111"}))
		theirFile := s.sessionPath(state, 200)
		s.pidNamespace = func() string { return ours }
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: sessionUUID}))

		assert.NotEqual(t, theirFile, s.sessionPath(state, 200))
		assert.Equal(t, sessionUUID, sessionID(t, s, state))
		s.pidNamespace = func() string { return theirs }
		assert.Equal(t, "11111111-1111-4111-8111-111111111111", sessionID(t, s, state), "the other container's file is still there")
	})

	t.Run("the same PID on two hosts keeps two files", func(t *testing.T) {
		s, _ := testSystem(t)
		// The initial PID namespace has the same inode on every host.
		s.pidNamespace = func() string { return "pid:[4026531836]" }
		state := t.TempDir()
		s.bootSession = func() string { return "host-2" }
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "11111111-1111-4111-8111-111111111111"}))
		s.bootSession = func() string { return "host-1" }
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: sessionUUID}))

		assert.Equal(t, sessionUUID, sessionID(t, s, state))
		s.bootSession = func() string { return "host-2" }
		assert.Equal(t, "11111111-1111-4111-8111-111111111111", sessionID(t, s, state), "a sweep on host-1 leaves the files of host-2")
	})

	t.Run("a sweep leaves the recent files of another namespace or boot", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		s.pidNamespace = func() string { return theirs }
		writeSession(t, s, state, 999, sessionFile{SessionID: "theirs", ParentStart: 1, PIDNamespace: theirs})
		theirs999 := s.sessionPath(state, 999)
		require.NoError(t, writePrivateFile(filepath.Join(sessionDir(state), "995.json"), []byte(`{"v":1,"parent_start":1}`)))
		s.pidNamespace = func() string { return ours }
		writeSession(t, s, state, 998, sessionFile{SessionID: "ours", ParentStart: 1, PIDNamespace: ours})
		writeSession(t, s, state, 997, sessionFile{SessionID: "unknown", ParentStart: 1})

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		assert.FileExists(t, theirs999, "its process may be alive in its own namespace")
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
		for path, age := range map[string]time.Duration{old: staleScopeAge + time.Hour, recent: staleScopeAge - time.Hour} {
			require.NoError(t, os.Chtimes(path, time.Now().Add(-age), time.Now().Add(-age)))
		}
		s.pidNamespace = func() string { return ours }

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		assert.NoFileExists(t, old, "a container that has gone leaves its files")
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

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: sessionUUID}))
		require.True(t, replaced)
		f, err := s.readSessionFile(path)
		require.NoError(t, err)
		assert.Equal(t, ours, f.PIDNamespace)
	})
}

// On a file system without locks, the session lock always fails, and the
// files of exited processes are still swept.
func TestSessionFiles_SweptWhereLocksFail(t *testing.T) {
	s, _ := testSystem(t)
	state := t.TempDir()
	require.NoError(t, ensurePrivateDir(sessionDir(state)))
	require.NoError(t, os.Mkdir(filepath.Join(sessionDir(state), ".lock"), 0o700), "opening the lock file then fails")
	require.NoError(t, writePrivateFile(s.sessionPath(state, 999), []byte(`{"v":1,"parent_start":1}`)))

	require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
	assert.NoFileExists(t, s.sessionPath(state, 999))
}

func TestRecordSessionEnd(t *testing.T) {
	t.Run("deletes the file of the ending session", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		require.NoError(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}))
		assert.NoFileExists(t, s.sessionPath(state, 200))
	})

	t.Run("keeps the new session's file after /clear", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-2"}))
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
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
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
		// Some sandboxes hide these; the file names then do without them.
		if _, err := os.Stat("/proc/sys/kernel/random/boot_id"); err == nil {
			_, err := uuid.Parse(processBootSession())
			require.NoError(t, err, "the kernel's boot ID")
		}
		if _, err := os.Lstat("/proc/self/ns/pid"); err == nil {
			assert.Regexp(t, `^pid:\[[0-9]+\]$`, s.pidNamespace())
		}
	} else {
		assert.Empty(t, s.pidNamespace())
		_, err := uuid.Parse(processBootSession())
		require.NoError(t, err, "the boot session UUID, which names the session files")
	}
}
