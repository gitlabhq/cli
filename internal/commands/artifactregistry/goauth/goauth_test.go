//go:build !integration

package goauth

import (
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api/artifactregistry"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

// goResponse is what the go command writes to stdin when it re-runs the
// command after a 4xx.
const goResponse = "HTTP/1.1 401 Unauthorized\nContent-Length: 0\n\n"

func newToken(t *testing.T) string {
	t.Helper()
	return tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(artifactregistry.DefaultDuration)),
	})
}

func wantOutput(host, token string) string {
	return "https://" + host + "\n\nAuthorization: Basic " + base64.StdEncoding.EncodeToString([]byte("glab:"+token)) + "\n\n"
}

func TestGoAuth_PrintsCredential(t *testing.T) {
	tests := []struct {
		name     string
		args     string
		stdin    string
		wantHost string
	}{
		{
			name:     "first call, no URL",
			args:     "--registry https://ar.example.com/acme/go/modules",
			wantHost: "ar.example.com",
		},
		{
			name:     "refresh after a 4xx, URL and response on stdin",
			args:     "--registry https://ar.example.com/acme/go/modules https://ar.example.com/acme/go/modules/example.com/m/@v/list",
			stdin:    goResponse,
			wantHost: "ar.example.com",
		},
		{
			name:     "port kept",
			args:     "--registry https://ar.example.com:8443/acme/go/modules https://ar.example.com:8443/acme/go/modules/example.com/m/@v/list",
			stdin:    goResponse,
			wantHost: "ar.example.com:8443",
		},
		{
			name:     "refresh after an HTTP/2 401",
			args:     "--registry https://ar.example.com/acme/go/modules https://ar.example.com/acme/go/modules/example.com/m/@v/list",
			stdin:    "HTTP/2.0 401 Unauthorized\nWww-Authenticate: Basic realm=\"artifact-registry\"\n\n",
			wantHost: "ar.example.com",
		},
		{
			name:     "IPv6 host with port",
			args:     "--registry https://[::1]:8443/acme/go/modules",
			wantHost: "[::1]:8443",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			token := newToken(t)
			var gotBody tokenexchangetest.WireRequest
			srv, count := tokenexchangetest.NewTokenExchangeServer(t, token, &gotBody)
			exec := tokenexchangetest.NewTestExec(t, srv, NewCmd, cmdtest.WithStdin(tc.stdin))

			out, err := exec(tc.args)
			require.NoError(t, err)

			assert.EqualValues(t, 1, count.Load())
			assert.Equal(t, int(artifactregistry.DefaultDuration.Seconds()), gotBody.ExpiresIn)
			assert.Equal(t, wantOutput(tc.wantHost, token), out.OutBuf.String())
		})
	}
}

// A URL on another host gets no token: the go command re-runs every GOAUTH
// command after any 4xx, wherever it came from.
func TestGoAuth_OtherHostPrintsNothing(t *testing.T) {
	for _, arg := range []string{
		"https://proxy.golang.org/example.com/m/@v/list",
		"https://ar.example.com:8443/acme/go/modules/example.com/m/@v/list",
	} {
		t.Run(arg, func(t *testing.T) {
			srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			})
			exec := tokenexchangetest.NewTestExec(t, srv, NewCmd)

			out, err := exec("--registry https://ar.example.com/acme/go/modules " + arg)
			require.NoError(t, err)

			assert.EqualValues(t, 0, count.Load())
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

// Only a 401 gets a new token. With GOPROXY=<registry>,direct every public
// module is a 404 from the registry, and a new token cannot change a 404, a 403
// or a 429. Printing nothing keeps the go command's cached credential.
func TestGoAuth_Non401PrintsNothing(t *testing.T) {
	for _, status := range []string{"404 Not Found", "403 Forbidden", "410 Gone", "429 Too Many Requests"} {
		t.Run(status, func(t *testing.T) {
			srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			})
			exec := tokenexchangetest.NewTestExec(t, srv, NewCmd, cmdtest.WithStdin("HTTP/1.1 "+status+"\nContent-Length: 0\n\n"))

			out, err := exec("--registry https://ar.example.com/acme/go/modules https://ar.example.com/acme/go/modules/example.com/m/@v/list")
			require.NoError(t, err)

			assert.EqualValues(t, 0, count.Load())
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

func TestGoAuth_Refusals(t *testing.T) {
	tests := []struct {
		name    string
		args    string
		wantErr string
	}{
		{name: "http registry", args: "--registry http://ar.example.com/acme/go/modules", wantErr: "must be an https URL"},
		{name: "no scheme", args: "--registry ar.example.com/acme/go/modules", wantErr: "must be a URL with a scheme and host"},
		{name: "no host", args: "--registry https:///acme/go/modules", wantErr: "must be a URL with a scheme and host"},
		{name: "missing registry", args: "", wantErr: `"registry" not set`},
		{name: "bad hostname", args: "--registry https://ar.example.com --hostname gitlab.example.com/x", wantErr: "error parsing --hostname"},
		{name: "unparsable URL argument", args: "--registry https://ar.example.com %zz", wantErr: "invalid URL argument"},
		{name: "URL argument without a response on stdin", args: "--registry https://ar.example.com https://ar.example.com/m/@v/list", wantErr: "invalid response on stdin"},
		{name: "two URL arguments", args: "--registry https://ar.example.com https://a https://b", wantErr: "accepts at most 1 arg"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			})
			exec := tokenexchangetest.NewTestExec(t, srv, NewCmd)

			out, err := exec(tc.args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.EqualValues(t, 0, count.Load(), "refused before any token exchange")
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

func TestGoAuth_ExchangeFailurePrintsNothing(t *testing.T) {
	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	exec := tokenexchangetest.NewTestExec(t, srv, NewCmd)

	out, err := exec("--registry https://ar.example.com/acme/go/modules")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get artifact registry token")
	assert.Empty(t, out.OutBuf.String())
}
