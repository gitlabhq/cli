//go:build !windows

package login

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func dirWritable(dir string) error {
	return unix.Access(dir, unix.W_OK)
}

// rootOnlyWritable returns why a user other than root can change path, or ""
// when only root can. For a parent, only the entries already in it matter,
// and the sticky bit keeps other users from renaming those, as in /tmp.
func rootOnlyWritable(path string, parent bool) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != 0 {
		return fmt.Sprintf("it is owned by uid %d", st.Uid), nil
	}
	if parent && info.Mode()&os.ModeSticky != 0 {
		return "", nil
	}
	if perm := info.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Sprintf("its mode %s lets group or others write to it", perm), nil
	}
	return "", nil
}
