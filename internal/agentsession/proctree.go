package agentsession

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// maxShellWalk bounds how many shells are stepped over to reach the
// Claude Code process.
const maxShellWalk = 6

// procTable reads the process table. Tests replace it.
type procTable interface {
	// parent returns the parent PID, start time, and command name of pid.
	parent(pid int) (ppid int, start int64, comm string, err error)
}

// system is what the package reads from the operating system. Tests build
// their own.
type system struct {
	procs   procTable
	selfPID func() int
	// bootID identifies the current boot, where start times count from boot.
	bootID func() string
	// pidNamespace identifies the PID namespace, where PIDs repeat between
	// containers on one host.
	pidNamespace func() string
	// bootSession identifies this boot of this host, on every platform that
	// has such an ID. It names the session files.
	bootSession   func() string
	dirIsPrivate  func(dir string) bool
	fileIsPrivate func(path string) bool
	// The helper polls for the session file because Claude Code can run it
	// before the SessionStart hook.
	pollInterval time.Duration
	pollTimeout  time.Duration
}

func osSystem() *system {
	return &system{
		procs:         osProcs{},
		selfPID:       os.Getpid,
		bootID:        processBootID,
		pidNamespace:  processPIDNamespace,
		bootSession:   processBootSession,
		dirIsPrivate:  isPrivateDir,
		fileIsPrivate: isPrivateFile,
		pollInterval:  25 * time.Millisecond,
		pollTimeout:   2 * time.Second,
	}
}

// errUnsupported is returned where the process table cannot be read.
// There, a key derived from the parent PID alone would change on every run
// and could be reused by another process, so the caller fails closed.
var errUnsupported = errors.New("finding the Claude Code process is not supported on this platform")

// agentProcess is a process identified by its PID and start time, so that
// a reused PID is a different process.
type agentProcess struct {
	pid   int
	start int64
}

// agentParent returns the Claude Code process that ran this one: the
// nearest ancestor that is not a shell. Claude Code runs hooks and headers
// helpers as shell command strings, and the shell usually execs the
// command, so this is normally the parent: the session's claude process,
// or node for an npm install. Shells that do not exec, including wrapper
// scripts, are stepped over.
func (s *system) agentParent() (agentProcess, error) {
	pid, _, _, err := s.procs.parent(s.selfPID())
	if err != nil {
		return agentProcess{}, err
	}
	for range maxShellWalk {
		ppid, start, comm, err := s.procs.parent(pid)
		if err != nil {
			return agentProcess{}, err
		}
		if !isShell(comm) {
			return agentProcess{pid: pid, start: start}, nil
		}
		if ppid <= 1 {
			break
		}
		pid = ppid
	}
	return agentProcess{}, fmt.Errorf("no ancestor within %d levels is not a shell", maxShellWalk)
}

// alive reports whether p is still running, and not a reused PID.
func (s *system) alive(p agentProcess) bool {
	_, start, _, err := s.procs.parent(p.pid)
	return err == nil && start == p.start
}

var shells = map[string]struct{}{
	"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "fish": {},
	"ksh": {}, "csh": {}, "tcsh": {},
}

func isShell(comm string) bool {
	_, ok := shells[filepath.Base(strings.TrimPrefix(comm, "-"))]
	return ok
}
