//go:build !integration

package artifactcentral

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

func mintEnvToken(t *testing.T, withJob bool, exp time.Time) string {
	t.Helper()

	claims := jwt.RegisteredClaims{
		Issuer:  "https://gitlab.example.com",
		Subject: "gid://gitlab/User/1",
	}
	if !exp.IsZero() {
		claims.ExpiresAt = jwt.NewNumericDate(exp)
	}
	if withJob {
		return tokenexchangetest.MakeJWTWithJob(t, claims)
	}
	return makeJWT(t, claims)
}

// mintStringExpToken returns a token in JWS form whose exp claim is a string,
// so its claims cannot be decoded.
func mintStringExpToken() string {
	segment := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	return segment(`{"alg":"HS256","typ":"JWT"}`) + "." + segment(`{"exp":"soon"}`) + ".sig"
}

func insertAt(s string, i int, v string) string {
	return s[:i] + v + s[i:]
}

func TestTokenFromEnv(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name            string
		token           string
		wantOK          bool
		wantAttribution bool
		wantZeroExpiry  bool
	}{
		{name: "unset"},
		{name: "valid with a job claim", token: mintEnvToken(t, true, now.Add(time.Hour)), wantOK: true, wantAttribution: true},
		{name: "valid without a job claim", token: mintEnvToken(t, false, now.Add(time.Hour)), wantOK: true},
		{name: "just beyond the margin", token: mintEnvToken(t, true, now.Add(2*time.Minute)), wantOK: true, wantAttribution: true},
		{name: "inside the margin", token: mintEnvToken(t, true, now.Add(30*time.Second))},
		{name: "expired", token: mintEnvToken(t, true, now.Add(-time.Hour))},
		{name: "no expiry", token: mintEnvToken(t, true, time.Time{}), wantOK: true, wantAttribution: true, wantZeroExpiry: true},
		{name: "not a JWT", token: "opaque-value", wantOK: true, wantZeroExpiry: true},
		{name: "a JWT whose claims cannot be decoded", token: mintStringExpToken()},
		{name: "printable ASCII bounds", token: "!~abc", wantOK: true, wantZeroExpiry: true},
		{name: "newline in a value that is not a JWT", token: "opaque\nvalue"},
		{name: "trailing newline", token: "opaque-value\n"},
		{name: "carriage return", token: "opaque-value\r"},
		{name: "leading space", token: " opaque-value"},
		{name: "trailing space", token: "opaque-value "},
		{name: "delete byte", token: "opaque\x7fvalue"},
		{name: "non-ASCII byte", token: "opaque-valué"},
		{name: "newline inside a JWT segment", token: insertAt(mintEnvToken(t, true, now.Add(time.Hour)), 10, "\n")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			t.Setenv(TokenEnv, tc.token)

			got, ok := TokenFromEnv(f.Host, f.cfg, "glab-test", now)

			require.Equal(t, tc.wantOK, ok)
			assert.Empty(t, f.Recorded())
			if !tc.wantOK {
				assert.Nil(t, got)
				return
			}
			assert.Equal(t, tc.token, got.Token)
			assert.Equal(t, tc.wantAttribution, got.BuildAttribution)
			assert.Equal(t, tc.wantZeroExpiry, got.ExpiresAt.IsZero())
		})
	}
}

func TestTokenFromEnv_Host(t *testing.T) {
	now := time.Now()
	token := mintEnvToken(t, true, now.Add(time.Hour))

	t.Run("the CI_SERVER_URL host", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, token)

		got, ok := TokenFromEnv(f.Host, f.cfg, "glab-test", now)

		require.True(t, ok)
		assert.Equal(t, token, got.Token)
	})

	t.Run("another host", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, token)
		t.Setenv("CI_SERVER_URL", "http://gitlab.other.example.com")

		got, ok := TokenFromEnv(f.Host, f.cfg, "glab-test", now)

		assert.False(t, ok)
		assert.Nil(t, got)
	})

	t.Run("CI_SERVER_URL unset", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, token)
		t.Setenv("CI_SERVER_URL", "")

		_, ok := TokenFromEnv(f.Host, f.cfg, "glab-test", now)

		assert.False(t, ok)
	})

	t.Run("an api_protocol that differs from the CI_SERVER_URL scheme", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, token)
		require.NoError(t, f.cfg.Set(f.Host, "api_protocol", "https"))

		got, ok := TokenFromEnv(f.Host, f.cfg, "glab-test", now)

		require.True(t, ok)
		assert.Equal(t, token, got.Token)
	})

	t.Run("an api_protocol that differs from the CI_SERVER_URL scheme and another port", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, token)
		t.Setenv("CI_SERVER_URL", "http://127.0.0.1:1")
		require.NoError(t, f.cfg.Set(f.Host, "api_protocol", "https"))

		_, ok := TokenFromEnv(f.Host, f.cfg, "glab-test", now)

		assert.False(t, ok)
	})

	t.Run("an empty TokenEnv builds no client", func(t *testing.T) {
		t.Setenv(TokenEnv, "")

		got, ok := TokenFromEnv("gitlab.example.com", nil, "glab-test", now)

		assert.False(t, ok)
		assert.Nil(t, got)
	})
}

func TestTokenFromEnv_LogsWhyItIsIgnored(t *testing.T) {
	now := time.Now()
	token := mintEnvToken(t, true, now.Add(time.Hour))

	capture := func(t *testing.T) *bytes.Buffer {
		t.Helper()

		var logged bytes.Buffer
		writer, flags := log.Writer(), log.Flags()
		log.SetOutput(&logged)
		t.Cleanup(func() {
			log.SetOutput(writer)
			log.SetFlags(flags)
		})
		t.Setenv("GLAB_DEBUG", "true")
		t.Setenv(TokenEnv, token)
		return &logged
	}

	t.Run("the client cannot be built", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		logged := capture(t)
		t.Setenv("GITLAB_ORGANIZATION_ID", "not-a-number")

		_, ok := TokenFromEnv(f.Host, f.cfg, "glab-test", now)

		assert.False(t, ok)
		assert.Contains(t, logged.String(), TokenEnv+" is ignored")
		assert.Contains(t, logged.String(), "invalid GITLAB_ORGANIZATION_ID")
		assert.NotContains(t, logged.String(), token)
	})

	t.Run("another host", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		logged := capture(t)
		t.Setenv("CI_SERVER_URL", "http://gitlab.other.example.com")

		_, ok := TokenFromEnv(f.Host, f.cfg, "glab-test", now)

		assert.False(t, ok)
		assert.Contains(t, logged.String(), TokenEnv+" is ignored")
		assert.Contains(t, logged.String(), "it applies only to the CI_SERVER_URL instance")
		assert.NotContains(t, logged.String(), token)
	})
}

func TestObtain_UsesTheTokenFromTheEnvironment(t *testing.T) {
	tests := []struct {
		name            string
		token           string
		wantAttribution bool
		wantZeroExpiry  bool
	}{
		{
			name:            "with a job claim",
			token:           mintEnvToken(t, true, time.Now().Add(time.Hour)),
			wantAttribution: true,
		},
		{
			name:  "without a job claim",
			token: mintEnvToken(t, false, time.Now().Add(time.Hour)),
		},
		{
			name:           "not a JWT",
			token:          "opaque-value",
			wantZeroExpiry: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			token := tc.token
			t.Setenv(TokenEnv, token)
			opts := f.options()
			opts.Legacy = func() (*api.Client, error) {
				t.Error("the command's own client must not be built")
				return nil, errors.New("unexpected call")
			}

			out, err := Obtain(t.Context(), opts)
			require.NoError(t, err)

			assert.Empty(t, f.Recorded())
			assert.Empty(t, f.warnings)
			assert.False(t, out.IDTokenPresented)
			assert.True(t, out.FromJob)
			assert.Equal(t, token, out.Result.Token)
			assert.Equal(t, tc.wantAttribution, out.Result.BuildAttribution)
			assert.Equal(t, tc.wantZeroExpiry, out.Result.ExpiresAt.IsZero())
		})
	}
}

func TestObtain_TokenFromTheEnvironmentAndStrictMode(t *testing.T) {
	t.Run("with a job claim", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		token := mintEnvToken(t, true, time.Now().Add(time.Hour))
		t.Setenv(TokenEnv, token)
		opts := f.options()
		opts.RequireAttribution = true

		out, err := Obtain(t.Context(), opts)
		require.NoError(t, err)

		assert.Empty(t, f.Recorded())
		assert.Empty(t, f.warnings)
		assert.False(t, out.IDTokenPresented)
		assert.Equal(t, token, out.Result.Token)
		assert.True(t, out.Result.BuildAttribution)
	})

	t.Run("without a job claim and with a working ID token", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		token := mintEnvToken(t, false, time.Now().Add(time.Hour))
		t.Setenv(TokenEnv, token)
		opts := f.options()
		opts.RequireAttribution = true

		out, err := Obtain(t.Context(), opts)
		require.NoError(t, err)

		assert.True(t, out.IDTokenPresented)
		assert.True(t, out.Result.BuildAttribution)
		assert.Equal(t, f.IDJWT, out.Result.Token)
		require.Len(t, f.Recorded(), 1)
		assert.Equal(t, "Bearer "+testIDToken, f.Recorded()[0].Header.Get("Authorization"))
		assert.Equal(t, []string{TokenEnv + " carries no build attribution."}, f.warnings)
		assertNoSecrets(t, nil, f.warnings)
		assert.NotContains(t, f.warnings[0], token)
	})

	t.Run("without a job claim and without an ID token", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		token := mintEnvToken(t, false, time.Now().Add(time.Hour))
		t.Setenv(TokenEnv, token)
		t.Setenv(IDTokenEnv, "")
		opts := f.options()
		opts.RequireAttribution = true

		out, err := Obtain(t.Context(), opts)

		require.ErrorIs(t, err, ErrBuildAttributionRequired)
		require.ErrorContains(t, err, IDTokenEnv+" is not set")
		require.NotContains(t, err.Error(), token)
		assert.Nil(t, out.Result)
		assert.Empty(t, f.Recorded())
		assert.Equal(t, []string{TokenEnv + " carries no build attribution."}, f.warnings)
	})

	t.Run("without a job claim and with an ID token that is refused", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusUnauthorized, http.StatusCreated)
		token := mintEnvToken(t, false, time.Now().Add(time.Hour))
		t.Setenv(TokenEnv, token)
		opts := f.options()
		opts.RequireAttribution = true

		out, err := Obtain(t.Context(), opts)

		require.ErrorIs(t, err, ErrBuildAttributionRequired)
		require.NotContains(t, err.Error(), token)
		assert.Nil(t, out.Result)
		require.Len(t, f.Recorded(), 1)
		assert.Equal(t, "Bearer "+testIDToken, f.Recorded()[0].Header.Get("Authorization"))
		assert.Equal(t, []string{TokenEnv + " carries no build attribution."}, f.warnings)
	})

	t.Run("without a job claim and not strict", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		token := mintEnvToken(t, false, time.Now().Add(time.Hour))
		t.Setenv(TokenEnv, token)

		out, err := Obtain(t.Context(), f.options())
		require.NoError(t, err)

		assert.Empty(t, f.Recorded())
		assert.Empty(t, f.warnings)
		assert.False(t, out.IDTokenPresented)
		assert.Equal(t, token, out.Result.Token)
		assert.False(t, out.Result.BuildAttribution)
	})
}

func TestObtain_SkipsTheTokenFromTheEnvironment(t *testing.T) {
	t.Run("an empty value is unset", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, "")

		out, err := Obtain(t.Context(), f.options())
		require.NoError(t, err)

		assert.True(t, out.IDTokenPresented)
		assert.Len(t, f.Recorded(), 1)
		assert.Empty(t, f.warnings)
	})

	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("expired/strict=%t", strict), func(t *testing.T) {
			f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			token := mintEnvToken(t, true, time.Now().Add(-time.Hour))
			t.Setenv(TokenEnv, token)
			opts := f.options()
			opts.RequireAttribution = strict

			out, err := Obtain(t.Context(), opts)
			require.NoError(t, err)

			assert.True(t, out.IDTokenPresented)
			require.Len(t, f.Recorded(), 1)
			assert.Equal(t, "Bearer "+testIDToken, f.Recorded()[0].Header.Get("Authorization"))
			require.Len(t, f.warnings, 1)
			assert.Contains(t, f.warnings[0], TokenEnv)
			assert.NotContains(t, f.warnings[0], token)
		})
	}

	t.Run("an expired token falls through to the CI_JOB_TOKEN fallback", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusUnauthorized, http.StatusCreated)
		t.Setenv(TokenEnv, mintEnvToken(t, true, time.Now().Add(-time.Hour)))

		out, err := Obtain(t.Context(), f.options())
		require.NoError(t, err)

		assert.True(t, out.IDTokenPresented)
		assert.Len(t, f.Recorded(), 2)
		assert.Len(t, f.warnings, 2)
	})

	t.Run("a host that is not CI_SERVER_URL", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		token := mintEnvToken(t, true, time.Now().Add(time.Hour))
		t.Setenv(TokenEnv, token)
		t.Setenv("CI_SERVER_URL", "http://gitlab.other.example.com")

		out, err := Obtain(t.Context(), f.options())
		require.NoError(t, err)

		assert.False(t, out.IDTokenPresented)
		require.Len(t, f.Recorded(), 1)
		assert.Equal(t, testPAT, f.Recorded()[0].Header.Get("Private-Token"))
		require.Len(t, f.warnings, 1)
		assert.Contains(t, f.warnings[0], TokenEnv)
		assert.Contains(t, f.warnings[0], IDTokenEnv)
		assert.NotContains(t, f.warnings[0], token)
	})

	t.Run("a host that is not CI_SERVER_URL and no ID token", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		token := mintEnvToken(t, true, time.Now().Add(time.Hour))
		t.Setenv(TokenEnv, token)
		t.Setenv(IDTokenEnv, "")
		t.Setenv("CI_SERVER_URL", "http://gitlab.other.example.com")

		out, err := Obtain(t.Context(), f.options())
		require.NoError(t, err)

		assert.False(t, out.IDTokenPresented)
		require.Len(t, f.Recorded(), 1)
		assert.Equal(t, testPAT, f.Recorded()[0].Header.Get("Private-Token"))
		require.Len(t, f.warnings, 1)
		assert.Contains(t, f.warnings[0], TokenEnv)
		assert.NotContains(t, f.warnings[0], IDTokenEnv)
		assert.NotContains(t, f.warnings[0], token)
	})

	t.Run("a host that is not CI_SERVER_URL in strict mode", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		token := mintEnvToken(t, true, time.Now().Add(time.Hour))
		t.Setenv(TokenEnv, token)
		t.Setenv("CI_SERVER_URL", "http://gitlab.other.example.com")
		opts := f.options()
		opts.RequireAttribution = true

		_, err := Obtain(t.Context(), opts)
		require.ErrorIs(t, err, ErrBuildAttributionRequired)
		require.NotContains(t, err.Error(), token)
		assert.Empty(t, f.Recorded())
		assert.Empty(t, f.warnings)
	})

	t.Run("a host that can't be checked", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, mintEnvToken(t, true, time.Now().Add(time.Hour)))
		opts := f.options()
		opts.BareClient = func() (*api.Client, error) { return nil, errors.New("bad proxy") }

		out, err := Obtain(t.Context(), opts)
		require.NoError(t, err)

		assert.False(t, out.IDTokenPresented)
		assert.Len(t, f.warnings, 1)
		assert.Len(t, f.Recorded(), 1)
	})
}

func TestObtain_SkipsAnUnusableTokenFromTheEnvironment(t *testing.T) {
	jwtToken := mintEnvToken(t, true, time.Now().Add(time.Hour))

	tests := []struct {
		name  string
		token string
	}{
		{name: "newline in a value that is not a JWT", token: "opaque\nvalue"},
		{name: "newline inside a JWT segment", token: insertAt(jwtToken, 10, "\n")},
		{name: "a JWT whose claims cannot be decoded", token: mintStringExpToken()},
		{name: "leading space", token: " opaque-value"},
		{name: "trailing space", token: "opaque-value "},
		{name: "non-ASCII byte", token: "opaque-valué"},
	}

	for _, tc := range tests {
		for _, strict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/strict=%t", tc.name, strict), func(t *testing.T) {
				f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
				t.Setenv(TokenEnv, tc.token)
				opts := f.options()
				opts.RequireAttribution = strict

				out, err := Obtain(t.Context(), opts)
				require.NoError(t, err)

				assert.True(t, out.IDTokenPresented)
				require.Len(t, f.Recorded(), 1)
				assert.Equal(t, "Bearer "+testIDToken, f.Recorded()[0].Header.Get("Authorization"))
				require.Len(t, f.warnings, 1)
				assert.Contains(t, f.warnings[0], TokenEnv)
				assert.Contains(t, f.warnings[0], "not a usable token")
				assert.NotContains(t, f.warnings[0], "expired")
				assert.NotContains(t, f.warnings[0], tc.token)
			})
		}
	}

	t.Run("the expired warning has other wording", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, mintEnvToken(t, true, time.Now().Add(-time.Hour)))

		_, err := Obtain(t.Context(), f.options())
		require.NoError(t, err)

		require.Len(t, f.warnings, 1)
		assert.Contains(t, f.warnings[0], "expired")
		assert.NotContains(t, f.warnings[0], "not a usable token")
		assert.NotContains(t, f.warnings[0], "Exchanging")
	})

	t.Run("a printable value that is not a JWT is still used", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		t.Setenv(TokenEnv, "opaque-value")

		out, err := Obtain(t.Context(), f.options())
		require.NoError(t, err)

		assert.False(t, out.IDTokenPresented)
		assert.Equal(t, "opaque-value", out.Result.Token)
		assert.Empty(t, f.Recorded())
		assert.Empty(t, f.warnings)
	})
}

func TestObtain_InvalidRequireBuildAttributionBeatsTheTokenFromTheEnvironment(t *testing.T) {
	f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
	t.Setenv(TokenEnv, mintEnvToken(t, true, time.Now().Add(time.Hour)))
	t.Setenv(RequireBuildAttributionEnv, "yes")

	out, err := Obtain(t.Context(), f.options())

	require.ErrorIs(t, err, ErrInvalidRequireBuildAttribution)
	assert.Nil(t, out.Result)
	assert.Empty(t, f.Recorded())
	assert.Empty(t, f.warnings)
}
