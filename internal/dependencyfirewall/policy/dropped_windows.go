//go:build windows

package policy

import "syscall"

// Go's syscall.ECONNRESET and friends are placeholders on Windows, where
// sockets fail with the WSA codes instead.
var droppedErrnos = []error{syscall.WSAECONNRESET, syscall.WSAECONNABORTED}
