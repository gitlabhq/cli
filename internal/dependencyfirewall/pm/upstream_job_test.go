//go:build !integration

package pm

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/proxy"
)

func TestJobUpstreamProxyOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		manager     PackageManager
		env         []string
		files       map[string]string
		wantSources []string
	}{
		{name: "no proxy anywhere", manager: NPM()},
		{
			name:    "npm with only HTTPS_PROXY matches the default",
			manager: NPM(),
			env:     []string{"HTTPS_PROXY=http://corp:3128", "NO_PROXY=internal.example"},
		},
		{
			name:        "npm sends plain HTTP through HTTPS_PROXY when HTTP_PROXY differs",
			manager:     NPM(),
			env:         []string{"HTTPS_PROXY=http://corp:3128", "HTTP_PROXY=http://plain:3128"},
			wantSources: []string{"HTTPS_PROXY"},
		},
		{
			name:        "npm noproxy differs from NO_PROXY",
			manager:     NPM(),
			env:         []string{"HTTPS_PROXY=http://corp:3128"},
			files:       map[string]string{"home/.npmrc": "noproxy=registry.internal\n"},
			wantSources: []string{"HTTPS_PROXY"},
		},
		{
			name:        "npm proxy in ~/.npmrc",
			manager:     NPM(),
			files:       map[string]string{"home/.npmrc": "https-proxy=http://own:1\n"},
			wantSources: []string{"$ROOT/home/.npmrc (https-proxy)"},
		},
		{
			name:    "npm ignores a project .npmrc",
			manager: NPM(),
			files:   map[string]string{"proj/.npmrc": "https-proxy=http://own:1\n"},
		},
		{
			name:        "yarn proxy in ~/.yarnrc.yml",
			manager:     Yarn(),
			files:       map[string]string{"proj/package.json": `{"packageManager": "yarn@4.9.2"}`, "home/.yarnrc.yml": "httpsProxy: http://own:1\n"},
			wantSources: []string{"$ROOT/home/.yarnrc.yml (httpsProxy)"},
		},
		{
			name:        "yarn reads ~/.yarnrc.yml when Classic has no proxy, for a Yarn 2 pin in a subdirectory",
			manager:     Yarn(),
			files:       map[string]string{"proj/frontend/package.json": `{"packageManager": "yarn@4.9.2"}`, "home/.yarnrc.yml": "httpsProxy: http://own:1\n"},
			wantSources: []string{"$ROOT/home/.yarnrc.yml (httpsProxy)"},
		},
		{
			name:        "yarn Classic's own proxy wins over ~/.yarnrc.yml",
			manager:     Yarn(),
			files:       map[string]string{"home/.yarnrc": "https-proxy \"http://classic:1\"\n", "home/.yarnrc.yml": "httpsProxy: http://own:1\n"},
			wantSources: []string{"$ROOT/home/.yarnrc (https-proxy)"},
		},
		{
			name:    "yarn ~/.yarnrc.yml fallback equal to HTTPS_PROXY matches the default, NO_PROXY included",
			manager: Yarn(),
			env:     []string{"HTTPS_PROXY=http://corp:3128", "NO_PROXY=nexus.internal"},
			files:   map[string]string{"home/.yarnrc.yml": "httpsProxy: http://corp:3128\n"},
		},
		{
			name:    "yarn keeps Classic's reading of an empty YARN_HTTPS_PROXY",
			manager: Yarn(),
			env:     []string{"YARN_HTTPS_PROXY="},
			files:   map[string]string{"home/.yarnrc.yml": "httpsProxy: http://own:1\n"},
		},
		{
			name:        "pip PIP_PROXY",
			manager:     Pip(),
			env:         []string{"PIP_PROXY=http://own:1"},
			wantSources: []string{"PIP_PROXY"},
		},
		{
			name:        "pip PIP_PROXY equal to HTTPS_PROXY still ignores NO_PROXY",
			manager:     Pip(),
			env:         []string{"PIP_PROXY=http://corp:3128", "HTTPS_PROXY=http://corp:3128", "NO_PROXY=internal.example"},
			wantSources: []string{"PIP_PROXY"},
		},
		{
			name:    "pip PIP_PROXY equal to HTTPS_PROXY without NO_PROXY matches the default",
			manager: Pip(),
			env:     []string{"PIP_PROXY=http://corp:3128", "HTTPS_PROXY=http://corp:3128"},
		},
		{
			name:        "cargo CARGO_HTTP_PROXY",
			manager:     Cargo(),
			env:         []string{"CARGO_HTTP_PROXY=http://own:1"},
			wantSources: []string{"CARGO_HTTP_PROXY"},
		},
		{
			name:        "cargo proxy in $CARGO_HOME/config.toml",
			manager:     Cargo(),
			env:         []string{"CARGO_HOME=$ROOT/cargo"},
			files:       map[string]string{"cargo/config.toml": "[http]\nproxy = \"http://own:1\"\n"},
			wantSources: []string{"$ROOT/cargo/config.toml (http.proxy)"},
		},
		{
			name:        "maven http proxy in ~/.m2/settings.xml",
			manager:     Maven(),
			env:         []string{"MAVEN_OPTS=-Duser.home=$ROOT/home"},
			files:       map[string]string{"home/.m2/settings.xml": mavenSettingsXML("<proxy><id>p</id><host>own</host><port>1</port></proxy>")},
			wantSources: []string{"$ROOT/home/.m2/settings.xml (proxy p)"},
		},
		{
			name:    "maven https proxy in ~/.m2/settings.xml bypasses the job-level proxy",
			manager: Maven(),
			env:     []string{"MAVEN_OPTS=-Duser.home=$ROOT/home"},
			files:   map[string]string{"home/.m2/settings.xml": mavenSettingsXML("<proxy><id>p</id><protocol>https</protocol><host>own</host><port>1</port></proxy>")},
		},
		{
			name:        "maven https proxy with nonProxyHosts in ~/.m2/settings.xml leaves the listed hosts to the job-level proxy",
			manager:     Maven(),
			env:         []string{"MAVEN_OPTS=-Duser.home=$ROOT/home"},
			files:       map[string]string{"home/.m2/settings.xml": mavenSettingsXML("<proxy><id>p</id><protocol>https</protocol><host>own</host><port>1</port><nonProxyHosts>nexus.internal</nonProxyHosts></proxy>")},
			wantSources: []string{"$ROOT/home/.m2/settings.xml (proxy p)"},
		},
		{
			name:    "maven names the global proxy that takes the hosts a user proxy skips",
			manager: Maven(),
			env:     []string{"MAVEN_OPTS=-Duser.home=$ROOT/home", "MAVEN_ARGS=-gs $ROOT/conf/settings.xml"},
			files: map[string]string{
				"home/.m2/settings.xml": mavenSettingsXML("<proxy><id>u</id><protocol>https</protocol><host>own</host><port>1</port><nonProxyHosts>repo.maven.apache.org</nonProxyHosts></proxy>"),
				"conf/settings.xml":     mavenSettingsXML("<proxy><id>corp</id><host>corp</host><port>3128</port></proxy>"),
			},
			wantSources: []string{"$ROOT/home/.m2/settings.xml (proxy u)", "$ROOT/conf/settings.xml (proxy corp)"},
		},
		{
			name:    "maven names no fallback past one without nonProxyHosts",
			manager: Maven(),
			env:     []string{"MAVEN_OPTS=-Duser.home=$ROOT/home", "MAVEN_ARGS=-gs $ROOT/conf/settings.xml"},
			files: map[string]string{
				"home/.m2/settings.xml": mavenSettingsXML("<proxy><id>u</id><protocol>https</protocol><host>own</host><port>1</port><nonProxyHosts>repo.maven.apache.org</nonProxyHosts></proxy>"),
				"conf/settings.xml": mavenSettingsXML(
					"<proxy><id>s</id><protocol>https</protocol><host>corp</host><port>3128</port></proxy>",
					"<proxy><id>p</id><host>plain</host><port>3128</port></proxy>",
				),
			},
			wantSources: []string{"$ROOT/home/.m2/settings.xml (proxy u)", "$ROOT/conf/settings.xml (proxy s)"},
		},
		{
			name:        "maven https proxy in the global settings",
			manager:     Maven(),
			env:         []string{"MAVEN_OPTS=-Duser.home=$ROOT/home", "MAVEN_ARGS=-gs $ROOT/conf/settings.xml"},
			files:       map[string]string{"conf/settings.xml": mavenSettingsXML("<proxy><id>g</id><protocol>https</protocol><host>own</host><port>1</port></proxy>")},
			wantSources: []string{"$ROOT/conf/settings.xml (proxy g)"},
		},
		{
			name:    "maven proxy equal to HTTPS_PROXY matches the default",
			manager: Maven(),
			env:     []string{"MAVEN_OPTS=-Duser.home=$ROOT/home", "HTTPS_PROXY=http://corp:3128"},
			files:   map[string]string{"home/.m2/settings.xml": mavenSettingsXML("<proxy><id>p</id><host>corp</host><port>3128</port></proxy>")},
		},
		{
			name:    "maven https and http proxies equal to HTTPS_PROXY match the default, as the http one is never reached",
			manager: Maven(),
			env:     []string{"MAVEN_OPTS=-Duser.home=$ROOT/home", "MAVEN_ARGS=-gs $ROOT/conf/settings.xml", "HTTPS_PROXY=http://corp:3128"},
			files: map[string]string{"conf/settings.xml": mavenSettingsXML(
				"<proxy><id>s</id><protocol>https</protocol><host>corp</host><port>3128</port></proxy>",
				"<proxy><id>p</id><host>corp</host><port>3128</port></proxy>",
			)},
		},
		{
			name:        "maven proxy equal to HTTPS_PROXY still skips its nonProxyHosts",
			manager:     Maven(),
			env:         []string{"MAVEN_OPTS=-Duser.home=$ROOT/home", "HTTPS_PROXY=http://corp:3128"},
			files:       map[string]string{"home/.m2/settings.xml": mavenSettingsXML("<proxy><id>p</id><host>corp</host><port>3128</port><nonProxyHosts>nexus.internal</nonProxyHosts></proxy>")},
			wantSources: []string{"$ROOT/home/.m2/settings.xml (proxy p)"},
		},
		{name: "manager without its own settings", manager: Uv(), env: []string{"HTTPS_PROXY=http://corp:3128"}},
	}
	if runtime.GOOS != "windows" {
		tests = append(tests, struct {
			name        string
			manager     PackageManager
			env         []string
			files       map[string]string
			wantSources []string
		}{
			name:        "pip proxy in pip.conf",
			manager:     Pip(),
			files:       map[string]string{"home/.config/pip/pip.conf": "[global]\nproxy = http://own:1\n"},
			wantSources: []string{"$ROOT/home/.config/pip/pip.conf (global.proxy)"},
		}, struct {
			name        string
			manager     PackageManager
			env         []string
			files       map[string]string
			wantSources []string
		}{
			name:        "pip proxy in pip.conf's install section",
			manager:     Pip(),
			files:       map[string]string{"home/.config/pip/pip.conf": "[global]\nproxy = http://other:1\n[install]\nproxy = http://own:1\n"},
			wantSources: []string{"$ROOT/home/.config/pip/pip.conf (install.proxy)"},
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, environ := jobConfigRoot(t, tt.env, tt.files)

			opts, sources, err := JobUpstreamProxyOptions(tt.manager, environ, filepath.Join(root, "proj"))
			require.NoError(t, err)

			var want []string
			for _, s := range tt.wantSources {
				want = append(want, filepath.FromSlash(expandRoot(s, root)))
			}
			for i := range sources {
				sources[i] = filepath.FromSlash(sources[i])
			}
			assert.Equal(t, want, sources)
			assert.Equal(t, len(want) > 0, len(opts) > 0, "options returned")
		})
	}
}

func TestYarnJobFallbackProxySkipsNoProxy(t *testing.T) {
	t.Parallel()
	root, environ := jobConfigRoot(t, []string{"NO_PROXY=nexus.internal"}, map[string]string{"home/.yarnrc.yml": "httpsProxy: http://own:1\n"})

	upstream, found, err := yarnManager{}.resolveJobFallbackProxy(environ, filepath.Join(root, "proj"))
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "http://own:1", upstream.URL)
	assert.Equal(t, "nexus.internal", upstream.NoProxy)
}

func TestJobUpstreamProxyOptionsFailsOnMalformedConfig(t *testing.T) {
	t.Parallel()
	root, environ := jobConfigRoot(t, []string{"CARGO_HOME=$ROOT/cargo"}, map[string]string{"cargo/config.toml": "[http\n"})

	_, _, err := JobUpstreamProxyOptions(Cargo(), environ, filepath.Join(root, "proj"))
	assert.ErrorContains(t, err, "cargo proxy settings")
}

func TestJobUpstreamProxyOptionsRejectsBadURLWithoutLeakingIt(t *testing.T) {
	t.Parallel()
	_, environ := jobConfigRoot(t, []string{"PIP_PROXY=ftp://user:hunter2@own:1"}, nil)

	_, _, err := JobUpstreamProxyOptions(Pip(), environ, t.TempDir())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "hunter2")
}

func TestJobUpstreamProxyOptionsRouteAListenersTraffic(t *testing.T) {
	t.Parallel()
	corporate := &refusingProxy{}
	server := httptest.NewServer(corporate)
	t.Cleanup(server.Close)
	_, environ := jobConfigRoot(t, []string{"PIP_PROXY=" + server.URL}, nil)

	opts, _, err := JobUpstreamProxyOptions(Pip(), environ, t.TempDir())
	require.NoError(t, err)
	p, err := proxy.New(proxy.DefaultMatchers(), allowChecker{}, "group/proj")
	require.NoError(t, err)
	require.NoError(t, p.Start())
	t.Cleanup(p.Stop)
	addr, err := p.Listen(opts...)
	require.NoError(t, err)

	listenerURL, err := url.Parse("http://" + addr)
	require.NoError(t, err)
	client := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(listenerURL),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // the test only checks where the proxy sends the request
	}}
	// The corporate proxy refuses the tunnel, so the request fails; only its
	// destination matters.
	if resp, err := client.Get("https://pypi.org/simple/six/"); err == nil {
		resp.Body.Close()
	}

	assert.Equal(t, []string{"pypi.org:443"}, corporate.Targets())
}

// jobConfigRoot writes files under a temp root and returns it with an
// environment whose HOME, PREFIX and XDG directories are inside it, so the
// developer's own config never leaks in. $ROOT in env and paths is the root.
func jobConfigRoot(t *testing.T, env []string, files map[string]string) (string, []string) {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "proj"), 0o755))
	environ := []string{
		"HOME=" + filepath.Join(root, "home"),
		"PREFIX=" + filepath.Join(root, "prefix"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "home", ".config"),
		"XDG_CONFIG_DIRS=" + filepath.Join(root, "etc"),
	}
	for _, e := range env {
		environ = append(environ, expandRoot(e, root))
	}
	return root, environ
}

func expandRoot(s, root string) string {
	return os.Expand(s, func(k string) string {
		if k == "ROOT" {
			return root
		}
		return "$" + k
	})
}
