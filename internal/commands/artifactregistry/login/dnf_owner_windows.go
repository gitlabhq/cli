//go:build windows

package login

import (
	"errors"
	"os"
)

// fileOwner is never reached on Windows: --dnf refuses to run anywhere but
// Linux before it looks at a file's owner.
func fileOwner(os.FileInfo) (int, error) {
	return 0, errors.New("file owners are not read on Windows")
}
