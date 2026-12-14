package session

import (
	"io/fs"
	"os"
	"path/filepath"
)

// StateDirEnv names the directory holding the proxy's runtime state (address,
// pid, CA). `job-proxy start` exports it so `job-proxy stop` finds the same
// daemon, and a caller can set it to pin a known location.
const StateDirEnv = "GLAB_DF_JOB_PROXY_STATE_DIR"

// NewStateDir returns the runtime-state directory for a new proxy: the one
// named by StateDirEnv, or else a fresh directory that only the current user
// can list or write. A shared fixed path would let concurrent jobs on one host
// clobber each other's CA and pid, and let another user plant files the job
// then trusts.
//
// Other users can still pass through the directory, so a command the job runs
// as another user, such as with su, finds the wrappers and CA files in it.
//
// The path is absolute. start puts it in the job's PATH and in the wrappers'
// CA variables, which must still work after the job changes directory.
func NewStateDir() (string, error) {
	if dir := os.Getenv(StateDirEnv); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		existing := filepath.Dir(abs)
		for !exists(existing) && existing != filepath.Dir(existing) {
			existing = filepath.Dir(existing)
		}
		if err := os.MkdirAll(abs, traversable); err != nil {
			return "", err
		}
		// The umask can strip traversal from the directories MkdirAll made.
		for dir := abs; dir != existing; dir = filepath.Dir(dir) {
			if err := letOthersTraverse(dir); err != nil {
				return "", err
			}
		}
		return abs, nil
	}
	dir, err := os.MkdirTemp("", "glab-df-job-proxy-")
	if err != nil {
		return "", err
	}
	if err := letOthersTraverse(dir); err != nil {
		return "", err
	}
	return filepath.Abs(dir)
}

// traversable lets other users pass through a directory without listing or
// writing it.
const traversable = 0o711

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// letOthersTraverse adds traversal by group and others to dir, keeping its
// other mode bits. It changes nothing when dir already allows it, such as a
// pinned directory that is shared.
func letOthersTraverse(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	mode := info.Mode() & (fs.ModePerm | fs.ModeSticky | fs.ModeSetgid | fs.ModeSetuid)
	if mode&0o011 == 0o011 {
		return nil
	}
	return os.Chmod(dir, mode|0o011)
}

// LogBaseDir returns the directory the job-level proxy writes its CI log
// under: CI_PROJECT_DIR in a CI/CD job, otherwise the working directory.
func LogBaseDir() (string, error) {
	if dir := os.Getenv("CI_PROJECT_DIR"); dir != "" {
		return dir, nil
	}
	return os.Getwd()
}
