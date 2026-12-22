//go:build !integration

package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	bundleCompanyCA = "-----BEGIN CERTIFICATE-----\ncompany\n-----END CERTIFICATE-----\n"
	bundleProxyCA   = "-----BEGIN CERTIFICATE-----\nproxy\n-----END CERTIFICATE-----\n"
)

func bundleProject(t *testing.T, appConfigDir, config string) (string, string, string) {
	t.Helper()
	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "Gemfile"), []byte("source 'https://rubygems.org'\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(project, "company-ca.pem"), []byte(bundleCompanyCA), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(project, appConfigDir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, appConfigDir, "config"), []byte(config), 0o644))
	stateDir := t.TempDir()
	proxyCA := filepath.Join(stateDir, "proxy-ca.pem")
	require.NoError(t, os.WriteFile(proxyCA, []byte(bundleProxyCA), 0o644))
	return project, stateDir, proxyCA
}

func copiedBundleConfig(t *testing.T, env []string) (string, string) {
	t.Helper()
	appDir := envMap(t, env)["BUNDLE_APP_CONFIG"]
	require.NotEmpty(t, appDir)
	raw, err := os.ReadFile(filepath.Join(appDir, "config"))
	require.NoError(t, err)
	var caPath string
	for line := range strings.SplitSeq(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "BUNDLE_SSL_CA_CERT: "); ok {
			caPath = strings.Trim(v, `"`)
		}
	}
	require.NotEmpty(t, caPath)
	ca, err := os.ReadFile(caPath)
	require.NoError(t, err)
	return string(raw), string(ca)
}

func TestBundleAppConfigEnvPointsALocalCAAtCompanyAndProxyCAs(t *testing.T) {
	t.Parallel()
	config := "---\nBUNDLE_PATH: \"vendor/bundle\"\nBUNDLE_SSL_CA_CERT: \"company-ca.pem\"\n"
	project, stateDir, proxyCA := bundleProject(t, ".bundle", config)

	env, err := BundleAppConfigEnv(stateDir, project, proxyCA, nil, func(string, ...any) {})
	require.NoError(t, err)

	appDir := envMap(t, env)["BUNDLE_APP_CONFIG"]
	assert.True(t, strings.HasPrefix(appDir, stateDir), "the copy lives in the state dir")
	copied, caBundle := copiedBundleConfig(t, env)
	assert.Equal(t, bundleCompanyCA+bundleProxyCA, caBundle)
	assert.Contains(t, copied, `BUNDLE_PATH: "vendor/bundle"`)
	tracked, err := os.ReadFile(filepath.Join(project, ".bundle", "config"))
	require.NoError(t, err)
	assert.Equal(t, config, string(tracked))
}

func TestBundleAppConfigEnvCopiesFromACallerAppConfigDir(t *testing.T) {
	t.Parallel()
	config := "---\nBUNDLE_SSL_CA_CERT: \"company-ca.pem\"\n"
	project, stateDir, proxyCA := bundleProject(t, "custom-bundle", config)

	env, err := BundleAppConfigEnv(stateDir, project, proxyCA, []string{"BUNDLE_APP_CONFIG=custom-bundle"}, func(string, ...any) {})
	require.NoError(t, err)

	_, caBundle := copiedBundleConfig(t, env)
	assert.Equal(t, bundleCompanyCA+bundleProxyCA, caBundle)
}

func TestBundleAppConfigEnvSkipsAConfigWithoutALocalCA(t *testing.T) {
	t.Parallel()
	project, stateDir, proxyCA := bundleProject(t, ".bundle", "---\nBUNDLE_PATH: \"vendor/bundle\"\n")

	env, err := BundleAppConfigEnv(stateDir, project, proxyCA, nil, func(string, ...any) {})
	require.NoError(t, err)
	assert.Empty(t, env)
}
