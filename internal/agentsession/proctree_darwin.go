//go:build darwin

package agentsession

import "golang.org/x/sys/unix"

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
