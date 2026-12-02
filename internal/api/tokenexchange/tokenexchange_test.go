//go:build !integration

package tokenexchange

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

const testAudience = "gitlab-example-service"

type wireRequest = tokenexchangetest.WireRequest

func newTestServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	return tokenexchangetest.NewTestServer(t, handler)
}

func newTestClient(t *testing.T, baseURL string) *gitlab.Client {
	t.Helper()
	return tokenexchangetest.NewTestClient(t, baseURL)
}

func makeJWT(t *testing.T, claims jwt.RegisteredClaims) string {
	t.Helper()
	return tokenexchangetest.MakeJWT(t, claims)
}

func TestExchange_Success(t *testing.T) {
	exp := time.Now().Add(time.Minute).Truncate(time.Second)
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		Audience:  jwt.ClaimStrings{testAudience},
		ExpiresAt: jwt.NewNumericDate(exp),
	})

	var gotBody wireRequest
	srv, count := tokenexchangetest.NewTokenExchangeServer(t, wantToken, &gotBody)

	result, err := Exchange(t.Context(), newTestClient(t, srv.URL), testAudience, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, result)

	assert.EqualValues(t, 1, count.Load())
	assert.Equal(t, wireRequest{Audience: testAudience, ExpiresIn: 60}, gotBody)
	assert.Equal(t, wantToken, result.Token)
	assert.WithinDuration(t, exp, result.ExpiresAt, 0)
	assert.Equal(t, "https://gitlab.example.com", result.Issuer)
	assert.Equal(t, "gid://gitlab/User/1", result.Subject)
	assert.Equal(t, testAudience, result.Audience)
}

func TestExchange_ZeroDurationOmitsExpiresIn(t *testing.T) {
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(5 * time.Minute)),
	})

	var gotBody map[string]any
	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"` + wantToken + `"}`))
	})

	_, err := Exchange(t.Context(), newTestClient(t, srv.URL), testAudience, 0)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"audience": testAudience}, gotBody)
}

func TestExchange_RoundsSubSecondDuration(t *testing.T) {
	tests := []struct {
		duration     time.Duration
		wantExpireIn int
	}{
		{duration: 1500 * time.Millisecond, wantExpireIn: 2},
		{duration: 1100 * time.Millisecond, wantExpireIn: 1},
	}

	for _, tc := range tests {
		t.Run(tc.duration.String(), func(t *testing.T) {
			wantToken := makeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(tc.duration)),
			})

			var gotBody wireRequest
			srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"token":"` + wantToken + `"}`))
			})
			gl := newTestClient(t, srv.URL)

			_, err := Exchange(t.Context(), gl, testAudience, tc.duration)
			require.NoError(t, err)
			assert.Equal(t, tc.wantExpireIn, gotBody.ExpiresIn)
		})
	}
}

func TestExchange_ServerBadRequest(t *testing.T) {
	srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"expires_in does not have a valid value"}`))
	})

	gl := newTestClient(t, srv.URL)

	result, err := Exchange(t.Context(), gl, testAudience, 15*time.Minute)
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "expires_in does not have a valid value")
	assert.EqualValues(t, 1, count.Load())
}

func TestExchange_NotFound(t *testing.T) {
	// An instance that does not serve token exchange responds 404: a
	// Community Edition instance, a release before 19.1, or 19.1 to 19.3
	// with the gate_token_exchange_endpoint feature flag disabled.
	srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	gl := newTestClient(t, srv.URL)

	result, err := Exchange(t.Context(), gl, testAudience, 15*time.Minute)
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "token exchange is not available on this instance (requires GitLab EE 19.4 or later)")
	assert.EqualValues(t, 1, count.Load())
}

func TestExchange_EmptyToken(t *testing.T) {
	srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	})

	gl := newTestClient(t, srv.URL)

	result, err := Exchange(t.Context(), gl, testAudience, 15*time.Minute)
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "empty token")
	assert.EqualValues(t, 1, count.Load())
}

func TestExchange_MissingIssuerClaim(t *testing.T) {
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(15 * time.Minute)),
	})

	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"` + wantToken + `"}`))
	})

	gl := newTestClient(t, srv.URL)

	result, err := Exchange(t.Context(), gl, testAudience, 15*time.Minute)
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "no issuer claim")
}

func TestExchange_MissingSubjectClaim(t *testing.T) {
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(15 * time.Minute)),
	})

	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"` + wantToken + `"}`))
	})

	gl := newTestClient(t, srv.URL)

	result, err := Exchange(t.Context(), gl, testAudience, 15*time.Minute)
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "no subject claim")
}

func TestExchange_MalformedToken(t *testing.T) {
	srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"not-a-jwt"}`))
	})

	gl := newTestClient(t, srv.URL)

	require.NotPanics(t, func() {
		result, err := Exchange(t.Context(), gl, testAudience, 15*time.Minute)
		require.Error(t, err)
		assert.Nil(t, result)
	})
	assert.EqualValues(t, 1, count.Load())
}

func TestExchange_RejectsTokenCarryingLineBreaks(t *testing.T) {
	valid := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	segments := strings.Split(valid, ".")
	require.Len(t, segments, 3)

	tests := map[string]string{
		"newline inside the signature": segments[0] + "." + segments[1] + "." + segments[2][:3] + "\n" + segments[2][3:],
		"newline inside the payload":   segments[0] + "." + segments[1] + "\n." + segments[2],
		"trailing newline":             valid + "\n",
		"leading newline":              "\n" + valid,
		"carriage return":              valid + "\r",
	}

	for name, token := range tests {
		t.Run(name, func(t *testing.T) {
			// Proves the guard is load-bearing rather than a restatement of
			// what the claims decode already rejects.
			claims, decodeErr := decodeUnverifiedClaims(token)
			require.NoError(t, decodeErr, "precondition: this token decodes, so only the shape guard can reject it")
			require.Equal(t, "https://gitlab.example.com", claims.Issuer)

			srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(mustJSON(t, token))
			})

			result, err := Exchange(t.Context(), newTestClient(t, srv.URL), testAudience, 15*time.Minute)
			require.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), "not in JWS compact form")
			assert.EqualValues(t, 1, count.Load())
		})
	}
}

func TestExchange_AcceptsEmptySignature(t *testing.T) {
	valid := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	segments := strings.Split(valid, ".")
	unsigned := segments[0] + "." + segments[1] + "."

	srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(mustJSON(t, unsigned))
	})

	result, err := Exchange(t.Context(), newTestClient(t, srv.URL), testAudience, 15*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, unsigned, result.Token)
}

func mustJSON(t *testing.T, token string) []byte {
	t.Helper()

	body, err := json.Marshal(struct {
		Token string `json:"token"`
	}{Token: token})
	require.NoError(t, err)

	return body
}

func TestExchange_MissingExpiryClaim(t *testing.T) {
	// ExpiresAt is a *jwt.NumericDate, so a token with no exp claim decodes fine
	// and leaves it nil. Exchange must error rather than dereference it.
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Issuer:  "https://gitlab.example.com",
		Subject: "gid://gitlab/User/1",
	})

	srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"` + wantToken + `"}`))
	})

	gl := newTestClient(t, srv.URL)

	require.NotPanics(t, func() {
		result, err := Exchange(t.Context(), gl, testAudience, 15*time.Minute)
		require.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "no expiry claim")
	})
	assert.EqualValues(t, 1, count.Load())
}

func TestResult_RedactsToken(t *testing.T) {
	result := Result{
		Token:     "super-secret-bearer-token",
		ExpiresAt: time.Now(),
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		Audience:  "gitlab-artifact-registry",
	}

	t.Run("String", func(t *testing.T) {
		s := fmt.Sprintf("%+v", result)
		assert.NotContains(t, s, result.Token)
	})

	t.Run("MarshalJSON", func(t *testing.T) {
		result.BuildAttribution = true
		b, err := json.Marshal(result)
		require.NoError(t, err)
		assert.NotContains(t, string(b), result.Token)

		var got struct {
			Token            string `json:"token"`
			BuildAttribution bool   `json:"build_attribution"`
		}
		require.NoError(t, json.Unmarshal(b, &got))
		assert.Equal(t, "REDACTED", got.Token)
		assert.True(t, got.BuildAttribution)
	})
}

func TestExchange_BuildAttribution(t *testing.T) {
	claims := jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	}

	tests := []struct {
		name  string
		token string
		want  bool
	}{
		{name: "gitlab.job present", token: tokenexchangetest.MakeJWTWithJob(t, claims), want: true},
		{name: "no gitlab claim", token: makeJWT(t, claims), want: false},
		{name: "gitlab claim without job", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, map[string]any{"origin": "organization"}), want: false},
		{name: "gitlab.job null", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, map[string]any{"job": nil}), want: false},
		{name: "gitlab claim null", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, nil), want: false},
		{name: "gitlab claim a string", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, "job"), want: false},
		{name: "gitlab claim an array", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, []string{"job"}), want: false},
		{name: "gitlab.job false is accepted as present", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, map[string]any{"job": false}), want: true},
		{name: "gitlab.job 0 is accepted as present", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, map[string]any{"job": 0}), want: true},
		{name: "gitlab.job empty string is accepted as present", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, map[string]any{"job": ""}), want: true},
		{name: "gitlab.job empty object is accepted as present", token: tokenexchangetest.MakeJWTWithGitLabClaim(t, claims, map[string]any{"job": map[string]any{}}), want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(mustJSON(t, tc.token))
			})

			result, err := Exchange(t.Context(), newTestClient(t, srv.URL), testAudience, time.Minute)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.BuildAttribution)
			assert.Equal(t, "https://gitlab.example.com", result.Issuer)
		})
	}
}

func TestParse(t *testing.T) {
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	claims := jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		Audience:  jwt.ClaimStrings{testAudience},
		ExpiresAt: jwt.NewNumericDate(exp),
	}

	t.Run("with a job claim", func(t *testing.T) {
		token := tokenexchangetest.MakeJWTWithJob(t, claims)

		got, err := Parse(token)
		require.NoError(t, err)

		assert.Equal(t, token, got.Token)
		assert.WithinDuration(t, exp, got.ExpiresAt, 0)
		assert.Equal(t, "https://gitlab.example.com", got.Issuer)
		assert.Equal(t, "gid://gitlab/User/1", got.Subject)
		assert.Equal(t, testAudience, got.Audience)
		assert.True(t, got.BuildAttribution)
	})

	t.Run("without a job claim", func(t *testing.T) {
		got, err := Parse(makeJWT(t, claims))
		require.NoError(t, err)
		assert.False(t, got.BuildAttribution)
	})

	t.Run("without registered claims", func(t *testing.T) {
		got, err := Parse(makeJWT(t, jwt.RegisteredClaims{}))
		require.NoError(t, err)
		assert.True(t, got.ExpiresAt.IsZero())
		assert.Empty(t, got.Issuer)
	})

	for name, token := range map[string]string{
		"not a JWT":        "not-a-jwt",
		"trailing newline": makeJWT(t, claims) + "\n",
		"empty":            "",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Parse(token)
			require.Error(t, err)
			assert.Nil(t, got)
		})
	}
}

func TestParse_DistinguishesAnUndecodableTokenFromOneNotInJWSForm(t *testing.T) {
	segment := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	stringExp := segment(`{"alg":"HS256"}`) + "." + segment(`{"exp":"soon"}`) + ".sig"

	got, err := Parse("not-a-jwt")
	require.ErrorIs(t, err, ErrNotJWS)
	assert.Nil(t, got)

	got, err = Parse(stringExp)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotJWS)
	assert.Nil(t, got)
}

func TestExchange_RequestOptionsReachTheServer(t *testing.T) {
	wantToken := makeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	})

	tests := []struct {
		name       string
		storedPAT  bool
		opt        gitlab.RequestOptionFunc
		wantHeader string
		wantValue  string
		wantAbsent []string
		wantAlso   map[string]string
	}{
		{
			name:       "OAuth token is sent alone by an unauthenticated client",
			opt:        gitlab.WithToken(gitlab.OAuthToken, "per-request"),
			wantHeader: "Authorization",
			wantValue:  "Bearer per-request",
			wantAbsent: []string{"Private-Token", "Job-Token"},
		},
		{
			name:       "job token is sent alone by an unauthenticated client",
			opt:        gitlab.WithToken(gitlab.JobToken, "per-request"),
			wantHeader: "Job-Token",
			wantValue:  "per-request",
			wantAbsent: []string{"Private-Token", "Authorization"},
		},
		{
			name:       "OAuth token does not replace a different stored credential",
			storedPAT:  true,
			opt:        gitlab.WithToken(gitlab.OAuthToken, "per-request"),
			wantHeader: "Authorization",
			wantValue:  "Bearer per-request",
			wantAlso:   map[string]string{"Private-Token": "stored"},
		},
		{
			name:       "private token replaces a stored credential of the same header",
			storedPAT:  true,
			opt:        gitlab.WithToken(gitlab.PrivateToken, "per-request"),
			wantHeader: "Private-Token",
			wantValue:  "per-request",
			wantAbsent: []string{"Authorization", "Job-Token"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got http.Header
			srv, _ := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(mustJSON(t, wantToken))
			})

			base := gitlab.WithBaseURL(srv.URL + "/api/v4")
			gl, err := gitlab.NewAuthSourceClient(gitlab.Unauthenticated{}, base)
			if tc.storedPAT {
				gl, err = gitlab.NewClient("stored", base)
			}
			require.NoError(t, err)

			_, err = Exchange(t.Context(), gl, testAudience, time.Minute, tc.opt)
			require.NoError(t, err)

			assert.Equal(t, tc.wantValue, got.Get(tc.wantHeader))
			for header, value := range tc.wantAlso {
				assert.Equal(t, value, got.Get(header), header)
			}
			for _, absent := range tc.wantAbsent {
				assert.Empty(t, got.Get(absent), absent)
			}
		})
	}
}

func TestExchange_OptionsApplyAfterTheDefaults(t *testing.T) {
	srv, count := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := Exchange(t.Context(), newTestClient(t, srv.URL), testAudience, time.Minute, gitlab.WithContext(cancelled))

	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, count.Load())
}

func TestDecodeUnverifiedClaims(t *testing.T) {
	t.Run("valid token", func(t *testing.T) {
		exp := time.Now().Add(30 * time.Minute).Truncate(time.Second)
		token := makeJWT(t, jwt.RegisteredClaims{
			Issuer:    "https://gitlab.example.com",
			Subject:   "gid://gitlab/User/42",
			ExpiresAt: jwt.NewNumericDate(exp),
		})

		claims, err := decodeUnverifiedClaims(token)
		require.NoError(t, err)
		require.NotNil(t, claims)

		assert.Equal(t, "https://gitlab.example.com", claims.Issuer)
		assert.Equal(t, "gid://gitlab/User/42", claims.Subject)
		require.NotNil(t, claims.ExpiresAt)
		assert.WithinDuration(t, exp, claims.ExpiresAt.Time, 0)
	})

	t.Run("malformed token", func(t *testing.T) {
		claims, err := decodeUnverifiedClaims("not-a-jwt")
		require.Error(t, err)
		assert.Nil(t, claims)
	})
}
