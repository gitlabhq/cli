//go:build !integration

package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewClientFromConfig_WithFallbackCAFile(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "")

	newServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		srv := httptest.NewTLSServer(http.HandlerFunc(okHandler))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("a readable file is trusted", func(t *testing.T) {
		srv := newServer(t)
		caPath := filepath.Join(t.TempDir(), "ca.pem")
		writeServerCA(t, srv, caPath)

		client, err := NewClientFromConfig(serverHost(srv), newServerConfig(t, srv, nil), false, "glab-test", WithFallbackCAFile(caPath))
		require.NoError(t, err)

		assert.Equal(t, caPath, client.caFile)
		mustGet(t, client, srv.URL)
	})

	t.Run("an unreadable file leaves the system pool alone", func(t *testing.T) {
		srv := newServer(t)
		missing := filepath.Join(t.TempDir(), "missing.pem")

		client, err := NewClientFromConfig(serverHost(srv), newServerConfig(t, srv, nil), false, "glab-test", WithFallbackCAFile(missing))
		require.NoError(t, err)

		assert.Empty(t, client.caFile)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := client.HTTPClient().Do(req)
		if err == nil {
			require.NoError(t, resp.Body.Close())
		}
		require.ErrorContains(t, err, "certificate")
	})

	t.Run("a file with no certificate leaves the system pool alone", func(t *testing.T) {
		srv := newServer(t)
		notPEM := filepath.Join(t.TempDir(), "not-a-certificate.pem")
		require.NoError(t, os.WriteFile(notPEM, []byte("not a certificate"), 0o600))

		client, err := NewClientFromConfig(serverHost(srv), newServerConfig(t, srv, nil), false, "glab-test", WithFallbackCAFile(notPEM))
		require.NoError(t, err)

		assert.Empty(t, client.caFile)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := client.HTTPClient().Do(req)
		if err == nil {
			require.NoError(t, resp.Body.Close())
		}
		require.ErrorContains(t, err, "certificate")
	})

	t.Run("an empty path changes nothing", func(t *testing.T) {
		srv := newServer(t)

		client, err := NewClientFromConfig(serverHost(srv), newServerConfig(t, srv, nil), false, "glab-test", WithFallbackCAFile(""))
		require.NoError(t, err)

		assert.Empty(t, client.caFile)
	})

	t.Run("a configured ca_cert wins", func(t *testing.T) {
		srv := newServer(t)
		dir := t.TempDir()
		configured := filepath.Join(dir, "configured.pem")
		fallback := filepath.Join(dir, "fallback.pem")
		writeServerCA(t, srv, fallback)
		require.NoError(t, os.WriteFile(configured, []byte("not a certificate"), 0o600))

		client, err := NewClientFromConfig(serverHost(srv), newServerConfig(t, srv, map[string]string{"ca_cert": configured}), false, "glab-test", WithFallbackCAFile(fallback))
		require.NoError(t, err)

		assert.Equal(t, configured, client.caFile)
	})
}
