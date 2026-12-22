package session

import (
	"fmt"
	"strings"
	"sync"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/cilog"
)

// warningLog passes the daemon's warnings to logf and keeps one copy of each
// for the job log: until the proxy is ready, for the notices `job-proxy
// start` prints, and afterwards in the CI log that ci-summary prints.
type warningLog struct {
	baseDir string
	logf    func(string, ...any)

	mu       sync.Mutex
	ready    bool
	startup  []string
	recorded map[string]struct{}
}

func newWarningLog(baseDir string, logf func(string, ...any)) *warningLog {
	return &warningLog{baseDir: baseDir, logf: logf, recorded: map[string]struct{}{}}
}

func (w *warningLog) Logf(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.logf("%s", msg)
	if _, ok := w.recorded[msg]; ok {
		return
	}
	w.recorded[msg] = struct{}{}
	msg = strings.TrimSpace(msg)
	if !w.ready {
		w.startup = append(w.startup, msg)
		return
	}
	updateLog(w.baseDir, "a warning", w.logf, func(l *cilog.Log) { l.AppendWarning(msg) })
}

// markReady returns the warnings raised so far and sends later ones to the
// CI log.
func (w *warningLog) markReady() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ready = true
	return w.startup
}
