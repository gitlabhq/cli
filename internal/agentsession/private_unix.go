//go:build !windows

package agentsession

import (
	"os"
	"syscall"
)

// isPrivateDir reports whether dir is a directory with mode 0700 owned by
// the current user, so that no other user can have written its files.
func isPrivateDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

// isPrivateFile reports whether path is a regular file with mode 0600
// that the current user owns.
func isPrivateFile(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
