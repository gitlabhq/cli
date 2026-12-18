//go:build linux

package agentsession

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

type osProcs struct{}

func (osProcs) parent(pid int) (int, int64, string, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, "", err
	}
	// The command name in parentheses may itself contain spaces or
	// parentheses, so the fields are read after the last ")".
	_, rest, ok := bytes.CutLast(stat, []byte(")"))
	if !ok {
		return 0, 0, "", fmt.Errorf("unexpected format of /proc/%d/stat", pid)
	}
	// After ")" come field 3 (state), field 4 (ppid), ... field 22 (start time).
	fields := strings.Fields(string(rest))
	if len(fields) < 20 {
		return 0, 0, "", fmt.Errorf("unexpected format of /proc/%d/stat", pid)
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, "", err
	}
	start, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0, 0, "", err
	}
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return 0, 0, "", err
	}
	return ppid, start, strings.TrimSpace(string(comm)), nil
}

// processBootID returns the kernel's random ID for this boot. Start times
// in /proc count from boot, so after a reboot the same PID and start time
// can appear again. Without it the key still works, as the key is not a
// secret: at worst a process after a reboot shares a GitLab session row.
func processBootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		dbg.Debugf("could not read the boot ID for the fallback session key: %v", err)
		return ""
	}
	return strings.TrimSpace(string(data))
}

// processBootSession is the boot ID, which also differs between hosts.
func processBootSession() string {
	return processBootID()
}

// processPIDNamespace returns the PID namespace of this process, such as
// pid:[4026531836]. Containers on one host share the boot ID and the clock
// that start times count from, and their PIDs repeat.
func processPIDNamespace() string {
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		dbg.Debugf("could not read the PID namespace for the fallback session key: %v", err)
		return ""
	}
	return ns
}
