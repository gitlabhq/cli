//go:build !integration

package oauth2

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
)

func TestClientID(t *testing.T) {
	testCasesTable := []struct {
		name             string
		hostname         string
		configClientID   string
		expectedClientID string
	}{
		{
			name:             "managed",
			hostname:         glinstance.DefaultHostname,
			configClientID:   "",
			expectedClientID: glinstance.DefaultClientID,
		},
		{
			name:             "self-managed-complete",
			hostname:         "salsa.debian.org",
			configClientID:   "321",
			expectedClientID: "321",
		},
	}

	for _, testCase := range testCasesTable {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := stubConfig{
				hosts: map[string]map[string]string{
					testCase.hostname: {
						"client_id": testCase.configClientID,
					},
				},
			}
			clientID, err := oauthClientID(cfg, testCase.hostname)
			require.NoError(t, err)
			assert.Equal(t, testCase.expectedClientID, clientID)
		})
	}

	for name, configured := range map[string]string{"unset": "", "whitespace only": " \t\n "} {
		t.Run("self-managed with client_id "+name+" falls back to the built-in ID", func(t *testing.T) {
			cfg := stubConfig{
				hosts: map[string]map[string]string{
					"salsa.debian.org": {"client_id": configured},
				},
			}
			clientID, err := oauthClientID(cfg, "salsa.debian.org")
			require.NoError(t, err)
			assert.Equal(t, glinstance.DefaultClientID, clientID)
		})
	}

	t.Run("self-managed trims a configured client_id", func(t *testing.T) {
		cfg := stubConfig{
			hosts: map[string]map[string]string{
				"salsa.debian.org": {"client_id": "321\r\n"},
			},
		}
		clientID, err := oauthClientID(cfg, "salsa.debian.org")
		require.NoError(t, err)
		assert.Equal(t, "321", clientID)
	})
}

// Uses the real config package rather than stubConfig because the env
// lookup lives in fileConfig.Get, not in this package.
func TestClientID_GITLAB_CLIENT_ID_OverridesBuiltIn(t *testing.T) {
	validClientID := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("GITLAB_CLIENT_ID", validClientID)
	cfg := config.NewBlankConfig()

	clientID, err := oauthClientID(cfg, "salsa.debian.org")
	require.NoError(t, err)
	assert.Equal(t, validClientID, clientID)

	clientID, err = resolveClientID(cfg, "salsa.debian.org")
	require.NoError(t, err)
	assert.Equal(t, validClientID, clientID)
}

func TestOAuthBaseURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		subfolder   string
		expectedURL string
	}{
		{
			name:        "nested subfolder",
			subfolder:   "apps/gitlab",
			expectedURL: "https://gitlab.example.com/apps/gitlab",
		},
		{
			name:        "nested subfolder with surrounding slashes",
			subfolder:   "/apps/gitlab/",
			expectedURL: "https://gitlab.example.com/apps/gitlab",
		},
		{
			name:        "no subfolder",
			expectedURL: "https://gitlab.example.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := stubConfig{
				hosts: map[string]map[string]string{
					"gitlab.example.com": {
						"subfolder": tt.subfolder,
					},
				},
			}

			baseURL, err := oauthBaseURL(cfg, "gitlab.example.com", glinstance.DefaultProtocol)

			require.NoError(t, err)
			assert.Equal(t, tt.expectedURL, baseURL)
		})
	}
}

func TestOAuthBaseURLReturnsConfigError(t *testing.T) {
	t.Parallel()

	expectedErr := errors.New("read config")
	cfg := stubConfig{getErr: expectedErr}

	baseURL, err := oauthBaseURL(cfg, "gitlab.example.com", glinstance.DefaultProtocol)

	require.ErrorIs(t, err, expectedErr)
	assert.Empty(t, baseURL)
}

func TestResolveClientID_RejectsInvalidConfigClientID(t *testing.T) {
	tests := []struct {
		name     string
		clientID string
		wantErr  string
	}{
		{
			name:     "personal access token",
			clientID: "glpat-abcdef1234567890abcdef1234567890abcdef1234567890abcdef123456",
			wantErr:  "value is a personal access token (glpat-), not an OAuth application ID",
		},
		{
			name:     "application secret",
			clientID: "gloas-abcdef1234567890abcdef1234567890abcdef1234567890abcdef123456",
			wantErr:  "value is an OAuth application secret (gloas-), not the Application ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := stubConfig{
				hosts: map[string]map[string]string{
					"salsa.debian.org": {
						"client_id": tt.clientID,
					},
				},
			}

			clientID, err := resolveClientID(cfg, "salsa.debian.org")
			require.Error(t, err)
			assert.Empty(t, clientID)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestResolveClientID_RejectsNonHexConfigClientID(t *testing.T) {
	t.Run("configured value", func(t *testing.T) {
		cfg := stubConfig{
			hosts: map[string]map[string]string{
				"salsa.debian.org": {
					"client_id": "  custom-legacy-id  \n",
				},
			},
		}

		clientID, err := resolveClientID(cfg, "salsa.debian.org")
		require.Error(t, err)
		assert.Empty(t, clientID)
		assert.Contains(t, err.Error(), "OAuth application ID must be 64 hexadecimal characters")
	})

	t.Run("GITLAB_CLIENT_ID env var", func(t *testing.T) {
		t.Setenv("GITLAB_CLIENT_ID", "custom-legacy-id")
		cfg := config.NewBlankConfig()

		clientID, err := resolveClientID(cfg, "salsa.debian.org")
		require.Error(t, err)
		assert.Empty(t, clientID)
		assert.Contains(t, err.Error(), "OAuth application ID must be 64 hexadecimal characters")
	})
}

func TestPreflightCheckClientID(t *testing.T) {
	validClientID := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	newTokenServer := func(t *testing.T, status int, contentType, body string) *httptest.Server {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/oauth/token", r.URL.Path)
			assert.NoError(t, r.ParseForm())
			assert.Equal(t, "authorization_code", r.PostForm.Get("grant_type"))
			assert.Equal(t, validClientID, r.PostForm.Get("client_id"))
			assert.Equal(t, redirectURL, r.PostForm.Get("redirect_uri"))
			assert.False(t, hasIAMPrefix(r.PostForm.Get("code")), "the code must not route the request to IAM")

			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(server.Close)
		return server
	}

	assertRejected := func(t *testing.T, err error, host string) {
		t.Helper()
		require.ErrorIs(t, err, ErrClientIDRejected)
		assert.Contains(t, err.Error(), host)
		assert.Contains(t, err.Error(), "the application is confidential")
		assert.Contains(t, err.Error(), "glab config set client_id")
		assert.Contains(t, err.Error(), "GITLAB_CLIENT_ID")
	}

	t.Run("fails fast on 401 invalid_client", func(t *testing.T) {
		server := newTokenServer(t, http.StatusUnauthorized, "application/json", `{"error":"invalid_client","error_description":"Client authentication failed"}`)
		host := strings.TrimPrefix(server.URL, "http://")

		err := preflightCheckClientID(t.Context(), server.Client(), server.URL, validClientID, host)
		assertRejected(t, err, host)
	})

	t.Run("fails fast on 400 invalid_client", func(t *testing.T) {
		server := newTokenServer(t, http.StatusBadRequest, "application/json", `{"error":"invalid_client"}`)
		host := strings.TrimPrefix(server.URL, "http://")

		err := preflightCheckClientID(t.Context(), server.Client(), server.URL, validClientID, host)
		assertRejected(t, err, host)
	})

	t.Run("continues on 400 invalid_grant from a known client", func(t *testing.T) {
		server := newTokenServer(t, http.StatusBadRequest, "application/json", `{"error":"invalid_grant","error_description":"The provided authorization grant is invalid"}`)
		host := strings.TrimPrefix(server.URL, "http://")

		err := preflightCheckClientID(t.Context(), server.Client(), server.URL, validClientID, host)
		require.NoError(t, err)
	})

	t.Run("continues when invalid_client appears only in the description", func(t *testing.T) {
		server := newTokenServer(t, http.StatusBadRequest, "application/json", `{"error":"invalid_request","error_description":"not an invalid_client"}`)
		host := strings.TrimPrefix(server.URL, "http://")

		err := preflightCheckClientID(t.Context(), server.Client(), server.URL, validClientID, host)
		require.NoError(t, err)
	})

	t.Run("continues on a 401 proxy page", func(t *testing.T) {
		server := newTokenServer(t, http.StatusUnauthorized, "text/html", `<html><body>invalid_client</body></html>`)
		host := strings.TrimPrefix(server.URL, "http://")

		err := preflightCheckClientID(t.Context(), server.Client(), server.URL, validClientID, host)
		require.NoError(t, err)
	})

	t.Run("continues on a redirect", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/users/sign_in", http.StatusFound)
		}))
		t.Cleanup(server.Close)
		host := strings.TrimPrefix(server.URL, "http://")

		err := preflightCheckClientID(t.Context(), server.Client(), server.URL, validClientID, host)
		require.NoError(t, err)
	})

	t.Run("continues on a server error", func(t *testing.T) {
		server := newTokenServer(t, http.StatusInternalServerError, "text/plain", "boom")
		host := strings.TrimPrefix(server.URL, "http://")

		err := preflightCheckClientID(t.Context(), server.Client(), server.URL, validClientID, host)
		require.NoError(t, err)
	})
}

func hasIAMPrefix(code string) bool {
	for _, prefix := range []string{"gliamac-", "gliamat-", "gliamrt-"} {
		if strings.HasPrefix(code, prefix) {
			return true
		}
	}
	return false
}

func TestStartFlow_BuiltInClientIDRejectedByPreflight(t *testing.T) {
	var gotClientID string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			http.NotFound(w, r)
			return
		}
		gotClientID = r.PostFormValue("client_id")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "https://")
	cfg := stubConfig{hosts: map[string]map[string]string{host: {}}}

	token, err := StartFlow(t.Context(), cfg, newNonInteractiveIOStreams(), server.Client(), host)

	assert.Empty(t, token)
	assert.Equal(t, glinstance.DefaultClientID, gotClientID)
	require.ErrorIs(t, err, errBuiltInAppMissing)
	assert.ErrorContains(t, err, "set 'client_id' first")
}

func TestBuiltInRejection(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want error
	}{
		{name: "nil", err: nil, want: nil},
		{name: "client rejected", err: rejectedClientIDErr("gitlab.example.com"), want: errBuiltInAppMissing},
		{name: "device 404", err: deviceAuthErr(&oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusNotFound}}, "gitlab.example.com"), want: nil},
		{name: "device invalid_client", err: deviceAuthErr(&oauth2.RetrieveError{ErrorCode: "invalid_client"}, "gitlab.example.com"), want: errBuiltInAppMissing},
		{name: "device invalid_scope", err: &oauth2.RetrieveError{ErrorCode: "invalid_scope"}, want: errBuiltInAppScopes},
		{name: "device access_denied", err: deviceAuthErr(&oauth2.RetrieveError{ErrorCode: "access_denied"}, "gitlab.example.com"), want: nil},
		{name: "network error", err: errors.New("dial tcp: connection refused"), want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, builtInRejection(tt.err))
		})
	}
}

func TestAuthorizeWithFallback(t *testing.T) {
	const host = "gitlab.example.com"
	rejected := rejectedClientIDErr(host)

	t.Run("configured ID rejection is returned without prompting", func(t *testing.T) {
		var calls []string
		cfg := stubConfig{hosts: map[string]map[string]string{host: {}}}

		token, _, persist, err := authorizeWithFallback(t.Context(), cfg, newNonInteractiveIOStreams(), host, validTestClientID, func(clientID string) (*oauth2.Token, error) {
			calls = append(calls, clientID)
			return nil, rejected
		})

		require.ErrorIs(t, err, rejected)
		assert.Nil(t, token)
		assert.NotNil(t, persist)
		assert.Equal(t, []string{validTestClientID}, calls)
	})

	t.Run("built-in ID unrelated error is returned without prompting", func(t *testing.T) {
		calls := 0
		dialErr := errors.New("dial tcp: connection refused")
		cfg := stubConfig{hosts: map[string]map[string]string{host: {}}}

		_, _, _, err := authorizeWithFallback(t.Context(), cfg, newNonInteractiveIOStreams(), host, glinstance.DefaultClientID, func(string) (*oauth2.Token, error) {
			calls++
			return nil, dialErr
		})

		require.ErrorIs(t, err, dialErr)
		assert.Equal(t, 1, calls)
	})

	t.Run("built-in ID rejection non-interactive does not retry", func(t *testing.T) {
		calls := 0
		cfg := stubConfig{hosts: map[string]map[string]string{host: {}}}

		token, _, persist, err := authorizeWithFallback(t.Context(), cfg, newNonInteractiveIOStreams(), host, glinstance.DefaultClientID, func(string) (*oauth2.Token, error) {
			calls++
			return nil, rejected
		})

		require.ErrorIs(t, err, errBuiltInAppMissing)
		assert.Nil(t, token)
		assert.Nil(t, persist)
		assert.Equal(t, 1, calls)
	})

	t.Run("built-in ID succeeds without persisting", func(t *testing.T) {
		writes := 0
		cfg := stubConfig{hosts: map[string]map[string]string{host: {}}, writes: &writes}

		token, clientID, persist, err := authorizeWithFallback(t.Context(), cfg, newNonInteractiveIOStreams(), host, glinstance.DefaultClientID, func(string) (*oauth2.Token, error) {
			return &oauth2.Token{AccessToken: "at"}, nil
		})

		require.NoError(t, err)
		assert.Equal(t, "at", token.AccessToken)
		assert.Equal(t, glinstance.DefaultClientID, clientID)
		require.NoError(t, persist())
		assert.Zero(t, writes)
	})
}
