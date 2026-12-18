package session

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// StateDirEnv names the directory holding the proxy's runtime state (address,
// pid, CA). `job-proxy start` exports it so `job-proxy stop` finds the same
// daemon, and a caller can set it to pin a known location.
const StateDirEnv = "GLAB_DF_JOB_PROXY_STATE_DIR"

// ExportsFile holds the Exports of `job-proxy start` as JSON, so a repeated
// start in the same shell can print them again.
const ExportsFile = "exports.json"

// Exports is the environment `job-proxy start` printed, as KEY=value strings,
// and the --scope it printed them for.
type Exports struct {
	Scope string   `json:"scope"`
	Env   []string `json:"env"`
}

// NewStateDir returns the runtime-state directory for a new proxy: the one
// named by StateDirEnv, or else a fresh directory that only the current user
// can list or write. A shared fixed path would let concurrent jobs on one host
// clobber each other's CA and pid, and let another user plant files the job
// then trusts.
//
// Other users can still pass through the directory, so a command the job runs
// as another user, such as with su, finds the wrappers and CA files in it.
//
// The path is absolute. start puts it in the job's PATH and in the wrappers'
// CA variables, which must still work after the job changes directory.
func NewStateDir() (string, error) {
	if dir := os.Getenv(StateDirEnv); dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		existing := filepath.Dir(abs)
		for !exists(existing) && existing != filepath.Dir(existing) {
			existing = filepath.Dir(existing)
		}
		if err := os.MkdirAll(abs, traversable); err != nil {
			return "", err
		}
		// The umask can strip traversal from the directories MkdirAll made.
		for dir := abs; dir != existing; dir = filepath.Dir(dir) {
			if err := letOthersTraverse(dir); err != nil {
				return "", err
			}
		}
		return abs, nil
	}
	dir, err := os.MkdirTemp("", "glab-df-job-proxy-")
	if err != nil {
		return "", err
	}
	if err := letOthersTraverse(dir); err != nil {
		return "", err
	}
	return filepath.Abs(dir)
}

// traversable lets other users pass through a directory without listing or
// writing it.
const traversable = 0o711

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// letOthersTraverse adds traversal by group and others to dir, keeping its
// other mode bits. It changes nothing when dir already allows it, such as a
// pinned directory that is shared.
func letOthersTraverse(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	mode := info.Mode() & (fs.ModePerm | fs.ModeSticky | fs.ModeSetgid | fs.ModeSetuid)
	if mode&0o011 == 0o011 {
		return nil
	}
	return os.Chmod(dir, mode|0o011)
}

// LogBaseDir returns the directory the job-level proxy writes its CI log
// under: CI_PROJECT_DIR in a CI/CD job, otherwise the working directory.
func LogBaseDir() (string, error) {
	if dir := os.Getenv("CI_PROJECT_DIR"); dir != "" {
		return dir, nil
	}
	return os.Getwd()
}

// SaveExports records e in stateDir.
func SaveExports(stateDir string, e Exports) error {
	b, err := json.Marshal(e) //nolint:forbidigo // state file on disk, not stdout output
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stateDir, ExportsFile), b, 0o600)
}

// RunningExports returns the Exports saved by the start whose exports environ
// carries, when its proxy is still running. environ carries them when
// its PATH has that start's wrappers, as in the package-managers scope, or its
// HTTPS_PROXY is that proxy, as in the job scope; otherwise ok is false. It
// fails when that proxy has stopped: every package manager variable still
// points at it, so a new proxy would take it for the corporate proxy.
func RunningExports(environ []string) (Exports, bool, error) {
	values := map[string]string{}
	for _, kv := range environ {
		if k, v, found := strings.Cut(kv, "="); found {
			values[k] = v
		}
	}
	stateDir := values[StateDirEnv]
	if stateDir == "" {
		return Exports{}, false, nil
	}
	wrapped := slices.Contains(filepath.SplitList(values["PATH"]), filepath.Join(stateDir, WrappersDir))
	if !wrapped {
		routed, err := routedThrough(stateDir, cmp.Or(values["HTTPS_PROXY"], values["https_proxy"]))
		if err != nil || !routed {
			return Exports{}, false, err
		}
	}
	pidText, err := readTrimmed(filepath.Join(stateDir, PIDFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Exports{}, false, fmt.Errorf("reading the pid of the Dependency Firewall proxy in %s: %w", stateDir, err)
	}
	if err == nil {
		pid, err := strconv.Atoi(pidText)
		if err != nil {
			return Exports{}, false, fmt.Errorf("reading the pid of the Dependency Firewall proxy in %s: %w", stateDir, err)
		}
		if pid > 0 && processAlive(pid) {
			e, err := readExports(stateDir, wrapped)
			return e, err == nil, err
		}
	}
	return Exports{}, false, fmt.Errorf("this shell is still routed through the Dependency Firewall proxy in %s, which is no longer running. Run start in a new shell", stateDir)
}

// routedThrough reports whether httpsProxy is the proxy in stateDir. A state
// directory without an address file has no proxy.
func routedThrough(stateDir, httpsProxy string) (bool, error) {
	host := proxyHost(httpsProxy)
	if host == "" {
		return false, nil
	}
	addr, err := readTrimmed(filepath.Join(stateDir, AddrFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the address of the Dependency Firewall proxy in %s: %w", stateDir, err)
	}
	return host == addr, nil
}

// readExports returns the saved exports. The shell keeps its own NO_PROXY, and
// its PATH when it is routed through the wrappers: the job may have added hosts
// or directories to them since.
func readExports(stateDir string, keepPath bool) (Exports, error) {
	var e Exports
	b, err := os.ReadFile(filepath.Join(stateDir, ExportsFile))
	if err == nil {
		err = json.Unmarshal(b, &e)
	}
	if err != nil {
		return Exports{}, fmt.Errorf("reading the exports of the Dependency Firewall proxy in %s: %w", stateDir, err)
	}
	e.Env = slices.DeleteFunc(e.Env, func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return k == "NO_PROXY" || k == "no_proxy" || keepPath && k == "PATH"
	})
	return e, nil
}

func proxyHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

func readTrimmed(path string) (string, error) {
	b, err := os.ReadFile(path)
	return strings.TrimSpace(string(b)), err
}
