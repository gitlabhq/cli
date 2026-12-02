package gaig

import (
	"os"
	"os/exec"
)

// StartDetached starts this glab with args in dir, in its own session with
// no standard streams, and doesn't wait for it.
func StartDetached(dir string, env []string, args ...string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = detachedProcAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
