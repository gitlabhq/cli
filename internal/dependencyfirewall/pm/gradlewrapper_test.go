//go:build !integration

package pm

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGradlewPropertiesFromWrapperDistribution(t *testing.T) {
	t.Parallel()
	dir, userHome := t.TempDir(), t.TempDir()
	writeWrapperProps(t, dir, "gradle/wrapper/gradle-wrapper.properties", "https\\://services.gradle.org/distributions/gradle-8.10-bin.zip")
	install := filepath.Join(userHome, "wrapper", "dists", "gradle-8.10-bin", "deqhafrv1ntovfmgh0nh3npr9", "gradle-8.10")
	require.NoError(t, os.MkdirAll(filepath.Join(install, "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(install, "gradle.properties"), []byte("systemProp.https.proxyHost=corp\nsystemProp.https.proxyPort=3128\n"), 0o600))

	environ := []string{"GRADLE_USER_HOME=" + userHome, "PATH="}
	got, ok, err := asUpstream(t, Gradlew()).resolveUpstreamProxy(t.Context(), nil, environ, dir, nil)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "http://corp:3128", got.URL)

	_, ok, err = asUpstream(t, Gradle()).resolveUpstreamProxy(t.Context(), nil, environ, dir, nil)
	require.NoError(t, err)
	assert.False(t, ok, "plain gradle must not read the wrapper's distribution")

	t.Run("ignores a copy from another URL", func(t *testing.T) {
		t.Parallel()
		mirror := filepath.Join(userHome, "wrapper", "dists", "gradle-8.10-bin", "mirrorhash", "gradle-8.10")
		require.NoError(t, os.MkdirAll(filepath.Join(mirror, "bin"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(mirror, "gradle.properties"), []byte("systemProp.https.proxyHost=mirror\nsystemProp.https.proxyPort=8080\n"), 0o600))

		got, ok, err := asUpstream(t, Gradlew()).resolveUpstreamProxy(t.Context(), nil, environ, dir, nil)
		require.NoError(t, err)
		require.True(t, ok, "the same distribution from a mirror must not hide the wrapper's own")
		assert.Equal(t, "http://corp:3128", got.URL)
	})

	t.Run("reads the distribution name literally", func(t *testing.T) {
		t.Parallel()
		dir, userHome := t.TempDir(), t.TempDir()
		writeWrapperProps(t, dir, "gradle/wrapper/gradle-wrapper.properties", "https\\://example.com/gradle-*-bin.zip")
		hash, err := gradleDistributionHash("https://example.com/gradle-*-bin.zip")
		require.NoError(t, err)
		install := filepath.Join(userHome, "wrapper", "dists", "gradle-8.10-bin", hash, "gradle-8.10")
		require.NoError(t, os.MkdirAll(filepath.Join(install, "bin"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(install, "gradle.properties"), []byte("systemProp.https.proxyHost=corp\nsystemProp.https.proxyPort=3128\n"), 0o600))

		_, ok, err := asUpstream(t, Gradlew()).resolveUpstreamProxy(t.Context(), nil, []string{"GRADLE_USER_HOME=" + userHome, "PATH="}, dir, nil)
		require.NoError(t, err)
		assert.False(t, ok, "gradle-*-bin must not match the gradle-8.10-bin distribution")
	})
}

func TestGradleDistributionHash(t *testing.T) {
	t.Parallel()
	// Gradle 8.14.3's wrapper downloaded this URL into cv11ve7ro1n3o1j4so8xd9n66.
	for name, u := range map[string]string{
		"plain URL":          "https://services.gradle.org/distributions/gradle-8.14.3-bin.zip",
		"user info left out": "https://user:secret@services.gradle.org/distributions/gradle-8.14.3-bin.zip",
	} {
		got, err := gradleDistributionHash(u)
		require.NoError(t, err)
		assert.Equal(t, "cv11ve7ro1n3o1j4so8xd9n66", got, name)
	}
}

func TestGradlewResolveBinary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gradlew"), []byte("#!/bin/sh\n"), 0o755))
	got, err := asResolver(t, Gradlew()).ResolveBinary(dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "gradlew"), got)

	_, isResolver := Gradle().(binaryResolver)
	assert.False(t, isResolver, "gradle on PATH must keep the PATH lookup")
	_, isResolver = Maven().(binaryResolver)
	assert.False(t, isResolver, "mvn on PATH must keep the PATH lookup")
}
