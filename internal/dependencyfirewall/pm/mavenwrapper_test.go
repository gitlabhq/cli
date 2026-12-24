//go:build !integration

package pm

import (
	"archive/zip"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mavenDistURL = "https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.9.9/apache-maven-3.9.9-bin.zip"

// The directories maven-wrapper.jar 3.3.2 and Takari's maven-wrapper.jar 0.5.6
// compute for mavenDistURL.
var (
	mavenJarDist    = filepath.Join("apache-maven-3.9.9-bin", "33b4b2b4")
	mavenTakariDist = filepath.Join("apache-maven-3.9.9-bin", "4nf9hui3q3djbarqar9g711ggc")
)

// mavenScriptDistDir returns the directory, relative to wrapper/dists, that the
// script-only wrapper on this OS, mvnw or mvnw.cmd, uses for distURL.
func mavenScriptDistDir(t *testing.T, distURL string) string {
	t.Helper()
	dirs := mavenWrapperDistDirs(distURL, "")
	if runtime.GOOS == "windows" {
		return dirs[1].path
	}
	return dirs[0].path
}

// writeJarWrapperScript writes the mvnw and mvnw.cmd of a jar-based wrapper,
// which start Maven through MavenWrapperMain.
func writeJarWrapperScript(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"mvnw", "mvnw.cmd"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nWRAPPER_LAUNCHER=org.apache.maven.wrapper.MavenWrapperMain\n"), 0o755))
	}
}

// writeWrapperJar writes dir's maven-wrapper.jar with the Maven metadata of
// group, the groupId the jar was published under.
func writeWrapperJar(t *testing.T, dir, group string) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, ".mvn", "wrapper", "maven-wrapper.jar"))
	require.NoError(t, err)
	w := zip.NewWriter(f)
	_, err = w.Create("META-INF/maven/" + group + "/maven-wrapper/pom.properties")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
}

func TestMavenWrapperHome(t *testing.T) {
	t.Run("finds the script-only wrapper's distribution", func(t *testing.T) {
		dir, userHome := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
		install := filepath.Join(userHome, "wrapper", "dists", mavenScriptDistDir(t, mavenDistURL))
		fakeMavenInstall(t, install)

		got, err := mavenWrapperHome([]string{"MAVEN_USER_HOME=" + userHome}, dir)
		require.NoError(t, err)
		assert.Equal(t, install, got)
	})

	t.Run("finds the distribution maven-wrapper.jar unpacked", func(t *testing.T) {
		dir, userHome := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
		writeJarWrapperScript(t, dir)
		install := filepath.Join(userHome, "wrapper", "dists", mavenJarDist, "apache-maven-3.9.9")
		fakeMavenInstall(t, install)

		got, err := mavenWrapperHome([]string{"MAVEN_USER_HOME=" + userHome}, dir)
		require.NoError(t, err)
		assert.Equal(t, install, got)
	})

	t.Run("defaults to ~/.m2", func(t *testing.T) {
		dir, home := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
		install := filepath.Join(home, ".m2", "wrapper", "dists", mavenScriptDistDir(t, mavenDistURL))
		fakeMavenInstall(t, install)

		got, err := mavenWrapperHome([]string{"HOME=" + home}, dir)
		require.NoError(t, err)
		assert.Equal(t, install, got)
	})

	t.Run("follows MVNW_REPOURL", func(t *testing.T) {
		dir, userHome := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
		install := filepath.Join(userHome, "wrapper", "dists", mavenScriptDistDir(t, "https://mirror.example.com/maven2/org/apache/maven/apache-maven/3.9.9/apache-maven-3.9.9-bin.zip"))
		fakeMavenInstall(t, install)

		got, err := mavenWrapperHome([]string{"MAVEN_USER_HOME=" + userHome, "MVNW_REPOURL=https://mirror.example.com/maven2"}, dir)
		require.NoError(t, err)
		assert.Equal(t, install, got)
	})

	t.Run("ignores a copy from another URL", func(t *testing.T) {
		dir, userHome := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
		install := filepath.Join(userHome, "wrapper", "dists", mavenScriptDistDir(t, mavenDistURL))
		fakeMavenInstall(t, install)
		fakeMavenInstall(t, filepath.Join(userHome, "wrapper", "dists", "apache-maven-3.9.9", "0badc0de"))
		fakeMavenInstall(t, filepath.Join(userHome, "wrapper", "dists", "apache-maven-3.9.9-bin", "0badc0de", "apache-maven-3.9.9"))

		got, err := mavenWrapperHome([]string{"MAVEN_USER_HOME=" + userHome}, dir)
		require.NoError(t, err)
		assert.Equal(t, install, got, "the same distribution from a mirror must not hide the wrapper's own")
	})

	t.Run("fails when it isn't downloaded yet", func(t *testing.T) {
		dir := t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
		_, err := mavenWrapperHome([]string{"MAVEN_USER_HOME=" + t.TempDir()}, dir)
		require.ErrorContains(t, err, "isn't downloaded yet")
	})

	t.Run("fails without a wrapper properties file", func(t *testing.T) {
		_, err := mavenWrapperHome([]string{"MAVEN_USER_HOME=" + t.TempDir()}, t.TempDir())
		require.Error(t, err)
	})

	t.Run("uses only its own kind's download when an upgraded wrapper left another", func(t *testing.T) {
		dir, userHome := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
		script := filepath.Join(userHome, "wrapper", "dists", mavenScriptDistDir(t, mavenDistURL))
		jar := filepath.Join(userHome, "wrapper", "dists", mavenJarDist, "apache-maven-3.9.9")
		fakeMavenInstall(t, script)
		fakeMavenInstall(t, jar)
		environ := []string{"MAVEN_USER_HOME=" + userHome}

		got, err := mavenWrapperHome(environ, dir)
		require.NoError(t, err)
		assert.Equal(t, script, got, "a script-only wrapper must not read the jar-based wrapper's download")

		writeJarWrapperScript(t, dir)
		got, err = mavenWrapperHome(environ, dir)
		require.NoError(t, err)
		assert.Equal(t, jar, got, "a jar-based wrapper must not read the script-only wrapper's download")
	})

	t.Run("tells Takari's jar from maven-wrapper.jar 3.x", func(t *testing.T) {
		dir, userHome := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
		writeJarWrapperScript(t, dir)
		takari := filepath.Join(userHome, "wrapper", "dists", mavenTakariDist, "apache-maven-3.9.9")
		apache := filepath.Join(userHome, "wrapper", "dists", mavenJarDist, "apache-maven-3.9.9")
		fakeMavenInstall(t, takari)
		fakeMavenInstall(t, apache)
		environ := []string{"MAVEN_USER_HOME=" + userHome}

		_, err := mavenWrapperHome(environ, dir)
		require.ErrorContains(t, err, "more than one", "until the jar is downloaded, either jar may run")

		for group, want := range map[string]string{"io.takari": takari, "org.apache.maven.wrapper": apache} {
			writeWrapperJar(t, dir, group)
			got, err := mavenWrapperHome(environ, dir)
			require.NoError(t, err)
			assert.Equal(t, want, got, group)
		}
	})

	t.Run("reads the distribution name literally", func(t *testing.T) {
		dir, userHome := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", "https\\://example.com/apache-maven-3.9.*-bin.zip")
		fakeMavenInstall(t, filepath.Join(userHome, "wrapper", "dists", "apache-maven-3.9.9", filepath.Base(mavenScriptDistDir(t, "https://example.com/apache-maven-3.9.*-bin.zip"))))

		_, err := mavenWrapperHome([]string{"MAVEN_USER_HOME=" + userHome}, dir)
		require.ErrorContains(t, err, "isn't downloaded yet", "apache-maven-3.9.* must not match the apache-maven-3.9.9 distribution")
	})
}

// TestMavenWrapperDistDirs checks the directories against the wrappers' own
// code: the script-only mvnw's and mvnw.cmd's hash functions, Takari's
// PathAssembler 0.5.6 and maven-wrapper.jar's PathAssembler 3.3.2. The 3.9.11
// script and jar directories are also the ones those wrappers downloaded into.
func TestMavenWrapperDistDirs(t *testing.T) {
	t.Parallel()
	dist := func(name, hash string) mavenDistDir { return mavenDistDir{path: filepath.Join(name, hash)} }
	unpacked := func(name, hash string) mavenDistDir {
		return mavenDistDir{path: filepath.Join(name, hash), nested: true}
	}
	const central = "https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.9.11/apache-maven-3.9.11-bin.zip"
	for _, tc := range []struct {
		name, distURL, repoURL string
		want                   []mavenDistDir
	}{
		{"Maven Central", central, "", []mavenDistDir{
			dist("apache-maven-3.9.11", "a2d47e15"),
			dist("apache-maven-3.9.11", "d6d3cbd4012d4c1d840e93277aca316c"),
			unpacked("apache-maven-3.9.11-bin", "6mqf5t809d9geo83kj4ttckcbc"),
			unpacked("apache-maven-3.9.11-bin", "86516310"),
		}},
		{"user info, port, mixed-case host and query", "https://user:p%40ss@Mirror.Example.COM:8443/repository/maven-public/org/apache/maven/apache-maven/3.9.9/apache-maven-3.9.9-bin.zip?x=1", "", []mavenDistDir{
			dist("apache-maven-3.9.9", "c91112e7"),
			dist("apache-maven-3.9.9", "4971925c1e9687de5ab32f06a2a05ca0"),
			unpacked("apache-maven-3.9.9-bin", "29e695o7kmgvf5lcpf0qha0n50"),
			unpacked("apache-maven-3.9.9-bin", "4c792998"),
		}},
		{"escaped path", "https://repo.example.com/a%2fb/org/apache/maven/apache-maven/3.9.9/apache-maven-3.9.9-bin.zip", "", []mavenDistDir{
			dist("apache-maven-3.9.9", "ca2859a8"),
			dist("apache-maven-3.9.9", "6e04ab11faafb72fcf9f26e4b637e0b6"),
			unpacked("apache-maven-3.9.9-bin", "3e0ilh3ulfmsnsv7p6sir3fo5m"),
			unpacked("apache-maven-3.9.9-bin", "ee85bc51"),
		}},
		{"IPv6 host", "http://[::1]:8081/org/apache/maven/apache-maven/3.9.9/apache-maven-3.9.9-bin.zip", "", []mavenDistDir{
			dist("apache-maven-3.9.9", "87dc181d"),
			dist("apache-maven-3.9.9", "b58f7b42e499d0d39f140189b1131d49"),
			unpacked("apache-maven-3.9.9-bin", "5lhttk5p4pq39pu501h6oh67a9"),
			unpacked("apache-maven-3.9.9-bin", "d8beb929"),
		}},
		{"MVNW_REPOURL", central, "https://mirror.example.com/maven2", []mavenDistDir{
			dist("apache-maven-3.9.11", "db580f5e"),
			dist("apache-maven-3.9.11", "de6ced33b575380216eb69fa7cca0907"),
			unpacked("apache-maven-3.9.11-bin", "6mqf5t809d9geo83kj4ttckcbc"),
			unpacked("apache-maven-3.9.11-bin", "cf9ac7"),
		}},
		{"MVNW_REPOURL with a trailing slash, which only the jar removes", central, "https://mirror.example.com/maven2/", []mavenDistDir{
			dist("apache-maven-3.9.11", "56fa4fa1"),
			dist("apache-maven-3.9.11", "9fa59bdc2157625906cd3ff2563f0263"),
			unpacked("apache-maven-3.9.11-bin", "6mqf5t809d9geo83kj4ttckcbc"),
			unpacked("apache-maven-3.9.11-bin", "cf9ac7"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, mavenWrapperDistDirs(tc.distURL, tc.repoURL))
		})
	}
}

func TestMavenWrapperCheckVersion(t *testing.T) {
	t.Parallel()
	url := func(v string) string {
		return "https\\://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/" + v + "/apache-maven-" + v + "-bin.zip"
	}
	for _, tc := range []struct {
		name, url, wantErr string
	}{
		{"3.9", url("3.9.9"), ""},
		{"3.10", url("3.10.0"), ""},
		{"4.0", url("4.0.0-rc-3"), ""},
		{"3.8", url("3.8.8"), "apache-maven-3.8.8"},
		{"3.0", url("3.0.5"), "apache-maven-3.0.5"},
		{"2.2", url("2.2.1"), "apache-maven-2.2.1"},
		{"an unrecognized name", "https\\://example.com/maven.zip", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", tc.url)
			err := mavenWrapperCheckVersion(dir)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "Maven 3.9 or later")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("no properties file", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, mavenWrapperCheckVersion(t.TempDir()))
	})
}

func TestMvnwResolveBinary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "mvnw"), []byte("#!/bin/sh\n"), 0o755))
	writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)

	got, err := asResolver(t, Mvnw()).ResolveBinary(dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "mvnw"), got)

	writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", "https\\://x/apache-maven-3.6.3-bin.zip")
	_, err = asResolver(t, Mvnw()).ResolveBinary(dir)
	require.ErrorContains(t, err, "Maven 3.9 or later")
}

// A jar-based mvnw runs Maven from maven-wrapper.jar, which never reads
// MAVEN_ARGS but puts MAVEN_CONFIG on Maven's command line.
func TestMvnwPassesTheFirewallSettingsInMavenConfig(t *testing.T) {
	t.Setenv("MAVEN_ARGS", "-B")
	t.Setenv("MAVEN_CONFIG", "-T 4")
	t.Setenv("MAVEN_USER_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caPath, caPEM(t, selfSignedTestCA(t)), 0o600))

	m := Mvnw()
	a, ok := m.(argsManager)
	require.True(t, ok)
	a.SetArgs([]string{"-Duser.home=" + t.TempDir()})
	m.Environment("http://127.0.0.1:52999")
	env := m.CATrustEnviron(caPath)

	settings := "-s " + caPath + ".settings.xml"
	assert.Contains(t, env, "MAVEN_ARGS="+settings+" -B")
	assert.Contains(t, env, "MAVEN_CONFIG="+settings+" -T 4", "the caller's MAVEN_ARGS must stay out of MAVEN_CONFIG")
}

func TestMvnwGlobalSettingsFromWrapperDistribution(t *testing.T) {
	withSystemMavenRC(t)
	dir, userHome := t.TempDir(), t.TempDir()
	t.Setenv("MAVEN_USER_HOME", userHome)
	t.Setenv("MAVEN_SKIP_RC", "1")
	writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
	writeJarWrapperScript(t, dir)
	install := filepath.Join(userHome, "wrapper", "dists", mavenJarDist, "apache-maven-3.9.9")
	fakeMavenInstall(t, install)
	want := "<settings><mirrors><mirror><id>m</id><mirrorOf>*</mirrorOf><url>https://mirror.example/maven</url></mirror></mirrors></settings>"
	require.NoError(t, os.WriteFile(filepath.Join(install, "conf", "settings.xml"), []byte(want), 0o600))

	m := mvnwManagerOf(t)
	m.lookPath = func(string) (string, error) { t.Fatal("the wrapper must not be looked up on PATH"); return "", nil }
	got, err := m.globalSettings(dir)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))

	t.Run("falls back when not downloaded", func(t *testing.T) {
		t.Setenv("MAVEN_USER_HOME", t.TempDir())
		_, err := mvnwManagerOf(t).globalSettings(dir)
		require.ErrorContains(t, err, "isn't downloaded yet")
	})
}

func TestMvnwUpstreamProxyReadsWrapperGlobalSettings(t *testing.T) {
	dir, userHome := t.TempDir(), t.TempDir()
	writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
	install := filepath.Join(userHome, "wrapper", "dists", mavenScriptDistDir(t, mavenDistURL))
	fakeMavenInstall(t, install)
	proxy := "<proxy><id>corp</id><protocol>https</protocol><host>corp</host><port>3128</port></proxy>"
	require.NoError(t, os.WriteFile(filepath.Join(install, "conf", "settings.xml"), []byte(mavenSettingsXML(proxy)), 0o600))

	environ := []string{"HOME=" + t.TempDir(), "MAVEN_USER_HOME=" + userHome, "PATH="}
	got, ok, err := asUpstream(t, Mvnw()).resolveUpstreamProxy(t.Context(), nil, environ, dir, nil)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "http://corp:3128", got.URL)

	_, ok, err = asUpstream(t, Maven()).resolveUpstreamProxy(t.Context(), nil, environ, dir, nil)
	require.NoError(t, err)
	assert.False(t, ok, "plain maven must not read the wrapper's distribution")
}

func TestMvnwReadsSettingsFromItsLauncher(t *testing.T) {
	for _, tc := range []struct {
		name, script, active, inactive string
	}{
		{name: "jar-based", script: "WRAPPER_LAUNCHER=org.apache.maven.wrapper.MavenWrapperMain\n", active: "MAVEN_CONFIG", inactive: "MAVEN_ARGS"},
		{name: "script-only", active: "MAVEN_ARGS", inactive: "MAVEN_CONFIG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSystemMavenRC(t)
			t.Setenv("MAVEN_SKIP_RC", "1")
			t.Setenv("MVNW_REPOURL", "")
			dir, userHome := t.TempDir(), t.TempDir()
			for _, name := range []string{"mvnw", "mvnw.cmd"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+tc.script), 0o755))
			}
			writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
			dist := mavenScriptDistDir(t, mavenDistURL)
			if tc.script != "" {
				dist = filepath.Join(mavenJarDist, "apache-maven-3.9.9")
			}
			fakeMavenInstall(t, filepath.Join(userHome, "wrapper", "dists", dist))

			userPath := writeUserSettings(t, userSettingsXML)
			proxy := "<proxy><id>corp</id><protocol>https</protocol><host>corp</host><port>3128</port></proxy>"
			globalPath := writeUserSettings(t, mavenSettingsXML(proxy))
			t.Setenv(tc.active, "-s "+userPath+" -gs "+globalPath)
			missing := filepath.Join(t.TempDir(), "missing.xml")
			t.Setenv(tc.inactive, "-s "+missing+" -gs "+missing)
			t.Setenv("MAVEN_USER_HOME", userHome)
			t.Chdir(dir)

			caPath := filepath.Join(t.TempDir(), "ca.pem")
			require.NoError(t, os.WriteFile(caPath, caPEM(t, selfSignedTestCA(t)), 0o600))
			m := Mvnw()
			a, ok := m.(argsManager)
			require.True(t, ok)
			args := []string{"-Duser.home=" + t.TempDir(), "verify"}
			a.SetArgs(args)
			m.Environment("http://127.0.0.1:52999")
			m.CATrustEnviron(caPath)

			merged, err := os.ReadFile(caPath + ".settings.xml")
			require.NoError(t, err)
			assertProxyAndUserContent(t, string(merged), "52999")
			global, err := os.ReadFile(caPath + ".global-settings.xml")
			require.NoError(t, err)
			assert.Equal(t, mavenSettingsXML(proxy), string(global))

			upstream, ok, err := asUpstream(t, m).resolveUpstreamProxy(t.Context(), nil, os.Environ(), dir, args)
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, "http://corp:3128", upstream.URL)
		})
	}
}

func TestMvnwUpstreamTrustAnchorsFollowLauncher(t *testing.T) {
	for _, tc := range []struct {
		name, script, active, inactive string
	}{
		{name: "jar-based", script: "WRAPPER_LAUNCHER=org.apache.maven.wrapper.MavenWrapperMain\n", active: "MAVEN_CONFIG", inactive: "MAVEN_ARGS"},
		{name: "script-only", active: "MAVEN_ARGS", inactive: "MAVEN_CONFIG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"mvnw", "mvnw.cmd"} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+tc.script), 0o755))
			}

			activeCA := selfSignedTestCA(t)
			inactiveCA := selfSignedTestCA(t)
			activeStore := writeTrustStore(t, "", activeCA)
			inactiveStore := writeTrustStore(t, "", inactiveCA)

			m := mvnwManagerOf(t)

			env := []string{
				tc.active + "=-Djavax.net.ssl.trustStore=" + activeStore,
				tc.inactive + "=-Djavax.net.ssl.trustStore=" + inactiveStore,
			}
			certs, err := m.upstreamTrustAnchors(env, dir, nil)
			require.ErrorContains(t, err, "-Djavax.net.ssl.trustStore")
			require.Len(t, certs, 1)
			assert.True(t, certs[0].Equal(activeCA))

			inactiveOnly := []string{
				tc.inactive + "=-Djavax.net.ssl.trustStore=" + inactiveStore,
			}
			certs, err = m.upstreamTrustAnchors(inactiveOnly, dir, nil)
			require.NoError(t, err)
			assert.Empty(t, certs)
		})
	}
}

func TestMavenWrapperHomeNamesInvalidDistribution(t *testing.T) {
	dir, userHome := t.TempDir(), t.TempDir()
	writeWrapperProps(t, dir, ".mvn/wrapper/maven-wrapper.properties", mavenDistURL)
	install := filepath.Join(userHome, "wrapper", "dists", mavenScriptDistDir(t, mavenDistURL))
	fakeMavenInstall(t, install)
	require.NoError(t, os.Rename(
		filepath.Join(install, "lib", "maven-core-3.9.12.jar"),
		filepath.Join(install, "lib", "maven-core-4.0.0.jar"),
	))

	_, err := mavenWrapperHome([]string{"MAVEN_USER_HOME=" + userHome}, dir)
	require.ErrorContains(t, err, "the wrapper's Maven distribution at "+install)
	require.ErrorContains(t, err, "Maven 3.9")
	assert.NotContains(t, err.Error(), "mvn on PATH")
}

func mvnwManagerOf(t *testing.T) *mavenManager {
	t.Helper()
	m, ok := Mvnw().(mvnwManager)
	require.True(t, ok)
	return m.mavenManager
}
