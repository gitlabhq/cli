//go:build !integration

package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
)

// Not parallel: it clears PATH and the JVM option variables.
func TestJVMTrustEnvRoutesMavenAndGradle(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, k := range []string{"MAVEN_ARGS", "MAVEN_OPTS", "GRADLE_OPTS", "JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS"} {
		t.Setenv(k, "")
	}
	gradleHome := t.TempDir()
	t.Setenv("GRADLE_USER_HOME", gradleHome)
	dir := t.TempDir()
	caPath := filepath.Join(dir, "proxy-ca.pem")
	require.NoError(t, os.WriteFile(caPath, testCAPEM(t), 0o644))

	env, err := JVMTrustEnv(dir, "http://127.0.0.1:9999", nil, caPath, func(string, ...any) {})
	require.NoError(t, err)
	m := envMap(t, env)

	// Exactly one -gs: Maven takes the first, so a second would be ignored.
	args := strings.Fields(m["MAVEN_ARGS"])
	require.Equal(t, []string{"-gs", filepath.Join(dir, "maven-ca.pem.settings.xml")}, args)
	settings, err := os.ReadFile(args[1])
	require.NoError(t, err)
	assert.Contains(t, string(settings), "<host>127.0.0.1</host>")
	assert.Contains(t, m["MAVEN_OPTS"], "javax.net.ssl.trustStore=")

	assert.Contains(t, m["GRADLE_OPTS"], "-Dhttps.proxyHost=127.0.0.1")
	assert.Contains(t, m["GRADLE_OPTS"], "javax.net.ssl.trustStore=")
	// JAVA_TOOL_OPTIONS would apply to every JVM in the job, not just Gradle.
	assert.NotContains(t, m, "JAVA_TOOL_OPTIONS")
	assert.NotContains(t, m, "JDK_JAVA_OPTIONS")

	// gradle.properties outranks GRADLE_OPTS, so an init script pins routing.
	scripts, err := filepath.Glob(filepath.Join(gradleHome, "init.d", "*.gradle"))
	require.NoError(t, err)
	require.Len(t, scripts, 1)
	script, err := os.ReadFile(scripts[0])
	require.NoError(t, err)
	assert.Contains(t, string(script), "System.getenv('"+StateDirEnv+"') == '"+dir+"'")
	assert.Contains(t, string(script), "System.setProperty('https.proxyPort', '9999')")

	RemoveGradleInitScript(dir, func(f string, a ...any) { t.Errorf(f, a...) })
	assert.NoDirExists(t, filepath.Join(gradleHome, "init.d"), "stop leaves no init.d it created")
}

// Not parallel: it clears PATH and the JVM option variables.
func TestJVMTrustEnvPointsMavenAtItsListener(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GRADLE_USER_HOME", t.TempDir())
	for _, k := range []string{"MAVEN_ARGS", "GRADLE_OPTS"} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	caPath := filepath.Join(dir, "proxy-ca.pem")
	require.NoError(t, os.WriteFile(caPath, testCAPEM(t), 0o644))

	env, err := JVMTrustEnv(dir, "http://127.0.0.1:9999", map[string]string{mavenGroup: "http://127.0.0.1:2222"}, caPath, func(string, ...any) {})
	require.NoError(t, err)
	m := envMap(t, env)

	settings, err := os.ReadFile(strings.Fields(m["MAVEN_ARGS"])[1])
	require.NoError(t, err)
	assert.Contains(t, string(settings), "<port>2222</port>")
	assert.NotContains(t, string(settings), "9999")
	assert.Contains(t, m["GRADLE_OPTS"], "-Dhttps.proxyPort=9999", "Gradle stays on the default listener")
}

// Not parallel: it sets GRADLE_USER_HOME.
func TestRemoveGradleInitScriptKeepsTheUsersInitScripts(t *testing.T) {
	gradleHome := t.TempDir()
	t.Setenv("GRADLE_USER_HOME", gradleHome)
	userScript := filepath.Join(gradleHome, "init.d", "user.gradle")
	require.NoError(t, os.MkdirAll(filepath.Dir(userScript), 0o755))
	require.NoError(t, os.WriteFile(userScript, nil, 0o644))
	dir := t.TempDir()
	require.NoError(t, writeGradleInitScript(dir, "http://127.0.0.1:9999", func(f string, a ...any) { t.Errorf(f, a...) }))

	RemoveGradleInitScript(dir, func(f string, a ...any) { t.Errorf(f, a...) })
	scripts, err := filepath.Glob(filepath.Join(gradleHome, "init.d", "*"))
	require.NoError(t, err)
	assert.Equal(t, []string{userScript}, scripts)
}

// Not parallel: it sets GRADLE_USER_HOME. A cached user home would gain a
// script per job, but a running job's script must stay, whether or not its
// state dir is visible, and only glab's names go.
func TestWriteGradleInitScriptRemovesOnlyStaleScripts(t *testing.T) {
	gradleHome := t.TempDir()
	t.Setenv("GRADLE_USER_HOME", gradleHome)
	initDir := filepath.Join(gradleHome, "init.d")
	require.NoError(t, os.MkdirAll(initDir, 0o755))
	stale := time.Now().Add(-gradleInitScriptStaleAfter - time.Minute)
	writeScript := func(name, stateDir string, modTime time.Time) string {
		script, ok := pm.GradleJobInitScript("http://127.0.0.1:9999", StateDirEnv, stateDir)
		require.True(t, ok)
		path := filepath.Join(initDir, name)
		require.NoError(t, os.WriteFile(path, script, 0o644))
		require.NoError(t, os.Chtimes(path, modTime, modTime))
		return path
	}
	// A shell executor keeps a finished job's state dir.
	finished := writeScript("glab-df-proxy-finished.gradle", t.TempDir(), stale)
	// A container that shares the user home can't see a running job's state dir.
	running := writeScript("glab-df-proxy-running.gradle", filepath.Join(t.TempDir(), "elsewhere"), time.Now().Add(-gradleInitScriptHeartbeat))
	notGlab := writeScript("other.gradle", t.TempDir(), stale)

	require.NoError(t, writeGradleInitScript(t.TempDir(), "http://127.0.0.1:9999", func(f string, a ...any) { t.Errorf(f, a...) }))

	assert.NoFileExists(t, finished)
	assert.FileExists(t, running)
	assert.FileExists(t, notGlab)
}

// Not parallel: it sets GRADLE_USER_HOME. Two jobs that pin state dirs with
// the same base name must not share a script, which either could overwrite
// or remove.
func TestWriteGradleInitScriptNamesEachStateDirApart(t *testing.T) {
	gradleHome := t.TempDir()
	t.Setenv("GRADLE_USER_HOME", gradleHome)
	logf := func(f string, a ...any) { t.Errorf(f, a...) }
	a := filepath.Join(t.TempDir(), ".df-proxy")
	b := filepath.Join(t.TempDir(), ".df-proxy")
	for _, dir := range []string{a, b} {
		require.NoError(t, os.Mkdir(dir, 0o755))
		require.NoError(t, writeGradleInitScript(dir, "http://127.0.0.1:9999", logf))
	}

	RemoveGradleInitScript(a, logf)
	scripts, err := filepath.Glob(filepath.Join(gradleHome, "init.d", "*.gradle"))
	require.NoError(t, err)
	require.Len(t, scripts, 1)
	script, err := os.ReadFile(scripts[0])
	require.NoError(t, err)
	assert.Contains(t, string(script), "== '"+b+"'", "stopping one job leaves the other's script")
}

// Not parallel: it sets GRADLE_USER_HOME. The daemon's refresh keeps a long
// job's script from looking stale to another run's start.
func TestRefreshGradleInitScriptKeepsItFromLookingStale(t *testing.T) {
	gradleHome := t.TempDir()
	t.Setenv("GRADLE_USER_HOME", gradleHome)
	logf := func(f string, a ...any) { t.Errorf(f, a...) }
	dir := t.TempDir()
	require.NoError(t, writeGradleInitScript(dir, "http://127.0.0.1:9999", logf))
	path, err := os.ReadFile(filepath.Join(dir, gradleInitScriptFile))
	require.NoError(t, err)
	started := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(string(path), started, started))

	now := time.Now()
	refreshGradleInitScript(dir, now, time.Time{}, logf)
	removeStaleGradleInitScripts(filepath.Join(gradleHome, "init.d"), now, logf)
	assert.FileExists(t, string(path))

	refreshGradleInitScript(t.TempDir(), now, time.Time{}, logf) // a run without a script logs nothing
}

// Not parallel: it sets GRADLE_USER_HOME. A running job's daemon keeps its
// script fresh until the job's timeout. On a shell executor the daemon
// outlives its job, so after the timeout it stops refreshing and its script
// goes stale.
func TestRefreshGradleInitScriptStopsAtTheJobTimeout(t *testing.T) {
	for _, c := range []struct {
		jobTimeout string
		kept       bool
	}{
		{jobTimeout: "7200", kept: true},
		{jobTimeout: "1800", kept: false},
	} {
		gradleHome := t.TempDir()
		t.Setenv("GRADLE_USER_HOME", gradleHome)
		logf := func(f string, a ...any) { t.Errorf(f, a...) }
		dir := t.TempDir()
		require.NoError(t, writeGradleInitScript(dir, "http://127.0.0.1:9999", logf))
		path, err := os.ReadFile(filepath.Join(dir, gradleInitScriptFile))
		require.NoError(t, err)
		started := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(string(path), started, started))

		until, err := gradleInitScriptRefreshDeadline(c.jobTimeout, started)
		require.NoError(t, err)
		now := time.Now()
		refreshGradleInitScript(dir, now, until, logf)
		removeStaleGradleInitScripts(filepath.Join(gradleHome, "init.d"), now, logf)
		if c.kept {
			assert.FileExists(t, string(path), "CI_JOB_TIMEOUT=%s, an hour in", c.jobTimeout)
		} else {
			assert.NoFileExists(t, string(path), "CI_JOB_TIMEOUT=%s, an hour in", c.jobTimeout)
		}
	}
}

func TestGradleInitScriptRefreshDeadline(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	until, err := gradleInitScriptRefreshDeadline("3600", start)
	require.NoError(t, err)
	assert.Equal(t, start.Add(time.Hour), until)

	until, err = gradleInitScriptRefreshDeadline("", start)
	require.NoError(t, err, "outside CI there is no CI_JOB_TIMEOUT")
	assert.True(t, until.IsZero())

	for _, jobTimeout := range []string{"0", "-60", "1h", "99999999999"} {
		until, err := gradleInitScriptRefreshDeadline(jobTimeout, start)
		require.ErrorContains(t, err, fmt.Sprintf("CI_JOB_TIMEOUT=%q", jobTimeout))
		assert.True(t, until.IsZero(), "CI_JOB_TIMEOUT=%q", jobTimeout)
	}
}

// Not parallel: it sets GRADLE_USER_HOME.
func TestJVMTrustEnvReportsAnEcosystemItCannotCover(t *testing.T) {
	t.Setenv("GRADLE_USER_HOME", t.TempDir())
	dir := t.TempDir()
	caPath := filepath.Join(dir, "proxy-ca.pem")
	require.NoError(t, os.WriteFile(caPath, testCAPEM(t), 0o644))
	// A directory where Maven's CA copy goes makes that write fail.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "maven-ca.pem"), 0o755))

	env, err := JVMTrustEnv(dir, "http://127.0.0.1:9999", nil, caPath, func(string, ...any) {})
	require.ErrorContains(t, err, "maven")
	m := envMap(t, env)
	assert.NotContains(t, m, "MAVEN_ARGS")
	assert.NotEmpty(t, m["GRADLE_OPTS"], "gradle is still covered")
}

// Not parallel: it sets GRADLE_USER_HOME.
func TestJVMTrustEnvReportsAGradleInitScriptItCannotWrite(t *testing.T) {
	gradleHome := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(gradleHome, nil, 0o644))
	t.Setenv("GRADLE_USER_HOME", gradleHome)
	dir := t.TempDir()
	caPath := filepath.Join(dir, "proxy-ca.pem")
	require.NoError(t, os.WriteFile(caPath, testCAPEM(t), 0o644))

	env, err := JVMTrustEnv(dir, "http://127.0.0.1:9999", nil, caPath, func(string, ...any) {})
	require.ErrorContains(t, err, "gradle: proxy settings in gradle.properties can route around the proxy")
	assert.NotEmpty(t, envMap(t, env)["GRADLE_OPTS"], "GRADLE_OPTS still routes gradle")
}
