//go:build !integration

package pm

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveWrapperScript(t *testing.T) {
	t.Parallel()

	t.Run("found", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "mvnw"), []byte("#!/bin/sh\n"), 0o755))
		got, err := resolveWrapperScriptOS("linux", dir, "mvnw", "mvnw.cmd")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "mvnw"), got)
	})

	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		_, err := resolveWrapperScriptOS("linux", dir, "mvnw", "mvnw.cmd")
		require.ErrorContains(t, err, "mvnw not found in "+dir)
	})

	t.Run("a directory in place of the file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, "mvnw"), 0o755))
		_, err := resolveWrapperScriptOS("linux", dir, "mvnw", "mvnw.cmd")
		require.ErrorContains(t, err, "not found")
	})

	t.Run("not executable", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "gradlew"), []byte("x"), 0o644))
		_, err := resolveWrapperScriptOS("linux", dir, "gradlew", "gradlew.bat")
		require.ErrorContains(t, err, "gradlew in "+dir+" is not executable")
	})

	t.Run("windows names", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "gradlew.bat"), []byte("x"), 0o644))
		got, err := resolveWrapperScriptOS("windows", dir, "gradlew", "gradlew.bat")
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "gradlew.bat"), got)

		_, err = resolveWrapperScriptOS("windows", dir, "mvnw", "mvnw.cmd")
		require.ErrorContains(t, err, "mvnw.cmd not found")
	})
}

func writeWrapperProps(t *testing.T, dir, rel, url string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("# wrapper\ndistributionUrl="+url+"\n"), 0o600))
}

func asResolver(t *testing.T, m PackageManager) binaryResolver {
	t.Helper()
	r, ok := m.(binaryResolver)
	require.True(t, ok)
	return r
}

func asUpstream(t *testing.T, m PackageManager) upstreamProxyResolver {
	t.Helper()
	r, ok := m.(upstreamProxyResolver)
	require.True(t, ok)
	return r
}
