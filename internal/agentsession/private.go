package agentsession

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"gitlab.com/gitlab-org/cli/internal/config"
)

// ensurePrivateDir creates dir, or tightens it, to mode 0700.
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// writePrivateFile replaces path atomically with a mode 0600 file. A file
// already at path with other permissions is removed first, because the
// atomic write keeps existing permissions.
func writePrivateFile(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || !config.HasSecurePerms(info.Mode().Perm())) {
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := config.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	return nil
}
