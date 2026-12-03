//go:build !integration

package oauth2

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.sr.ht/~timofurrer/ugh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/consoletest"
)

// newDeviceAuthServer answers /oauth/authorize_device with the given status,
// content type, and body, and records the client_id it was sent.
func newDeviceAuthServer(t *testing.T, status int, contentType, body string, gotClientID *string) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/authorize_device" {
			http.NotFound(w, r)
			return
		}
		*gotClientID = r.PostFormValue("client_id")
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestStartDeviceFlow_BuiltInClientIDRejected(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantReason  error
	}{
		{
			name:        "invalid_client",
			status:      http.StatusUnauthorized,
			contentType: "application/json",
			body:        `{"error":"invalid_client"}`,
			wantReason:  errBuiltInAppMissing,
		},
		{
			name:        "invalid_scope",
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":"invalid_scope"}`,
			wantReason:  errBuiltInAppScopes,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotClientID string
			server := newDeviceAuthServer(t, tt.status, tt.contentType, tt.body, &gotClientID)
			host := strings.TrimPrefix(server.URL, "https://")
			cfg := stubConfig{hosts: map[string]map[string]string{host: {}}}

			token, err := StartDeviceFlow(t.Context(), cfg, newNonInteractiveIOStreams(), server.Client(), host)

			assert.Empty(t, token)
			assert.Equal(t, glinstance.DefaultClientID, gotClientID)
			require.ErrorIs(t, err, tt.wantReason)
			assert.ErrorContains(t, err, "set 'client_id' first")
		})
	}
}

func TestStartDeviceFlow_ConfiguredClientIDRejectedIsNotBuiltInError(t *testing.T) {
	var gotClientID string
	server := newDeviceAuthServer(t, http.StatusUnauthorized, "application/json", `{"error":"invalid_client"}`, &gotClientID)
	host := strings.TrimPrefix(server.URL, "https://")
	cfg := stubConfig{hosts: map[string]map[string]string{host: {"client_id": validTestClientID}}}

	token, err := StartDeviceFlow(t.Context(), cfg, newNonInteractiveIOStreams(), server.Client(), host)

	assert.Empty(t, token)
	assert.Equal(t, validTestClientID, gotClientID)
	require.ErrorIs(t, err, ErrClientIDRejected)
	assert.NotErrorIs(t, err, errBuiltInAppMissing)
}

func TestStartDeviceFlow_MissingDeviceEndpointDoesNotFallBack(t *testing.T) {
	var gotClientID string
	server := newDeviceAuthServer(t, http.StatusNotFound, "text/html; charset=utf-8", "<html>Not Found</html>", &gotClientID)
	host := strings.TrimPrefix(server.URL, "https://")
	cfg := stubConfig{hosts: map[string]map[string]string{host: {}}}

	token, err := StartDeviceFlow(t.Context(), cfg, newNonInteractiveIOStreams(), server.Client(), host)

	assert.Empty(t, token)
	assert.Equal(t, glinstance.DefaultClientID, gotClientID)
	require.ErrorIs(t, err, errNoDeviceEndpoint)
	require.NotErrorIs(t, err, errBuiltInAppMissing)
	assert.NotErrorIs(t, err, ErrClientIDRejected)
}

func TestDeviceAuthErr(t *testing.T) {
	const host = "gitlab.example.com"

	tests := []struct {
		name    string
		err     error
		wantIs  error
		wantMsg string
	}{
		{
			name:    "missing device endpoint",
			err:     &oauth2.RetrieveError{Response: &http.Response{StatusCode: http.StatusNotFound}},
			wantIs:  errNoDeviceEndpoint,
			wantMsg: "it needs GitLab 17.9 or later",
		},
		{
			name:    "invalid_client",
			err:     &oauth2.RetrieveError{ErrorCode: "invalid_client"},
			wantIs:  ErrClientIDRejected,
			wantMsg: "unknown, or the application is confidential",
		},
		{
			name:    "device grant disabled",
			err:     &oauth2.RetrieveError{ErrorCode: "access_denied"},
			wantIs:  errDeviceGrantDisabled,
			wantMsg: "or you can use --web",
		},
		{
			name:    "invalid_scope keeps the oauth2 error",
			err:     &oauth2.RetrieveError{ErrorCode: "invalid_scope"},
			wantMsg: "failed to start device authorization",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := deviceAuthErr(tt.err, host)

			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			} else {
				require.ErrorIs(t, err, tt.err)
			}
			assert.ErrorContains(t, err, tt.wantMsg)
		})
	}
}

func TestStartDeviceFlow_BuiltInRejectedThenPastedClientIDRejected(t *testing.T) {
	server := newDeviceAuthServer(t, http.StatusUnauthorized, "application/json", `{"error":"invalid_client"}`, new(string))
	host := strings.TrimPrefix(server.URL, "https://")

	console := ugh.New(t)
	console.Expect(ugh.Select("How do you want to continue?")).
		Do(ugh.SelectIndex(0)) // clientIDChoicePaste
	console.Expect(ugh.Input("Paste the Application ID here:")).
		Do(ugh.Type(validTestClientID))
	io, cleanup := consoletest.IOStreamsWithConsole(t, console)
	t.Cleanup(cleanup)

	writes := 0
	cfg := stubConfig{hosts: map[string]map[string]string{host: {}}, writes: &writes}

	token, err := StartDeviceFlow(t.Context(), cfg, io, server.Client(), host)

	assert.Empty(t, token)
	require.ErrorIs(t, err, ErrClientIDRejected)
	require.ErrorContains(t, err, "the pasted Application ID is unknown")
	assert.NotContains(t, err.Error(), "GITLAB_CLIENT_ID")
	assert.Zero(t, writes)
}

func TestStartDeviceFlow_BuiltInRejectedThenPastedClientIDIsUsedAndPersisted(t *testing.T) {
	var deviceAuthClientIDs []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clientID := r.PostFormValue("client_id")
		switch r.URL.Path {
		case "/oauth/authorize_device":
			deviceAuthClientIDs = append(deviceAuthClientIDs, clientID)
			if clientID != validTestClientID {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"UC","verification_uri":"https://example.com/oauth/device","expires_in":300,"interval":1}`))
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expires_in":7200}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "https://")

	console := ugh.New(t)
	console.Expect(ugh.Select("How do you want to continue?")).
		Do(ugh.SelectIndex(0)) // clientIDChoicePaste
	console.Expect(ugh.Input("Paste the Application ID here:")).
		Do(ugh.Type(validTestClientID))
	io, cleanup := consoletest.IOStreamsWithConsole(t, console)
	t.Cleanup(cleanup)

	writes := 0
	cfg := stubConfig{hosts: map[string]map[string]string{host: {}}, writes: &writes}

	token, err := StartDeviceFlow(t.Context(), cfg, io, server.Client(), host)
	require.NoError(t, err)
	assert.Equal(t, "at", token)
	assert.Equal(t, []string{glinstance.DefaultClientID, validTestClientID}, deviceAuthClientIDs)

	persisted, err := cfg.Get(host, "client_id")
	require.NoError(t, err)
	assert.Equal(t, validTestClientID, persisted)
	assert.Equal(t, 1, writes)

	issued, err := cfg.Get(host, "oauth2_issuing_client_id")
	require.NoError(t, err)
	assert.Equal(t, validTestClientID, issued)
}

func TestStartDeviceFlow_BuiltInClientIDIsNotPersisted(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/authorize_device":
			_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"UC","verification_uri":"https://example.com/oauth/device","expires_in":300,"interval":1}`))
		case "/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"at","refresh_token":"rt","token_type":"Bearer","expires_in":7200}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "https://")

	writes := 0
	cfg := stubConfig{hosts: map[string]map[string]string{host: {}}, writes: &writes}

	token, err := StartDeviceFlow(t.Context(), cfg, newNonInteractiveIOStreams(), server.Client(), host)
	require.NoError(t, err)
	assert.Equal(t, "at", token)

	persisted, err := cfg.Get(host, "client_id")
	require.NoError(t, err)
	assert.Empty(t, persisted)
	assert.Zero(t, writes)

	issued, err := cfg.Get(host, "oauth2_issuing_client_id")
	require.NoError(t, err)
	assert.Equal(t, glinstance.DefaultClientID, issued)
}
