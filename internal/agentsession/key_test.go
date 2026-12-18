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

func writeSession(t *testing.T, stateDir string, p agentProcess, sessionID string) {
	t.Helper()
	data, err := json.Marshal(sessionFile{V: sessionFileVersion, SessionID: sessionID})
	require.NoError(t, err)
	require.NoError(t, ensurePrivateDir(sessionDir(stateDir)))
	require.NoError(t, writePrivateFile(sessionPath(stateDir, p), data))
}

func TestSessionID(t *testing.T) {
	sessionUUID := "0f4c2d6a-8a1e-4b7f-9c3d-1e2f3a4b5c6d"

	t.Run("the file for the parent gives the session ID", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, state, claudeProc, sessionUUID)

		assert.Equal(t, sessionUUID, sessionID(t, s, state))
	})

	t.Run("another PID's file is never read", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 100 * time.Millisecond
		state := t.TempDir()
		writeSession(t, state, agentProcess{pid: 300, start: 2000}, sessionUUID)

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

	t.Run("a reused PID does not get the file of the earlier process", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, state, agentProcess{pid: 200, start: 999}, sessionUUID)

		_, err := s.sessionID(t.Context(), state)
		require.EqualError(t, err, noSession+"no session file from the SessionStart hook")
	})

	t.Run("a file another user may have written gives no session and says why", func(t *testing.T) {
		s, _ := testSystem(t)
		s.fileIsPrivate = func(string) bool { return false }
		state := t.TempDir()
		writeSession(t, state, claudeProc, sessionUUID)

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
			require.NoError(t, writePrivateFile(sessionPath(state, claudeProc), []byte(tc.data)))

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
		writeSession(t, state, claudeProc, sessionUUID)
		require.NoError(t, os.Chmod(sessionDir(state), 0o777))

		_, err := s.sessionFor(state, claudeProc)
		require.ErrorIs(t, err, errSessionDirNotPrivate)
	})

	t.Run("a file that another user may have written is ignored, even by a waiting run", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 100 * time.Millisecond
		s.fileIsPrivate = func(string) bool { return false }
		state := t.TempDir()
		writeSession(t, state, claudeProc, sessionUUID)

		_, err := s.sessionID(t.Context(), state)
		require.ErrorContains(t, err, "is not a regular 0600 file of this user", "tightening the directory does not make a planted file trustworthy")
	})

	t.Run("a file readable by others is ignored", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("session files are not used on Windows")
		}
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, state, claudeProc, sessionUUID)
		require.NoError(t, os.Chmod(sessionPath(state, claudeProc), 0o644))

		_, err := s.sessionID(t.Context(), state)
		require.ErrorContains(t, err, "is not a regular 0600 file of this user")
	})

	t.Run("a file written while polling gives the session ID", func(t *testing.T) {
		s, _ := testSystem(t)
		s.pollTimeout = 2 * time.Second
		state := t.TempDir()
		data, err := json.Marshal(sessionFile{V: 1, SessionID: sessionUUID})
		require.NoError(t, err)
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		written := make(chan error, 1)
		go func() {
			time.Sleep(200 * time.Millisecond)
			written <- writePrivateFile(sessionPath(state, claudeProc), data)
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
			written <- writePrivateFile(sessionPath(state, claudeProc), []byte("{"))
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

		writeSession(t, state, claudeProc, sessionUUID)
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
		writeSession(t, state, claudeProc, sessionUUID)
		require.Equal(t, sessionUUID, sessionID(t, s, state))

		cleared := uuid.NewString()
		writeSession(t, state, claudeProc, cleared)
		assert.Equal(t, cleared, sessionID(t, s, state))
	})

	t.Run("CLAUDE_CODE_SESSION_ID never changes the session ID", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		inherited := uuid.NewString()
		t.Setenv("CLAUDE_CODE_SESSION_ID", inherited)

		writeSession(t, state, claudeProc, sessionUUID)
		assert.Equal(t, sessionUUID, sessionID(t, s, state))

		_, err := s.sessionID(t.Context(), t.TempDir())
		require.Error(t, err, "without a file, the variable is not used either")
	})

	t.Run("a session ID that is not a UUID is returned as recorded", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		writeSession(t, state, claudeProc, "not-a-uuid")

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

		path := sessionPath(state, claudeProc)
		assert.Equal(t, "200-1234.json", filepath.Base(path), "the file is named by the PID and the start time")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.JSONEq(t, `{"v":1,"session_id":"sess-1"}`, string(data))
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
			f, err := s.readSessionFile(sessionPath(state, claudeProc))
			require.NoError(t, err)
			assert.Equal(t, id, f.SessionID)
		}
	})

	t.Run("sweeps only the session files that are staleSessionAge old", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		dir := sessionDir(state)
		require.NoError(t, ensurePrivateDir(dir))
		old, recent := time.Now().Add(-staleSessionAge-time.Hour), time.Now().Add(-staleSessionAge+time.Hour)
		tests := []struct {
			file    string
			modTime time.Time
			swept   bool
			why     string
		}{
			{"999-1.json", old, true, "whether its process still runs is not checked"},
			{"998-1.json", recent, false, "its process may run where this one cannot see it"},
			{"host-1-pid4026532001.997.json", old, true, "a file in the earlier format"},
			{"host-1.992.fallback.json", old, true, "a marker in the earlier format"},
			{".lock", old, false, "the lock file of an earlier glab"},
			{".996-1.json", old, false, "a name that starts with a dot is not a session file"},
			{".995-1.json1234567890", old, false, "the temporary file of a write in progress"},
			{"994-1.json.bak", old, false, "not a session file"},
		}
		for _, tc := range tests {
			path := filepath.Join(dir, tc.file)
			require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
			require.NoError(t, os.Chtimes(path, tc.modTime, tc.modTime))
		}
		subdir := filepath.Join(dir, "993-1.json")
		require.NoError(t, os.Mkdir(subdir, 0o700))
		require.NoError(t, os.Chtimes(subdir, old, old))

		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		for _, tc := range tests {
			if tc.swept {
				assert.NoFileExists(t, filepath.Join(dir, tc.file), tc.why)
			} else {
				assert.FileExists(t, filepath.Join(dir, tc.file), tc.why)
			}
		}
		assert.DirExists(t, subdir, "a directory is not a session file")
		assert.FileExists(t, sessionPath(state, claudeProc))
	})

	t.Run("refuses a directory that is not private", func(t *testing.T) {
		s, _ := testSystem(t)
		s.dirIsPrivate = func(string) bool { return false }
		state := t.TempDir()

		require.ErrorContains(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}), "is not a directory that only you can write")
		assert.NoFileExists(t, sessionPath(state, claudeProc))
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

func TestRecordSessionEnd(t *testing.T) {
	t.Run("deletes the file of the ending session", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		require.NoError(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}))
		assert.NoFileExists(t, sessionPath(state, claudeProc))
	})

	t.Run("keeps the new session's file after /clear", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-1"}))
		require.NoError(t, s.recordSessionStart(state, HookInput{SessionID: "sess-2"}))
		require.NoError(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}))

		f, err := s.readSessionFile(sessionPath(state, claudeProc))
		require.NoError(t, err)
		assert.Equal(t, "sess-2", f.SessionID)
	})

	t.Run("keeps the file of an earlier process with the same PID", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		earlier := agentProcess{pid: claudeProc.pid, start: 999}
		writeSession(t, state, earlier, "sess-1")

		require.NoError(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}))
		assert.FileExists(t, sessionPath(state, earlier))
	})

	t.Run("does nothing without a file", func(t *testing.T) {
		s, _ := testSystem(t)
		require.NoError(t, s.recordSessionEnd(t.TempDir(), HookInput{SessionID: "sess-1"}))
	})

	t.Run("reports a session file it rejects and keeps it", func(t *testing.T) {
		s, _ := testSystem(t)
		state := t.TempDir()
		require.NoError(t, ensurePrivateDir(sessionDir(state)))
		require.NoError(t, writePrivateFile(sessionPath(state, claudeProc), []byte("{")))

		require.ErrorContains(t, s.recordSessionEnd(state, HookInput{SessionID: "sess-1"}), "parse the session file")
		assert.FileExists(t, sessionPath(state, claudeProc))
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
}
