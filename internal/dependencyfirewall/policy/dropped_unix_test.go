//go:build !integration && !windows

package policy

import "syscall"

// Listed apart from droppedErrnos, so a code missing there fails the tests.
var (
	connResetErrno    error = syscall.ECONNRESET
	wantDroppedErrnos       = []error{syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE}
)
