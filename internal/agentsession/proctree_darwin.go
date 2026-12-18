//go:build darwin

package agentsession

import (
	"golang.org/x/sys/unix"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

type osProcs struct{}

// parent reports the start time in microseconds since the Unix epoch.
func (osProcs) parent(pid int) (int, int64, string, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, 0, "", err
	}
	start := kp.Proc.P_starttime.Sec*1_000_000 + int64(kp.Proc.P_starttime.Usec)
	return int(kp.Eproc.Ppid), start, unix.ByteSliceToString(kp.Proc.P_comm[:]), nil
}

// processBootID is empty on macOS. Start times there are wall-clock times,
// so they already differ between boots.
func processBootID() string {
	return ""
}

// processBootSession returns the UUID that macOS gives each boot, which
// also differs between hosts.
func processBootSession() string {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		dbg.Debugf("could not read the boot session UUID: %v", err)
		return ""
	}
	return id
}

// processPIDNamespace is empty on macOS, which has no PID namespaces.
func processPIDNamespace() string {
	return ""
}
