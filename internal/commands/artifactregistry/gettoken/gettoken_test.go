//go:build !integration

package gettoken

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactregistry"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

// wireRequest mirrors the JSON body `glab artifact-registry get-token` is expected to send
// to POST /api/v4/token_exchange, via artifactregistry.
type wireRequest = tokenexchangetest.WireRequest

// newTestServer starts a fake token_exchange endpoint and returns it along
// with a counter of how many requests it received, so tests can assert that
// invalid input (e.g. an out-of-range --duration) never reaches the network.
func newTestServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	return tokenexchangetest.NewTestServer(t, handler)
}

// newTestExec wires NewCmd to an api.Client pointed at srv, mirroring how
// f.ApiClient(hostname).Lab() resolves in production.
func newTestExec(t *testing.T, srv *httptest.Server) cmdtest.CmdExecFunc {
	t.Helper()
	tokenexchangetest.ClearJobEnv(t)
	return tokenexchangetest.NewTestExec(t, srv, NewCmd)
}

// makeJWT mints a JWT carrying claims. The command never verifies token
// signatures, so any signing key works here.
func makeJWT(t *testing.T, claims jwt.RegisteredClaims) string {
	t.Helper()
	return tokenexchangetest.MakeJWT(t, claims)
}

// tokenServer starts a fake token_exchange endpoint that always returns
// wantToken, decoding each request body into gotBody.
func tokenServer(t *testing.T, wantToken string, gotBody *wireRequest) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	return tokenexchangetest.NewTokenExchangeServer(t, wantToken, gotBody)
}

func TestGetToken_DefaultDuration(t *testing.T) {
	exp := time.Now().Add(artifactregistry.DefaultDuration).Truncate(time.Second)
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(exp),
	})

	var gotBody wireRequest
	srv, count := tokenServer(t, wantToken, &gotBody)
	exec := newTestExec(t, srv)

	out, err := exec("")
	require.NoError(t, err)

	assert.EqualValues(t, 1, count.Load())
	assert.Equal(t, wireRequest{Audience: "gitlab-artifact-registry", ExpiresIn: int(artifactregistry.DefaultDuration.Seconds())}, gotBody)
	assert.Equal(t, wantToken+"\n", out.OutBuf.String())
	assert.Empty(t, out.ErrBuf.String())
}

func TestGetToken_CustomDuration(t *testing.T) {
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(exp),
	})

	var gotBody wireRequest
	srv, count := tokenServer(t, wantToken, &gotBody)
	exec := newTestExec(t, srv)

	out, err := exec("--duration 1h")
	require.NoError(t, err)

	assert.EqualValues(t, 1, count.Load())
	assert.Equal(t, 3600, gotBody.ExpiresIn)
	assert.Equal(t, wantToken+"\n", out.OutBuf.String())
}

func TestGetToken_DurationOutOfRange(t *testing.T) {
	tests := []struct {
		name string
		args string
	}{
		{name: "below the 1-second floor", args: "--duration 500ms"},
		{name: "negative duration", args: "--duration=-1s"},
		{name: "above the 12-hour ceiling", args: "--duration 13h"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request to fake server: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			})
			exec := newTestExec(t, srv)

			out, err := exec(tc.args)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "error parsing --duration")
			assert.EqualValues(t, 0, count.Load(), "an out-of-range duration must be rejected before making an HTTP call")
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

func TestGetToken_JSONOutput(t *testing.T) {
	exp := time.Now().Add(artifactregistry.DefaultDuration).Truncate(time.Second)
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(exp),
	})

	var gotBody wireRequest
	srv, _ := tokenServer(t, wantToken, &gotBody)
	exec := newTestExec(t, srv)

	out, err := exec("--output json")
	require.NoError(t, err)

	var result struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	require.NoError(t, json.Unmarshal(out.OutBuf.Bytes(), &result))
	assert.Equal(t, wantToken, result.Token)
	assert.WithinDuration(t, exp, result.ExpiresAt, 0)
}

func TestGetToken_ServerError(t *testing.T) {
	// 400 is the real non-2xx surface for a bad request (the other
	// documented codes are 401, 404, and 429).
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"audience is not a valid value"}`))
	})
	exec := newTestExec(t, srv)

	out, err := exec("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audience is not a valid value")
	assert.Empty(t, out.OutBuf.String())
}

func TestGetToken_TokenExchangeNotAvailable(t *testing.T) {
	// An instance that does not serve token exchange responds 404 rather
	// than a feature-specific error: a Community Edition instance, a
	// release before 19.1, or 19.1 to 19.3 with the
	// gate_token_exchange_endpoint feature flag disabled.
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	exec := newTestExec(t, srv)

	out, err := exec("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "token exchange is not available on this instance (requires GitLab EE 19.4 or later)")
	assert.Empty(t, out.OutBuf.String())
}

func TestGetToken_HelpNamesNoRemovedFeatureFlag(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	cmd := NewCmd(cmdtest.NewTestFactory(ios))

	assert.Contains(t, cmd.Long, "GitLab 19.4 or later")
	assert.NotContains(t, cmd.Long, "gate_token_exchange_endpoint")
}

func TestGetToken_InvalidHostname(t *testing.T) {
	tests := []struct {
		name     string
		hostname string
	}{
		{name: "URL rather than hostname", hostname: "https://gitlab.example.com"},
		{name: "hostname with a port", hostname: "gitlab.example.com:8080"},
		{name: "hostname with a path", hostname: "gitlab.example.com/foo"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request to fake server: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			})
			exec := newTestExec(t, srv)

			out, err := exec("--hostname " + tc.hostname)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "error parsing --hostname")
			// The credential must not leave the machine before the host it would
			// be sent to has been checked.
			assert.EqualValues(t, 0, count.Load(), "an invalid --hostname must be rejected before any HTTP call")
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

func TestGetToken_ValidHostnameReachesTheExchange(t *testing.T) {
	tests := []struct {
		name string
		args string
	}{
		{name: "bare hostname", args: "--hostname gitlab.example.com"},
		// Empty means "use the configured instance", so it is a valid value even
		// when passed explicitly.
		{name: "explicitly empty", args: "--hostname ''"},
		{name: "not passed at all", args: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wantToken := makeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			})

			srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"token":"` + wantToken + `"}`))
			})
			exec := newTestExec(t, srv)

			_, err := exec(tc.args)
			require.NoError(t, err)
			assert.EqualValues(t, 1, count.Load())
		})
	}
}

// TestGetToken_StdoutCarriesOnlyTheToken asserts the negative half of the
// capture contract: a failed exchange must not leave a partial or empty line
// on stdout for `TOKEN=$(glab artifact-registry get-token)` to capture. The
// happy path is covered by TestGetToken_DefaultDuration.
func TestGetToken_StdoutCarriesOnlyTheToken(t *testing.T) {
	// 400, not 500: a 5xx triggers the API client's retry/backoff, which
	// would make this test slow for no benefit — any failed exchange, whatever
	// the status, must leave stdout empty.
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	})
	exec := newTestExec(t, srv)

	out, err := exec("")
	require.Error(t, err)

	assert.Empty(t, out.OutBuf.String())
}

const (
	testIDToken  = "id-token-for-tests"
	testJobToken = "job-token-for-tests"
)

// jobExec runs the command with a config that reaches the server over http. A
// request without Authorization or Job-Token comes from the legacy client.
func jobExec(t *testing.T, s *tokenexchangetest.JobServer, defaultHostname string, legacyHosts *[]string) cmdtest.CmdExecFunc {
	t.Helper()

	cfg := config.NewBlankConfig()
	require.NoError(t, cfg.Set(s.Host, "api_protocol", "http"))

	legacy := cmdtest.NewTestApiClient(t, nil, "stored-credential", "", api.WithGitLabClient(tokenexchangetest.NewTestClient(t, s.Server.URL)))
	return cmdtest.SetupCmdForTest(t, NewCmd, false,
		cmdtest.WithConfig(cfg),
		cmdtest.WithDefaultHostname(defaultHostname),
		cmdtest.WithApiClientFunc(func(repoHost string) (*api.Client, error) {
			if legacyHosts != nil {
				*legacyHosts = append(*legacyHosts, repoHost)
			}
			return legacy, nil
		}),
	)
}

type jsonResult struct {
	Token            string    `json:"token"`
	ExpiresAt        time.Time `json:"expires_at"`
	BuildAttribution bool      `json:"build_attribution"`
}

func decodeJSONOutput(t *testing.T, raw string) jsonResult {
	t.Helper()

	var out jsonResult
	require.NoError(t, json.Unmarshal([]byte(raw), &out))
	return out
}

func TestGetToken_PresentsIDToken(t *testing.T) {
	tests := []struct {
		name        string
		args        string
		jobTimeout  string
		wantSeconds int
		wantJSON    bool
	}{
		{name: "job timeout is the default duration", jobTimeout: "3600", wantSeconds: 3600},
		{name: "job timeout above the limit", jobTimeout: "50000", wantSeconds: 43200},
		{name: "no job timeout", wantSeconds: 43200},
		{name: "explicit duration wins", args: "--duration 2h", jobTimeout: "3600", wantSeconds: 7200},
		{name: "explicit default duration wins", args: "--duration 15m", jobTimeout: "3600", wantSeconds: 900},
		{name: "json output", args: "--output json", jobTimeout: "3600", wantSeconds: 3600, wantJSON: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_TIMEOUT", tc.jobTimeout)
			t.Setenv("GITLAB_TOKEN", "env-credential")

			out, err := jobExec(t, s, "unrelated.example.com", nil)(tc.args)
			require.NoError(t, err)

			require.Len(t, s.Recorded(), 1)
			got := s.Recorded()[0]
			assert.Equal(t, "Bearer "+testIDToken, got.Header.Get("Authorization"))
			assert.Empty(t, got.Header.Get("Private-Token"))
			assert.Empty(t, got.Header.Get("Job-Token"))
			assert.Equal(t, wireRequest{Audience: "gitlab-artifact-registry", ExpiresIn: tc.wantSeconds}, got.Body)
			assert.Empty(t, out.ErrBuf.String())

			if tc.wantJSON {
				result := decodeJSONOutput(t, out.OutBuf.String())
				assert.Equal(t, s.IDJWT, result.Token)
				assert.True(t, result.BuildAttribution)
				return
			}
			assert.Equal(t, s.IDJWT+"\n", out.OutBuf.String())
		})
	}
}

func TestGetToken_FallsBackToJobToken(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, status, http.StatusCreated)
			t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_TOKEN", testJobToken)

			out, err := jobExec(t, s, s.Host, nil)("--output json")
			require.NoError(t, err)

			require.Len(t, s.Recorded(), 2)
			assert.Equal(t, testJobToken, s.Recorded()[1].Header.Get("Job-Token"))
			assert.Empty(t, s.Recorded()[1].Header.Get("Authorization"))

			result := decodeJSONOutput(t, out.OutBuf.String())
			assert.Equal(t, s.PlainJWT, result.Token)
			assert.False(t, result.BuildAttribution)

			assert.Contains(t, out.ErrBuf.String(), "ID token exchange failed")
			assert.Contains(t, out.ErrBuf.String(), "Using CI_JOB_TOKEN")
			assert.Equal(t, 1, strings.Count(out.ErrBuf.String(), "\n"))
			assert.NotContains(t, out.ErrBuf.String(), testIDToken)
			assert.NotContains(t, out.ErrBuf.String(), testJobToken)
			assert.NotContains(t, out.OutBuf.String(), "ID token exchange failed")
		})
	}
}

func TestGetToken_FallbackKeepsStdoutToTheBareToken(t *testing.T) {
	s := tokenexchangetest.NewJobServer(t, http.StatusUnauthorized, http.StatusCreated)
	t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
	t.Setenv("CI_JOB_TOKEN", testJobToken)

	out, err := jobExec(t, s, s.Host, nil)("")
	require.NoError(t, err)

	assert.Equal(t, s.PlainJWT+"\n", out.OutBuf.String())
	assert.NotEmpty(t, out.ErrBuf.String())
}

func TestGetToken_Failures(t *testing.T) {
	idAndJob := map[string]string{artifactregistry.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken}

	tests := []struct {
		name         string
		args         string
		env          map[string]string
		idStatus     int
		jobStatus    int
		wantErr      string
		wantRequests int
	}{
		{name: "conflict on the ID token", env: idAndJob, idStatus: http.StatusConflict, jobStatus: http.StatusCreated, wantErr: "more than one Artifact Central organization", wantRequests: 1},
		{name: "conflict on the fallback", env: idAndJob, idStatus: http.StatusUnauthorized, jobStatus: http.StatusConflict, wantErr: "more than one Artifact Central organization", wantRequests: 2},
		{name: "conflict in strict mode", args: "--require-build-attribution", env: idAndJob, idStatus: http.StatusConflict, jobStatus: http.StatusCreated, wantErr: "more than one Artifact Central organization", wantRequests: 1},
		{name: "strict by flag does not fall back", args: "--require-build-attribution", env: idAndJob, idStatus: http.StatusUnauthorized, jobStatus: http.StatusCreated, wantErr: "build attribution is required", wantRequests: 1},
		{
			name:      "strict by environment does not fall back",
			env:       map[string]string{artifactregistry.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken, artifactregistry.RequireBuildAttributionEnv: "true"},
			idStatus:  http.StatusUnauthorized,
			jobStatus: http.StatusCreated, wantErr: "build attribution is required", wantRequests: 1,
		},
		{
			name:      "an invalid environment value is an error",
			env:       map[string]string{artifactregistry.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken, artifactregistry.RequireBuildAttributionEnv: "yes"},
			idStatus:  http.StatusCreated,
			jobStatus: http.StatusCreated, wantErr: artifactregistry.RequireBuildAttributionEnv + ` must be "true" or "false", got "yes"`,
		},
		{
			name:      "an invalid environment value is an error with the flag",
			args:      "--require-build-attribution",
			env:       map[string]string{artifactregistry.IDTokenEnv: testIDToken, artifactregistry.RequireBuildAttributionEnv: "1"},
			idStatus:  http.StatusCreated,
			jobStatus: http.StatusCreated, wantErr: artifactregistry.RequireBuildAttributionEnv + ` must be "true" or "false", got "1"`,
		},
		{name: "strict without an ID token", args: "--require-build-attribution", env: map[string]string{"CI_JOB_TOKEN": testJobToken}, idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: artifactregistry.IDTokenEnv + " is not set"},
		{name: "strict with an ID token for another host", args: "--require-build-attribution --hostname elsewhere.example.com", env: map[string]string{artifactregistry.IDTokenEnv: testIDToken}, idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: "applies only to the CI_SERVER_URL instance"},
		{name: "fallback without CI_JOB_TOKEN", env: map[string]string{artifactregistry.IDTokenEnv: testIDToken}, idStatus: http.StatusUnauthorized, jobStatus: http.StatusCreated, wantErr: "CI_JOB_TOKEN is not set", wantRequests: 1},
		{name: "duration out of range", args: "--duration 13h", env: map[string]string{artifactregistry.IDTokenEnv: testIDToken}, idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: "error parsing --duration"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, tc.idStatus, tc.jobStatus)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			out, err := jobExec(t, s, s.Host, nil)(tc.args)
			require.Error(t, err)

			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Empty(t, out.OutBuf.String())
			assert.Len(t, s.Recorded(), tc.wantRequests)
			assert.NotContains(t, err.Error(), testIDToken)
			assert.NotContains(t, err.Error(), testJobToken)
			assert.NotContains(t, out.ErrBuf.String(), testIDToken)
			assert.NotContains(t, out.ErrBuf.String(), testJobToken)
		})
	}
}

func TestGetToken_EnvironmentToken(t *testing.T) {
	claims := jwt.RegisteredClaims{Issuer: "https://gitlab.example.com", Subject: "gid://gitlab/User/1", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second))}
	withJob := func(t *testing.T) string {
		t.Helper()
		return tokenexchangetest.MakeJWTWithJob(t, claims)
	}
	withoutJob := func(t *testing.T) string {
		t.Helper()
		return makeJWT(t, claims)
	}

	tests := []struct {
		name            string
		token           func(t *testing.T) string
		args            string
		extraEnv        map[string]string
		wantAttribution bool
		wantErr         string
	}{
		{name: "with build attribution", token: withJob, wantAttribution: true},
		{name: "without build attribution", token: withoutJob},
		{name: "with the ID token and CI_JOB_TOKEN also set", token: withJob, extraEnv: map[string]string{artifactregistry.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken}, wantAttribution: true},
		{name: "duration has no effect", token: withJob, args: "--duration 2h", wantAttribution: true},
		{name: "strict with build attribution", token: withJob, args: "--require-build-attribution", wantAttribution: true},
		{name: "strict without build attribution", token: withoutJob, args: "--require-build-attribution", wantErr: artifactregistry.IDTokenEnv + " is not set"},
		{name: "strict by environment without build attribution", token: withoutJob, extraEnv: map[string]string{artifactregistry.RequireBuildAttributionEnv: "true"}, wantErr: artifactregistry.IDTokenEnv + " is not set"},
	}

	for _, tc := range tests {
		for _, format := range []string{"text", "json"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
				token := tc.token(t)
				t.Setenv(artifactregistry.TokenEnv, token)
				for k, v := range tc.extraEnv {
					t.Setenv(k, v)
				}

				out, err := jobExec(t, s, s.Host, nil)(strings.TrimSpace(tc.args + " --output " + format))

				assert.Empty(t, s.Recorded(), "the template's token needs no exchange")
				assert.NotContains(t, out.ErrBuf.String(), token)
				if tc.wantErr != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.wantErr)
					assert.NotContains(t, err.Error(), token)
					assert.Contains(t, out.ErrBuf.String(), "carries no build attribution")
					assert.Empty(t, out.OutBuf.String())
					return
				}
				require.NoError(t, err)
				assert.Empty(t, out.ErrBuf.String())

				if format == "text" {
					assert.Equal(t, token+"\n", out.OutBuf.String())
					return
				}
				result := decodeJSONOutput(t, out.OutBuf.String())
				assert.Equal(t, token, result.Token)
				assert.Equal(t, tc.wantAttribution, result.BuildAttribution)
				assert.WithinDuration(t, claims.ExpiresAt.Time, result.ExpiresAt, 0)
			})
		}
	}
}

func TestGetToken_DefaultHost(t *testing.T) {
	tests := []struct {
		name            string
		idToken         string
		args            string
		wantLegacyHosts []string
		wantAuth        bool
	}{
		{name: "ID token present, host from CI_SERVER_URL", idToken: testIDToken, wantAuth: true},
		{name: "no ID token, the factory's default host", wantLegacyHosts: []string{"unrelated.example.com"}},
		{name: "--hostname is passed to the legacy path", args: "--hostname explicit.example.com", wantLegacyHosts: []string{"explicit.example.com"}},
		{name: "--hostname wins over CI_SERVER_URL", idToken: testIDToken, args: "--hostname explicit.example.com", wantLegacyHosts: []string{"explicit.example.com"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			t.Setenv(artifactregistry.IDTokenEnv, tc.idToken)

			var legacyHosts []string
			out, err := jobExec(t, s, "unrelated.example.com", &legacyHosts)(tc.args)
			require.NoError(t, err)

			assert.Equal(t, tc.wantLegacyHosts, legacyHosts)
			require.Len(t, s.Recorded(), 1)
			assert.Equal(t, tc.wantAuth, s.Recorded()[0].Header.Get("Authorization") != "")
			assert.NotEmpty(t, out.OutBuf.String())
		})
	}
}

func TestGetToken_HelpDocumentsTheBuildAttribution(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	cmd := NewCmd(cmdtest.NewTestFactory(ios))

	flag := cmd.Flags().Lookup("require-build-attribution")
	require.NotNil(t, flag)
	assert.Equal(t, "false", flag.DefValue)

	env := cmd.Annotations["help:environment"]
	for _, name := range []string{
		artifactregistry.TokenEnv,
		artifactregistry.IDTokenEnv,
		artifactregistry.RequireBuildAttributionEnv,
		"CI_SERVER_URL",
		"CI_SERVER_TLS_CA_FILE",
		"CI_JOB_TOKEN",
		"CI_JOB_TIMEOUT",
	} {
		assert.Contains(t, env, name+":")
	}
	assert.Contains(t, cmd.Long, artifactregistry.TokenEnv)
	assert.Contains(t, cmd.Long, artifactregistry.IDTokenEnv)
}

func TestGetToken_JSONOmitsAnUnknownExpiry(t *testing.T) {
	const opaque = "opaque-template-token_123"

	t.Run("a token from the environment that is not a JWT", func(t *testing.T) {
		s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(artifactregistry.TokenEnv, opaque)

		out, err := jobExec(t, s, s.Host, nil)("--output json")
		require.NoError(t, err)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(out.OutBuf.Bytes(), &raw))
		assert.Equal(t, opaque, raw["token"])
		assert.NotContains(t, raw, "expires_at")
		assert.Empty(t, s.Recorded())
	})

	t.Run("an exchanged token", func(t *testing.T) {
		s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(artifactregistry.IDTokenEnv, testIDToken)

		out, err := jobExec(t, s, s.Host, nil)("--output json")
		require.NoError(t, err)

		var raw map[string]any
		require.NoError(t, json.Unmarshal(out.OutBuf.Bytes(), &raw))
		assert.Contains(t, raw, "expires_at")
	})
}
