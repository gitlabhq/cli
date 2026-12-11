//go:build !windows

package login

import (
	"fmt"
	"os"
	"syscall"
)

func fileOwner(info os.FileInfo) (int, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("cannot read the owner of %s", info.Name())
	}
	return int(stat.Uid), nil
}
