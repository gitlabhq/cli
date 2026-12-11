//go:build !windows

package policy

import "syscall"

var droppedErrnos = []error{syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE}
