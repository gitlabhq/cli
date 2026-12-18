//go:build !integration

package session

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/policy"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/proxy"
)

func TestBuildJobEnvPointsGroupVariablesAtTheirListeners(t *testing.T) {
	t.Parallel()
	const def = "http://127.0.0.1:1000"
	groups := map[string]string{
		"npm":   "http://127.0.0.1:1001",
		"yarn":  "http://127.0.0.1:1002",
		"pip":   "http://127.0.0.1:1003",
		"cargo": "http://127.0.0.1:1004",
	}
	m := envMap(t, BuildJobEnv(def, groups, "/state/ca-bundle.pem", "", nil))

	want := map[string]string{
		"HTTPS_PROXY": def, "HTTP_PROXY": def, "https_proxy": def, "http_proxy": def,
		// npm, pnpm 10 and Yarn Classic read npm_config_* in any case, so the
		// lowercase ones Yarn's routing sets share npm's listener.
		"NPM_CONFIG_PROXY": groups["npm"], "NPM_CONFIG_HTTPS_PROXY": groups["npm"],
		"npm_config_proxy": groups["npm"], "npm_config_https_proxy": groups["npm"],
		"YARN_HTTPS_PROXY": groups["yarn"], "YARN_HTTP_PROXY": groups["yarn"],
		"PIP_PROXY":        groups["pip"],
		"CARGO_HTTP_PROXY": groups["cargo"],
		// pnpm 11 reads only PNPM_CONFIG_*, which no group owns.
		"PNPM_CONFIG_HTTPS_PROXY": def,
	}
	for k, v := range want {
		assert.Equal(t, v, m[k], k)
	}
	// Routing variables that aren't proxy URLs, such as npm's noproxy pin,
	// keep the value they have without group listeners.
	ungrouped := envMap(t, BuildJobEnv(def, nil, "/state/ca-bundle.pem", "", nil))
	for _, k := range []string{"NPM_CONFIG_NOPROXY", "npm_config_noproxy", "PNPM_CONFIG_NOPROXY", "PNPM_CONFIG_NO_PROXY"} {
		assert.Equal(t, ungrouped[k], m[k], k)
		assert.NotEmpty(t, m[k], k)
	}
}

func TestBuildJobEnvKeepsGroupsWithoutAListenerOnTheDefault(t *testing.T) {
	t.Parallel()
	const def = "http://127.0.0.1:1000"
	m := envMap(t, BuildJobEnv(def, map[string]string{"pip": "http://127.0.0.1:1003"}, "/state/ca-bundle.pem", "", nil))

	assert.Equal(t, "http://127.0.0.1:1003", m["PIP_PROXY"])
	for _, k := range []string{"NPM_CONFIG_HTTPS_PROXY", "npm_config_https_proxy", "YARN_HTTPS_PROXY", "CARGO_HTTP_PROXY", "HTTPS_PROXY"} {
		assert.Equal(t, def, m[k], k)
	}
}

func TestReadListenerURLs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	urls, err := ReadListenerURLs(dir)
	require.NoError(t, err)
	assert.Empty(t, urls)

	require.NoError(t, writeListeners(dir, map[string]string{"pip": "127.0.0.1:1003"}))
	urls, err = ReadListenerURLs(dir)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"pip": "http://127.0.0.1:1003"}, urls)

	require.NoError(t, os.WriteFile(filepath.Join(dir, ListenersFile), []byte("{"), 0o644))
	_, err = ReadListenerURLs(dir)
	assert.Error(t, err)
}

func TestReadNotices(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	notices, err := ReadNotices(dir)
	require.NoError(t, err)
	assert.Empty(t, notices)

	want := []string{"dependency firewall: pip traffic uses the proxy settings in PIP_PROXY", "dependency firewall: cargo traffic uses the default outbound proxy, because x"}
	require.NoError(t, writeNotices(dir, want))
	notices, err = ReadNotices(dir)
	require.NoError(t, err)
	assert.Equal(t, want, notices)
}

type allowAll struct{}

func (allowAll) Check(context.Context, policy.Request) (policy.Result, error) {
	return policy.Result{}, nil
}

func startTestProxy(t *testing.T) *proxy.Proxy {
	t.Helper()
	p, err := proxy.New(proxy.DefaultMatchers(), allowAll{}, "group/proj")
	require.NoError(t, err)
	require.NoError(t, p.Start())
	t.Cleanup(p.Stop)
	return p
}

type resolution struct {
	sources []string
	err     error
}

// fakeResolver resolves each manager named in byName to a direct connection
// from the given sources, or to its error, and any other manager to none. The
// real resolver reads machine-wide files such as /etc/pip.conf, which only
// the pm package's tests can point elsewhere.
func fakeResolver(byName map[string]resolution) jobProxyResolver {
	return func(m pm.PackageManager, _ []string, _ string) ([]proxy.Option, []string, error) {
		r, ok := byName[m.Name()]
		if !ok {
			return nil, nil, nil
		}
		if r.err != nil {
			return nil, nil, r.err
		}
		direct := proxy.WithUpstreamProxyFor("https", func(*http.Request) (*url.URL, error) { return nil, nil })
		return []proxy.Option{direct}, r.sources, nil
	}
}

func TestStartGroupListenersOnlyForGroupsWithTheirOwnProxy(t *testing.T) {
	t.Parallel()
	resolve := fakeResolver(map[string]resolution{
		"pip":   {sources: []string{"PIP_PROXY"}},
		"cargo": {sources: []string{"CARGO_HTTP_PROXY", "/home/u/.cargo/config.toml (http.proxy)"}},
	})

	addrs, notices, err := startGroupListeners(startTestProxy(t), nil, t.TempDir(), resolve)
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"pip", "cargo"}, slices.Collect(maps.Keys(addrs)))
	assert.NotEqual(t, addrs["pip"], addrs["cargo"])
	assert.Equal(t, []string{
		"dependency firewall: pip traffic uses the proxy settings in PIP_PROXY",
		"dependency firewall: cargo traffic uses the proxy settings in CARGO_HTTP_PROXY, /home/u/.cargo/config.toml (http.proxy)",
	}, notices)
}

func TestStartGroupListenersFallsBackWhenSettingsCannotBeRead(t *testing.T) {
	t.Parallel()
	resolve := fakeResolver(map[string]resolution{
		"pip":   {sources: []string{"PIP_PROXY"}},
		"cargo": {err: errors.New("failed to read the cargo proxy settings")},
	})

	addrs, notices, err := startGroupListeners(startTestProxy(t), nil, t.TempDir(), resolve)
	require.NoError(t, err)

	assert.Equal(t, []string{"pip"}, slices.Collect(maps.Keys(addrs)))
	assert.Equal(t, []string{
		"dependency firewall: pip traffic uses the proxy settings in PIP_PROXY",
		"dependency firewall: cargo traffic uses the default outbound proxy, because failed to read the cargo proxy settings",
	}, notices)
}

func TestStartGroupListenersWithoutOwnProxies(t *testing.T) {
	t.Parallel()
	addrs, notices, err := startGroupListeners(startTestProxy(t), nil, t.TempDir(), fakeResolver(nil))
	require.NoError(t, err)
	assert.Empty(t, addrs)
	assert.Empty(t, notices)
}
