// Package tokenexchangetest provides shared test helpers for
// internal/api/tokenexchange and the packages built on top of it, so their
// tests don't each redefine the same fake token_exchange server and fake JWT.
package tokenexchangetest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// WireRequest mirrors the JSON body tokenexchange.Exchange sends to
// POST /api/v4/token_exchange.
type WireRequest struct {
	Audience  string `json:"audience"`
	ExpiresIn int    `json:"expires_in"`
}

// NewTestServer starts a fake token_exchange endpoint and returns it along
// with a counter of how many requests it received, so tests can assert that
// invalid input never reaches the network.
func NewTestServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var count atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)

	return srv, &count
}

// NewTokenExchangeServer starts a fake token_exchange endpoint that asserts
// the request is a well-formed POST to the expected path, decodes its body
// into gotBody, and always responds with wantToken.
func NewTokenExchangeServer(t *testing.T, wantToken string, gotBody *WireRequest) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	return NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v4/token_exchange", r.URL.Path)
		assert.NoError(t, json.NewDecoder(r.Body).Decode(gotBody))

		body, err := json.Marshal(struct { //nolint:forbidigo // building the fake server's response body, not stdout output
			Token string `json:"token"`
		}{Token: wantToken})
		if !assert.NoError(t, err) {
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
}

// NewTestClient builds a *gitlab.Client pointed at baseURL (typically an
// httptest.Server's URL).
func NewTestClient(t *testing.T, baseURL string) *gitlab.Client {
	t.Helper()

	gl, err := gitlab.NewClient("test-token", gitlab.WithBaseURL(baseURL+"/api/v4"))
	require.NoError(t, err)

	return gl
}

// NewTestExec wires cmdFunc to an api.Client pointed at srv, mirroring how
// f.ApiClient(hostname).Lab() resolves in production.
func NewTestExec(t *testing.T, srv *httptest.Server, cmdFunc cmdtest.CmdFunc, opts ...cmdtest.FactoryOption) cmdtest.CmdExecFunc {
	t.Helper()

	apiClient := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(NewTestClient(t, srv.URL)))
	return cmdtest.SetupCmdForTest(t, cmdFunc, false, append(slices.Clip(opts), cmdtest.WithApiClient(apiClient))...)
}

// MakeJWT mints a JWT carrying claims. Code under test never verifies token
// signatures, so any signing key works here.
func MakeJWT(t *testing.T, claims jwt.RegisteredClaims) string {
	t.Helper()

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString([]byte("test-signing-key"))
	require.NoError(t, err)

	return signed
}

// MakeJWTWithGitLabClaim mints a JWT carrying claims and a gitlab claim set to
// gitlabClaim as is: a map for an object, nil for null, a scalar for a
// malformed claim.
func MakeJWTWithGitLabClaim(t *testing.T, claims jwt.RegisteredClaims, gitlabClaim any) string {
	t.Helper()

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, struct {
		jwt.RegisteredClaims
		GitLab any `json:"gitlab"`
	}{RegisteredClaims: claims, GitLab: gitlabClaim})
	signed, err := token.SignedString([]byte("test-signing-key"))
	require.NoError(t, err)

	return signed
}

// MakeJWTWithJob mints a JWT carrying claims and a gitlab.job claim, as the
// token exchange issues for a CI/CD ID token.
func MakeJWTWithJob(t *testing.T, claims jwt.RegisteredClaims) string {
	t.Helper()

	return MakeJWTWithGitLabClaim(t, claims, map[string]any{
		"job": map[string]any{"id": "1", "project_id": "2", "pipeline_id": "3", "commit_sha": "abc"},
	})
}

// ClearJobEnv blanks every variable the CI/CD ID token flow reads, so a job
// running the tests can't turn a test into one that presents its own token.
func ClearJobEnv(t *testing.T) {
	t.Helper()

	for _, name := range []string{
		"ARTIFACT_CENTRAL_ID_TOKEN",
		"ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION",
		"ARTIFACT_CENTRAL_TOKEN",
		"CI_SERVER_URL",
		"CI_SERVER_TLS_CA_FILE",
		"CI_JOB_TOKEN",
		"CI_JOB_TIMEOUT",
		"CI_JOB_ID",
	} {
		t.Setenv(name, "")
	}
}

// RecordedRequest is a request a JobServer received.
type RecordedRequest struct {
	Path   string
	Header http.Header
	Body   WireRequest
}

// JobServer is a token_exchange endpoint that answers by credential: the ID
// token in Authorization, the fallback in Job-Token, and any other credential
// as the command's own.
type JobServer struct {
	// Server is the endpoint, and Host its host and port.
	Server *httptest.Server
	Host   string
	// IDJWT is the token issued for the ID token, and carries a gitlab.job
	// claim. PlainJWT is issued for any other credential.
	IDJWT    string
	PlainJWT string

	mu          sync.Mutex
	requests    []RecordedRequest
	jobRedirect string
}

// RedirectJobToken makes the server answer a CI_JOB_TOKEN exchange with a 307
// to location instead of its status.
func (s *JobServer) RedirectJobToken(location string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobRedirect = location
}

// Recorded returns the requests the server has received so far.
func (s *JobServer) Recorded() []RecordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// NewJobServer clears the job environment, starts a JobServer that answers an
// ID token with idStatus and a CI_JOB_TOKEN with jobStatus, and points
// CI_SERVER_URL at it.
func NewJobServer(t *testing.T, idStatus, jobStatus int) *JobServer {
	t.Helper()

	ClearJobEnv(t)
	claims := jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	}
	s := &JobServer{
		IDJWT:    MakeJWTWithJob(t, claims),
		PlainJWT: MakeJWT(t, claims),
	}

	srv, _ := NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body WireRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		s.requests = append(s.requests, RecordedRequest{Path: r.URL.Path, Header: r.Header.Clone(), Body: body})
		redirect := s.jobRedirect
		s.mu.Unlock()

		if redirect != "" && r.Header.Get("Job-Token") != "" {
			http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
			return
		}

		status, token := http.StatusCreated, s.PlainJWT
		switch {
		case r.Header.Get("Authorization") != "":
			status, token = idStatus, s.IDJWT
		case r.Header.Get("Job-Token") != "":
			status = jobStatus
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(status)
		if status == http.StatusCreated {
			_, _ = w.Write([]byte(`{"token":"` + token + `"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"message":"%d %s"}`, status, http.StatusText(status))
	})
	s.Server = srv
	s.Host = strings.TrimPrefix(srv.URL, "http://")
	t.Setenv("CI_SERVER_URL", srv.URL)
	return s
}
