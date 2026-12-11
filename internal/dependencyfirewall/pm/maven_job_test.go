//go:build !integration

package pm

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Not parallel: it sets PATH and changes the working directory.
func TestMavenJobArgsEnvKeepsTheInstallGlobalMirror(t *testing.T) {
	withSystemMavenRC(t)
	home := filepath.Join(t.TempDir(), "maven")
	mvn := fakeMavenInstall(t, home)
	global := `<settings><mirrors><mirror><id>corp</id><mirrorOf>*</mirrorOf><url>https://nexus.corp.example/repository/maven</url></mirror></mirrors></settings>`
	require.NoError(t, os.WriteFile(filepath.Join(home, "conf", "settings.xml"), []byte(global), 0o600))
	t.Setenv("PATH", filepath.Dir(mvn))
	t.Setenv("MAVEN_ARGS", "")
	// Maven reads user.home from the passwd database, not HOME; pin it so the
	// user-proxy check can't read the running dev's real ~/.m2/settings.xml.
	t.Setenv("MAVEN_OPTS", "-Duser.home="+t.TempDir())
	t.Chdir(t.TempDir())

	path := filepath.Join(t.TempDir(), "job-settings.xml")
	env, err := MavenJobArgsEnv(path, "http://127.0.0.1:9999", func(string, ...any) {})
	require.NoError(t, err)
	assert.Equal(t, "MAVEN_ARGS=-gs "+path, env)

	settings, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(settings), "https://nexus.corp.example/repository/maven")
	assert.Contains(t, string(settings), "<host>127.0.0.1</host>")
}

// Not parallel: it sets PATH and MAVEN_ARGS.
func TestMavenJobArgsEnvWithoutMaven(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("MAVEN_ARGS", "-B")
	// Pin Maven's user.home (not HOME) so the user-proxy check ignores the dev's
	// real ~/.m2/settings.xml.
	t.Setenv("MAVEN_OPTS", "-Duser.home="+t.TempDir())

	path := filepath.Join(t.TempDir(), "job-settings.xml")
	env, err := MavenJobArgsEnv(path, "http://127.0.0.1:9999", func(string, ...any) {})
	require.NoError(t, err)
	assert.Equal(t, "MAVEN_ARGS=-gs "+path+" -B", env)
	settings, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(settings), "<host>127.0.0.1</host>")
}

func TestMavenJobArgsEnvRejectsABadProxyURL(t *testing.T) {
	t.Parallel()
	_, err := MavenJobArgsEnv(filepath.Join(t.TempDir(), "s.xml"), "not a url", func(string, ...any) {})
	assert.Error(t, err)
}

// Not parallel: it sets environment variables and changes the working directory.
func TestMavenJobArgsEnvWarnsWhenTheGlobalSettingsCantBeResolved(t *testing.T) {
	withSystemMavenRC(t)
	mvn := fakeMavenInstall(t, filepath.Join(t.TempDir(), "maven"))
	t.Setenv("PATH", filepath.Dir(mvn))
	t.Setenv("MAVEN_ARGS", "")
	t.Setenv("MAVEN_BASEDIR", "")
	// A moved maven.conf means the install's conf/settings.xml isn't the one
	// mvn reads. Pinning Maven's user.home (not HOME) keeps the user-proxy
	// check off the dev's real ~/.m2/settings.xml, which would add a warning.
	t.Setenv("MAVEN_OPTS", "-Dmaven.conf=/srv/conf -Duser.home="+t.TempDir())
	t.Chdir(t.TempDir())

	var warned []string
	warnf := func(format string, a ...any) { warned = append(warned, fmt.Sprintf(format, a...)) }
	_, err := MavenJobArgsEnv(filepath.Join(t.TempDir(), "s.xml"), "http://127.0.0.1:9999", warnf)
	require.NoError(t, err)
	require.Len(t, warned, 1)
	assert.Contains(t, warned[0], "could not resolve the maven global settings")
}

// mavenActiveCases are <proxy> <active> elements and whether Maven 3.9's
// SettingsXpp3Reader reads the proxy as active: it trims the value, gives an
// empty one the default, true, and otherwise takes Boolean.valueOf.
var mavenActiveCases = []struct {
	name   string
	elem   string
	active bool
}{
	{name: "no active element", active: true},
	{name: "empty active", elem: "<active></active>", active: true},
	{name: "self-closed active", elem: "<active/>", active: true},
	{name: "whitespace-only active", elem: "<active> \n </active>", active: true},
	{name: "active true", elem: "<active>true</active>", active: true},
	{name: "active TRUE with spaces", elem: "<active> TRUE </active>", active: true},
	{name: "active yes", elem: "<active>yes</active>"},
	{name: "active false", elem: "<active>false</active>"},
}

// Not parallel: it sets PATH and MAVEN_ARGS.
func TestMavenJobArgsEnvWarnsAboutUserSettingsProxies(t *testing.T) {
	const (
		httpsWarning = "dependency firewall: mvn sends downloads from https repositories through the <proxy> in your Maven user settings instead of the firewall\n"
		httpWarning  = "dependency firewall: mvn sends downloads from plain-HTTP repositories through the <proxy> in your Maven user settings instead of the firewall\n"
		oneWarning   = "dependency firewall: mvn sends downloads from https repositories through the <proxy> in your Maven user settings instead of the firewall, except for hosts in its nonProxyHosts\n"
		allWarning   = "dependency firewall: mvn sends downloads from https repositories through the <proxy> in your Maven user settings instead of the firewall, except for hosts that all of them list in nonProxyHosts\n"
	)
	type warnCase struct {
		name    string
		proxies string
		want    []string
	}
	cases := []warnCase{
		{
			name:    "http proxy only",
			proxies: `<proxy><id>corp</id><host>proxy.corp</host></proxy>`,
			want:    []string{httpWarning},
		},
		{
			name:    "https and http proxies",
			proxies: `<proxy><id>s</id><protocol>https</protocol><host>proxy.corp</host></proxy><proxy><id>p</id><protocol>http</protocol><host>proxy.corp</host></proxy>`,
			want:    []string{"dependency firewall: mvn sends downloads from https and plain-HTTP repositories through the <proxy> in your Maven user settings instead of the firewall\n"},
		},
		{
			name:    "https proxy with nonProxyHosts",
			proxies: `<proxy><id>corp</id><protocol>https</protocol><host>proxy.corp</host><nonProxyHosts>nexus.internal</nonProxyHosts></proxy>`,
			want:    []string{oneWarning},
		},
		{
			name:    "https proxies that each have nonProxyHosts",
			proxies: `<proxy><id>a</id><protocol>https</protocol><host>proxy.corp</host><nonProxyHosts>repo.maven.apache.org</nonProxyHosts></proxy><proxy><id>b</id><protocol>https</protocol><host>proxy.corp</host><nonProxyHosts>nexus.internal</nonProxyHosts></proxy>`,
			want:    []string{allWarning},
		},
		{
			name:    "https proxy with nonProxyHosts and an http proxy",
			proxies: `<proxy><id>s</id><protocol>https</protocol><host>proxy.corp</host><nonProxyHosts>nexus.internal</nonProxyHosts></proxy><proxy><id>p</id><host>proxy.corp</host></proxy>`,
			want:    []string{oneWarning, httpWarning},
		},
		{name: "no proxy"},
	}
	for _, a := range mavenActiveCases {
		c := warnCase{name: "https proxy, " + a.name, proxies: `<proxy><id>corp</id>` + a.elem + `<protocol>https</protocol><host>proxy.corp</host></proxy>`}
		if a.active {
			c.want = []string{httpsWarning}
		}
		cases = append(cases, c)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir()) // no mvn: skip global-settings resolution
			userSettings := filepath.Join(t.TempDir(), "settings.xml")
			require.NoError(t, os.WriteFile(userSettings, []byte(mavenSettingsXML(tc.proxies)), 0o600))
			t.Setenv("MAVEN_ARGS", "-s "+userSettings)

			var warned []string
			warnf := func(format string, a ...any) { warned = append(warned, fmt.Sprintf(format, a...)) }
			_, err := MavenJobArgsEnv(filepath.Join(t.TempDir(), "job.xml"), "http://127.0.0.1:9999", warnf)
			require.NoError(t, err)
			assert.Equal(t, tc.want, warned)
		})
	}
}

func TestMavenJobUserProxies(t *testing.T) {
	t.Parallel()
	type userCase struct {
		name                string
		proxies             string
		wantHTTPS, wantHTTP []string // proxy ids, in order
		wantAllHTTPS        bool
	}
	cases := []userCase{
		{name: "omitted protocol is http", proxies: `<proxy><id>p</id><host>h</host></proxy>`, wantHTTP: []string{"p"}},
		{name: "protocol from an environment variable", proxies: `<proxy><id>p</id><protocol>${env.PROTO}</protocol><host>h</host></proxy>`, wantHTTPS: []string{"p"}, wantAllHTTPS: true},
		{name: "no proxies"},
		{
			name:      "https proxy with nonProxyHosts",
			proxies:   `<proxy><id>p</id><protocol>https</protocol><host>h</host><nonProxyHosts>nexus.internal</nonProxyHosts></proxy>`,
			wantHTTPS: []string{"p"},
		},
		{
			name:         "a later https proxy takes the hosts an earlier one skips",
			proxies:      `<proxy><id>a</id><protocol>https</protocol><host>h</host><nonProxyHosts>nexus.internal</nonProxyHosts></proxy><proxy><id>b</id><protocol>https</protocol><host>h</host></proxy>`,
			wantHTTPS:    []string{"a", "b"},
			wantAllHTTPS: true,
		},
	}
	for _, a := range mavenActiveCases {
		c := userCase{name: "https proxy, " + a.name, proxies: `<proxy><id>p</id>` + a.elem + `<protocol>https</protocol><host>h</host></proxy>`}
		if a.active {
			c.wantHTTPS, c.wantAllHTTPS = []string{"p"}, true
		}
		cases = append(cases, c)
	}
	ids := func(ps mavenUserProxies) []string {
		var out []string
		for _, p := range ps {
			out = append(out, p.ID)
		}
		return out
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "settings.xml")
			require.NoError(t, os.WriteFile(path, []byte(mavenSettingsXML(tc.proxies)), 0o600))
			https, http := mavenJobUserProxies([]string{"MAVEN_ARGS=-s " + path, "PROTO=https"}, t.TempDir())
			assert.Equal(t, tc.wantHTTPS, ids(https), "https")
			assert.Equal(t, tc.wantHTTP, ids(http), "http")
			assert.Equal(t, tc.wantAllHTTPS, https.allHosts(), "every https host")
		})
	}
	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		https, http := mavenJobUserProxies([]string{"MAVEN_ARGS=-s " + filepath.Join(t.TempDir(), "nope.xml")}, t.TempDir())
		assert.Empty(t, https, "https")
		assert.Empty(t, http, "http")
	})
}

// Not parallel: it replaces currentUser and changes the working directory.
func TestMavenJobUserProxiesWithoutAUserHome(t *testing.T) {
	saved := currentUser
	currentUser = func() (*user.User, error) { return &user.User{}, nil }
	t.Cleanup(func() { currentUser = saved })
	// Without a user home there is no user settings file, so a relative
	// .m2/settings.xml in the working directory must not stand in for it.
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".m2"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".m2", "settings.xml"), []byte(mavenSettingsXML(`<proxy><protocol>https</protocol><host>h</host></proxy>`)), 0o600))
	t.Chdir(dir)

	https, http := mavenJobUserProxies(nil, dir)
	assert.Empty(t, https, "https")
	assert.Empty(t, http, "http")
}
