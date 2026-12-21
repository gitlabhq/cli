//go:build !integration

package pm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/cilog"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// gradleOpts runs Environment then CATrustEnviron and returns the resulting
// GRADLE_OPTS value (or "" if none was produced).
func gradleOpts(t *testing.T, proxyURL, caPath string) (string, bool) {
	t.Helper()
	m := Gradle()
	m.Environment(proxyURL)
	for _, e := range m.CATrustEnviron(caPath) {
		if v, ok := strings.CutPrefix(e, "GRADLE_OPTS="); ok {
			return v, true
		}
	}
	return "", false
}

// TestGradleCATrustRoutesThroughProxy pins the security-critical routing path.
// Gradle honors the JVM proxy system properties, so GRADLE_OPTS must carry the
// -Dhttp(s).proxyHost/proxyPort that route gradle through the inspection proxy
// as well as the truststore that makes it trust the proxy CA. A regression that
// dropped the proxy args would fail open, so assert the exact wiring.
func TestGradleCATrustRoutesThroughProxy(t *testing.T) {
	ca := selfSignedTestCA(t)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caPath, caPEM(t, ca), 0o600))

	opts, ok := gradleOpts(t, "http://127.0.0.1:52999", caPath)
	require.True(t, ok, "GRADLE_OPTS must be produced when the proxy resolves")

	assert.Contains(t, opts, "-Dhttp.proxyHost=127.0.0.1")
	assert.Contains(t, opts, "-Dhttp.proxyPort=52999")
	assert.Contains(t, opts, "-Dhttps.proxyHost=127.0.0.1")
	assert.Contains(t, opts, "-Dhttps.proxyPort=52999")
	assert.Contains(t, opts, "-Djavax.net.ssl.trustStore=",
		"the truststore must be trusted alongside the proxy routing")
}

// TestGradleCATrustFailsClosedWithoutProxy guards against the fail-open bug:
// if the proxy URL is missing or unparsable, CATrustEnviron must not emit a
// truststore-only GRADLE_OPTS (which would make gradle trust the proxy CA while
// connecting directly, silently bypassing the firewall). It must return nothing.
func TestGradleCATrustFailsClosedWithoutProxy(t *testing.T) {
	ca := selfSignedTestCA(t)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caPath, caPEM(t, ca), 0o600))

	// Environment never called: proxyURL is empty.
	m := Gradle()
	assert.Empty(t, m.CATrustEnviron(caPath),
		"no proxy means no GRADLE_OPTS at all, not truststore-only (fail-closed)")

	// Unparsable / hostless proxy URLs must also fail closed.
	for _, bad := range []string{"", "://nope", "http://", "not a url"} {
		_, ok := gradleOpts(t, bad, caPath)
		assert.Falsef(t, ok, "proxy %q must not yield GRADLE_OPTS", bad)
	}
}

// Gradle applies systemProp.* from gradle.properties over GRADLE_OPTS, so a
// proxy or nonProxyHosts there would send gradle around the inspection proxy.
// Only command-line -D outranks gradle.properties. An empty nonProxyHosts also
// drops the JVM's default loopback exclusion.
func TestGradlePinsProxyOnCommandLine(t *testing.T) {
	t.Parallel()
	m := Gradle()
	r, ok := m.(argsRewriter)
	require.True(t, ok, "gradle must take the caller's proxy options out")
	pinner, ok := m.(argsPinner)
	require.True(t, ok, "gradle must pin its proxy on the command line")
	assert.Equal(t, []string{"build", "-Dfoo=bar", "--info"}, r.rewriteArgs([]string{
		"-Dhttps.proxyHost=corp", "build", "-D", "http.nonProxyHosts=*.corp",
		"--system-prop=http.proxyPort=3128", "--system-prop", "https.proxyPort=3128",
		"-Dhttp.proxyHost=corp", "-Dfoo=bar", "--info",
	}, "http://127.0.0.1:52999", "/tmp/ca.pem"))
	assert.Equal(t, []string{
		"-Dhttp.proxyHost=127.0.0.1", "-Dhttp.proxyPort=52999",
		"-Dhttps.proxyHost=127.0.0.1", "-Dhttps.proxyPort=52999",
		"-Dhttp.nonProxyHosts=",
	}, pinner.pinnedArgs("http://127.0.0.1:52999"))
}

// The job init script pins what pinnedArgs pins, and only for the job whose
// variable matches, quoted so a path can't break out of the Groovy string.
func TestGradleJobInitScriptPinsProxyForItsJob(t *testing.T) {
	t.Parallel()
	script, ok := GradleJobInitScript("http://127.0.0.1:52999", "STATE", `C:\it's`)
	require.True(t, ok)
	assert.Equal(t, `// Written by glab dependency-firewall job-proxy start. job-proxy stop removes it.
if (System.getenv('STATE') == 'C:\\it\'s') {
    System.setProperty('http.proxyHost', '127.0.0.1')
    System.setProperty('http.proxyPort', '52999')
    System.setProperty('https.proxyHost', '127.0.0.1')
    System.setProperty('https.proxyPort', '52999')
    System.setProperty('http.nonProxyHosts', '')
}
`, string(script))

	_, ok = GradleJobInitScript("http://127.0.0.1", "STATE", "/x")
	assert.False(t, ok, "a proxy URL without a port must not yield a script")
}

// job-proxy start can't see gradle's command line, but the client JVM's
// options choose the user home too. Each row is what Gradle 9.9.1 does.
func TestGradleInitDirFollowsTheClientJVMOptions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{name: "GRADLE_USER_HOME", env: []string{"GRADLE_USER_HOME=/env"}, want: "/env"},
		{name: "GRADLE_OPTS wins over GRADLE_USER_HOME", env: []string{"GRADLE_USER_HOME=/env", "GRADLE_OPTS=-Xmx1g -Dgradle.user.home=/opts"}, want: "/opts"},
		{name: "JAVA_OPTS wins over GRADLE_USER_HOME", env: []string{"GRADLE_USER_HOME=/env", "JAVA_OPTS=-Dgradle.user.home=/java"}, want: "/java"},
		{name: "GRADLE_OPTS comes after JAVA_OPTS", env: []string{"JAVA_OPTS=-Dgradle.user.home=/java", "GRADLE_OPTS=-Dgradle.user.home=/opts"}, want: "/opts"},
		{name: "_JAVA_OPTIONS comes last", env: []string{"GRADLE_OPTS=-Dgradle.user.home=/opts", "_JAVA_OPTIONS=-Dgradle.user.home=/underscore"}, want: "/underscore"},
		{name: "user.home moves the default", env: []string{"GRADLE_OPTS=-Duser.home=/uh"}, want: "/uh/.gradle"},
		{name: "an empty gradle.user.home is the working directory", env: []string{"GRADLE_USER_HOME=/env", "GRADLE_OPTS=-Dgradle.user.home="}, want: dir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, filepath.Join(filepath.FromSlash(tt.want), "init.d"), GradleInitDir(tt.env, dir))
		})
	}
}

func TestRunGradleLogsTheCommandTheUserRan(t *testing.T) {
	t.Setenv("GITLAB_CI", "") // honor fake mode even when the suite runs in CI
	t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
	isolateUserConfig(t, t.TempDir())
	clearProxyEnv(t)
	dir := t.TempDir()
	exec := &recordingExecutor{}

	ios, _, _, _ := cmdtest.TestIOStreams()
	err := Run(t.Context(), Gradle(), RunOptions{
		IO:        ios,
		Executor:  exec,
		BaseDir:   dir,
		ProjectID: "group/proj",
		Args:      []string{"build", "-Dhttp.nonProxyHosts=*.corp", "--info"},
	})

	require.NoError(t, err)
	require.Len(t, exec.args, 7)
	assert.Equal(t, "-Dhttp.proxyHost=127.0.0.1", exec.args[0])
	assert.Equal(t, "-Dhttp.nonProxyHosts=", exec.args[4])
	assert.Equal(t, []string{"build", "--info"}, exec.args[5:])
	log, err := cilog.Load(dir)
	require.NoError(t, err)
	assert.Equal(t, "gradle build --info", log.Session.Command)
}
