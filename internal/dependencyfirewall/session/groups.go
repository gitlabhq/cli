package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/proxy"
)

const (
	// ListenersFile holds the address of each proxy group's own listener, as
	// a JSON object keyed by group name. The daemon writes it before AddrFile.
	ListenersFile = "listeners.json"
	// NoticesFile holds the lines saying which outbound proxy each group's
	// traffic uses, and the warnings the daemon raised while starting, one
	// per line, for `job-proxy start` to print in the job log. The daemon
	// writes it before AddrFile.
	NoticesFile = "notices.txt"
)

// proxyGroup is a family of package-manager proxy settings that the job
// points at a listener of its own when the managers reading them have an
// outbound proxy of their own. The daemon cannot tell which tool sent a
// request, but it knows which listener received it, so each family's traffic
// leaves through the proxy those managers would have used.
type proxyGroup struct {
	name string
	// manager's resolver reads the family's variables and config files.
	manager pm.PackageManager
	// owns reports whether a routing variable belongs to the family. Maven
	// reads no routing variable: JVMTrustEnv names its listener in the
	// generated settings.xml instead.
	owns func(key string) bool
}

const mavenGroup = "maven"

// proxyGroups lists the families. npm, pnpm 10, node-gyp under npm and Yarn
// Classic's fallback all read npm_config_* in any case, so those variables
// share one listener whichever manager's routing sets them. pnpm 11 and later
// read only PNPM_CONFIG_*, which no group owns, so they use the default
// listener.
func proxyGroups() []proxyGroup {
	return []proxyGroup{
		{name: "npm", manager: pm.NPM(), owns: func(k string) bool { return hasPrefixFold(k, "npm_config_") }},
		{name: "yarn", manager: pm.Yarn(), owns: func(k string) bool { return hasPrefixFold(k, "yarn_") }},
		{name: "pip", manager: pm.Pip(), owns: func(k string) bool { return k == "PIP_PROXY" }},
		{name: "cargo", manager: pm.Cargo(), owns: func(k string) bool { return k == "CARGO_HTTP_PROXY" }},
		{name: mavenGroup, manager: pm.Maven(), owns: func(string) bool { return false }},
	}
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// listenerURL returns the proxy URL a routing variable named key points at.
func listenerURL(key, defaultURL string, groupURLs map[string]string) string {
	for _, g := range proxyGroups() {
		if !g.owns(key) {
			continue
		}
		if u, ok := groupURLs[g.name]; ok {
			return u
		}
		break
	}
	return defaultURL
}

// jobProxyResolver resolves a manager's own outbound proxy, as
// pm.JobUpstreamProxyOptions does.
type jobProxyResolver func(manager pm.PackageManager, environ []string, dir string) ([]proxy.Option, []string, error)

// startGroupListeners starts a listener for each proxy group whose managers
// would use an outbound proxy other than the one HTTPS_PROXY, HTTP_PROXY and
// NO_PROXY give, resolved from environ and dir. It returns the listeners'
// addresses and a notice for each group that has its own proxy settings. A
// group whose settings can't be read keeps the default listener, with a
// notice saying so, because failing here would fail every job the proxy
// wraps, including ones that never run that manager.
func startGroupListeners(p *proxy.Proxy, environ []string, dir string, resolve jobProxyResolver) (map[string]string, []string, error) {
	addrs := map[string]string{}
	var notices []string
	for _, g := range proxyGroups() {
		opts, sources, err := resolve(g.manager, environ, dir)
		if err != nil {
			notices = append(notices, fmt.Sprintf("dependency firewall: %s traffic uses the default outbound proxy, because %v", g.name, err))
			continue
		}
		if len(opts) == 0 {
			continue
		}
		addr, err := p.Listen(opts...)
		if err != nil {
			return nil, nil, fmt.Errorf("starting the %s listener: %w", g.name, err)
		}
		addrs[g.name] = addr
		notices = append(notices, fmt.Sprintf("dependency firewall: %s traffic uses the proxy settings in %s", g.name, strings.Join(sources, ", ")))
	}
	return addrs, notices, nil
}

func writeListeners(stateDir string, addrs map[string]string) error {
	b, err := json.Marshal(addrs) //nolint:forbidigo // written to the state file that job-proxy start reads, not stdout
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stateDir, ListenersFile), b, 0o644)
}

// ReadListenerURLs returns the proxy URL of each group listener the daemon in
// stateDir started, keyed by group name. A missing file means none.
func ReadListenerURLs(stateDir string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, ListenersFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var addrs map[string]string
	if err := json.Unmarshal(b, &addrs); err != nil {
		return nil, fmt.Errorf("reading %s: %w", ListenersFile, err)
	}
	urls := make(map[string]string, len(addrs))
	for name, addr := range addrs {
		urls[name] = "http://" + addr
	}
	return urls, nil
}

func writeNotices(stateDir string, notices []string) error {
	var b strings.Builder
	for _, n := range notices {
		b.WriteString(n + "\n")
	}
	return os.WriteFile(filepath.Join(stateDir, NoticesFile), []byte(b.String()), 0o644)
}

// ReadNotices returns the notices the daemon in stateDir wrote. A missing
// file means none.
func ReadNotices(stateDir string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, NoticesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' }), nil
}
