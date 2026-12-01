//go:build !integration

package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/config"
)

func TestNewClientFromConfig_WithSameHostRedirectsOnly(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "")

	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-other":
			http.Redirect(w, r, other.URL+"/landed", http.StatusTemporaryRedirect)
		case "/to-same":
			http.Redirect(w, r, "/landed", http.StatusTemporaryRedirect)
		case "/to-same-as-get":
			http.Redirect(w, r, "/landed", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(origin.Close)

	host := strings.TrimPrefix(origin.URL, "http://")
	cfg := config.NewBlankConfig()
	require.NoError(t, cfg.Set(host, "api_protocol", "http"))

	post := func(t *testing.T, client *Client, path string) (*url.URL, error) {
		t.Helper()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, origin.URL+path, strings.NewReader(`{}`))
		require.NoError(t, err)
		req.Header.Set("Job-Token", "secret")
		resp, err := client.HTTPClient().Do(req)
		if err != nil {
			return nil, err
		}
		require.NoError(t, resp.Body.Close())
		return resp.Request.URL, nil
	}

	newClient := func(t *testing.T, opts ...FromConfigOption) *Client {
		t.Helper()

		client, err := NewClientFromConfig(host, cfg, false, "glab-test", append(opts, WithoutAuthentication())...)
		require.NoError(t, err)
		return client
	}

	t.Run("refuses a redirect to another host", func(t *testing.T) {
		otherHits.Store(0)
		client := newClient(t, WithSameHostRedirectsOnly())

		_, err := post(t, client, "/to-other")

		require.ErrorContains(t, err, "refusing to follow the 307 redirect from "+origin.URL+"/to-other to "+other.URL+"/landed")
		assert.Zero(t, otherHits.Load())
	})

	t.Run("follows a redirect to the same host", func(t *testing.T) {
		client := newClient(t, WithSameHostRedirectsOnly())

		landed, err := post(t, client, "/to-same")

		require.NoError(t, err)
		assert.Equal(t, "/landed", landed.Path)
	})

	t.Run("keeps refusing a redirect that changes the method", func(t *testing.T) {
		client := newClient(t, WithSameHostRedirectsOnly())

		_, err := post(t, client, "/to-same-as-get")

		require.ErrorContains(t, err, "would resend this POST request as a GET without its body")
	})

	t.Run("keeps the limit of ten redirects", func(t *testing.T) {
		client := newClient(t, WithSameHostRedirectsOnly())

		_, err := post(t, client, "/loop")

		require.ErrorContains(t, err, "stopped after 10 redirects")
	})

	t.Run("leaves the default policy alone without the option", func(t *testing.T) {
		otherHits.Store(0)
		client := newClient(t)

		landed, err := post(t, client, "/to-other")

		require.NoError(t, err)
		assert.Equal(t, other.URL+"/landed", landed.String())
		assert.EqualValues(t, 1, otherHits.Load())
	})
}

func TestSafeRetryPolicy_DoesNotRetryRefusedRedirect(t *testing.T) {
	retry, err := safeRetryPolicy(t.Context(), nil, &url.Error{Op: "Post", URL: "http://a.example", Err: errCrossHostRedirect})

	assert.False(t, retry)
	require.ErrorIs(t, err, errCrossHostRedirect)
}

func TestRefuseCrossHostRedirect(t *testing.T) {
	tests := []struct {
		name     string
		original string
		target   string
		wantErr  string
	}{
		{name: "same host", original: "https://gitlab.example.com/a", target: "https://gitlab.example.com/b"},
		{name: "same host in another case", original: "https://gitlab.example.com/a", target: "https://GitLab.Example.com/b"},
		{name: "same host and another scheme", original: "http://gitlab.example.com:8080/a", target: "https://gitlab.example.com:8080/b"},
		{name: "another host", original: "https://gitlab.example.com/a", target: "https://evil.example.com/b", wantErr: "https://evil.example.com/b"},
		{name: "another port", original: "https://gitlab.example.com/a", target: "https://gitlab.example.com:8443/b", wantErr: "https://gitlab.example.com:8443/b"},
		{name: "a port written out", original: "https://gitlab.example.com/a", target: "https://gitlab.example.com:443/b", wantErr: "https://gitlab.example.com:443/b"},
		{name: "a subdomain", original: "https://gitlab.example.com/a", target: "https://evil.gitlab.example.com/b", wantErr: "https://evil.gitlab.example.com/b"},
		{name: "a password in the target", original: "https://gitlab.example.com/a", target: "https://user:hunter2@evil.example.com/b", wantErr: "https://user:xxxxx@evil.example.com/b"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			original, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.original, http.NoBody)
			require.NoError(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.target, http.NoBody)
			require.NoError(t, err)
			req.Response = &http.Response{StatusCode: http.StatusTemporaryRedirect}
			var nextCalls int
			policy := refuseCrossHostRedirect(func(*http.Request, []*http.Request) error {
				nextCalls++
				return nil
			})

			err = policy(req, []*http.Request{original})

			if tc.wantErr == "" {
				require.NoError(t, err)
				assert.Equal(t, 1, nextCalls)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			assert.NotContains(t, err.Error(), "hunter2")
			assert.Zero(t, nextCalls)
		})
	}
}
