//go:build linux

package agentsession

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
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
