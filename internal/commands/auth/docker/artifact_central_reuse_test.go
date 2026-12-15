//go:build !integration

package docker

import (
	"bytes"
	"cmp"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

func TestPick(t *testing.T) {
	envPlain := &artifactcentral.ExchangeResult{Token: "env"}
	envAttributed := &artifactcentral.ExchangeResult{Token: "env", BuildAttribution: true}
	cachedPlain := &artifactcentral.ExchangeResult{Token: "cached"}
	cachedAttributed := &artifactcentral.ExchangeResult{Token: "cached", BuildAttribution: true}

	tests := []struct {
		name   string
		env    *artifactcentral.ExchangeResult
		cached *artifactcentral.ExchangeResult
		strict bool
		want   *artifactcentral.ExchangeResult
	}{
		{name: "nothing"},
		{name: "strict, nothing", strict: true},
		{name: "an attributed environment token", env: envAttributed, want: envAttributed},
		{name: "strict, an attributed environment token", env: envAttributed, strict: true, want: envAttributed},
		{name: "an attributed environment token wins over an attributed cache entry", env: envAttributed, cached: cachedAttributed, want: envAttributed},
		{name: "an attributed environment token wins over an unattributed cache entry", env: envAttributed, cached: cachedPlain, want: envAttributed},
		{name: "an unattributed environment token", env: envPlain, want: envPlain},
		{name: "strict, an unattributed environment token", env: envPlain, strict: true},
		{name: "an unattributed environment token wins over an unattributed cache entry", env: envPlain, cached: cachedPlain, want: envPlain},
		{name: "strict, an unattributed environment token and an unattributed cache entry", env: envPlain, cached: cachedPlain, strict: true},
		{name: "an attributed cache entry wins over an unattributed environment token", env: envPlain, cached: cachedAttributed, want: cachedAttributed},
		{name: "strict, an attributed cache entry wins over an unattributed environment token", env: envPlain, cached: cachedAttributed, strict: true, want: cachedAttributed},
		{name: "an unattributed cache entry", cached: cachedPlain, want: cachedPlain},
		{name: "strict, an unattributed cache entry", cached: cachedPlain, strict: true},
		{name: "an attributed cache entry", cached: cachedAttributed, want: cachedAttributed},
		{name: "strict, an attributed cache entry", cached: cachedAttributed, strict: true, want: cachedAttributed},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := pick(tc.env, tc.cached, tc.strict)

			if tc.want == nil {
				assert.Nil(t, got)
				return
			}
			assert.Same(t, tc.want, got)
		})
	}
}

func TestHelper_cachedToken(t *testing.T) {
	const registry = "registry.gitlab.example.com"
	hourAway := time.Now().Add(time.Hour).Truncate(time.Second)

	tests := []struct {
		name          string
		jobID         string
		ciServerURL   string
		noEntry       bool
		entryRegistry string
		attributed    bool
		wantToken     string
	}{
		{name: "a hit", jobID: "42", wantToken: "cached"},
		{name: "a hit carries the attribution", jobID: "42", attributed: true, wantToken: "cached"},
		{name: "a miss for another job", jobID: "43"},
		{name: "a miss for another registry", jobID: "42", entryRegistry: "other.example.com"},
		{name: "no CI_JOB_ID ignores the cache", jobID: ""},
		{name: "nothing cached", jobID: "42", noEntry: true},
		{name: "another instance ignores the cache", jobID: "42", ciServerURL: "http://gitlab.other.example.com"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tokenexchangetest.ClearJobEnv(t)
			ciServerURL := tc.ciServerURL
			if ciServerURL == "" {
				ciServerURL = "http://gitlab.example.com"
			}
			t.Setenv("CI_SERVER_URL", ciServerURL)
			t.Setenv("CI_JOB_ID", tc.jobID)
			cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    artifact_central_domains: ` + registry + `
`)
			cacheDir := filepath.Join(t.TempDir(), "tokens")
			if !tc.noEntry {
				entryRegistry := cmp.Or(tc.entryRegistry, registry)
				require.NoError(t, artifactcentral.NewTokenCache(cacheDir).Put(entryRegistry, "42", &artifactcentral.ExchangeResult{Token: "cached", ExpiresAt: hourAway, BuildAttribution: tc.attributed}))
			}

			got := (&Helper{cfg: cfg, cacheDir: cacheDir}).cachedToken("gitlab.example.com", registry, time.Now())

			if tc.wantToken == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.wantToken, got.Token)
			assert.Equal(t, tc.attributed, got.BuildAttribution)
			assert.True(t, got.ExpiresAt.Equal(hourAway))
		})
	}
}

func TestHelper_envToken(t *testing.T) {
	now := time.Now().Truncate(time.Second)

	tests := []struct {
		name  string
		token string
		want  bool
	}{
		{name: "an hour left", token: mintToken(t, now.Add(time.Hour)), want: true},
		{name: "just beyond the margin", token: mintToken(t, now.Add(artifactcentral.CacheReuseMargin+time.Second)), want: true},
		{name: "exactly at the margin", token: mintToken(t, now.Add(artifactcentral.CacheReuseMargin))},
		{name: "inside the margin", token: mintToken(t, now.Add(30*time.Second))},
		{name: "expired", token: mintToken(t, now.Add(-time.Hour))},
		{name: "an opaque token has no known expiry", token: "opaque-token", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tokenexchangetest.ClearJobEnv(t)
			t.Setenv("CI_SERVER_URL", "http://gitlab.example.com")
			t.Setenv(artifactcentral.TokenEnv, tc.token)
			cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    artifact_central_domains: registry.gitlab.example.com
`)

			got := (&Helper{cfg: cfg}).envToken("gitlab.example.com", now)

			if !tc.want {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.token, got.Token)
		})
	}
}

const reuseTestRegistry = "registry.gitlab.example.com"

type reuseOpts struct {
	exchangeStatus int
	failOnRequest  bool
	requireValue   string
	envToken       string
	cached         *artifactcentral.ExchangeResult
	ciServerURL    string
	container      bool
}

type reuseFixture struct {
	helper    *Helper
	exchanged string
	count     *atomic.Int32
	errOut    *bytes.Buffer
}

func newReuseFixture(t *testing.T, o reuseOpts) *reuseFixture {
	t.Helper()

	tokenexchangetest.ClearJobEnv(t)
	exchanged := mintToken(t, time.Now().Add(time.Hour))
	srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if o.failOnRequest {
			t.Errorf("unexpected request to %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		assert.Equal(t, "/api/v4/token_exchange", r.URL.Path)
		status := cmp.Or(o.exchangeStatus, http.StatusOK)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"token":"` + exchanged + `"}`))
		}
	})
	containerDomains := ""
	if o.container {
		containerDomains = "container_registry_domains: " + reuseTestRegistry
	}
	cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    user: user1
    token: token1
    artifact_central_domains: ` + reuseTestRegistry + `
    ` + containerDomains + `
    api_host: ` + apiHost(t, srv) + `
    api_protocol: http
`)
	t.Setenv("CI_SERVER_URL", cmp.Or(o.ciServerURL, srv.URL))
	t.Setenv("CI_JOB_ID", "42")
	if o.requireValue != "" {
		t.Setenv(artifactcentral.RequireBuildAttributionEnv, o.requireValue)
	}
	if o.envToken != "" {
		t.Setenv(artifactcentral.TokenEnv, o.envToken)
	}
	cacheDir := filepath.Join(t.TempDir(), "tokens")
	if o.cached != nil {
		require.NoError(t, artifactcentral.NewTokenCache(cacheDir).Put(reuseTestRegistry, "42", o.cached))
	}
	ios, _, _, errOut := cmdtest.TestIOStreams()
	return &reuseFixture{
		helper:    &Helper{cfg: cfg, io: ios, cacheDir: cacheDir},
		exchanged: exchanged,
		count:     count,
		errOut:    errOut,
	}
}

func TestHelper_getArtifactRegistryToken_TokenChoice(t *testing.T) {
	soon := time.Now().Add(5 * time.Minute)
	claims := jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(soon),
	}
	attributedEnv := tokenexchangetest.MakeJWTWithJob(t, claims)
	plainEnv := tokenexchangetest.MakeJWT(t, claims)
	insideMarginEnv := tokenexchangetest.MakeJWTWithJob(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(artifactcentral.CacheReuseMargin / 2)),
	})
	cachedSoon := &artifactcentral.ExchangeResult{Token: "cached", ExpiresAt: soon, BuildAttribution: true}
	cachedPlainSoon := &artifactcentral.ExchangeResult{Token: "cached", ExpiresAt: soon}

	tests := []struct {
		name          string
		opts          reuseOpts
		wantToken     string
		wantExchanges int32
		wantErr       string
	}{
		{name: "nothing to reuse is exchanged", wantToken: "exchanged", wantExchanges: 1},
		{
			name:      "an attributed environment token with minutes left is reused",
			opts:      reuseOpts{envToken: attributedEnv},
			wantToken: "env",
		},
		{
			name:      "an unattributed environment token with minutes left is reused",
			opts:      reuseOpts{envToken: plainEnv},
			wantToken: "env",
		},
		{
			name:      "an attributed cached token with minutes left is reused",
			opts:      reuseOpts{cached: cachedSoon},
			wantToken: "cached",
		},
		{
			name:      "an unattributed cached token with minutes left is reused",
			opts:      reuseOpts{cached: cachedPlainSoon},
			wantToken: "cached",
		},
		{
			name:      "an attributed cached token wins over an unattributed environment token",
			opts:      reuseOpts{envToken: plainEnv, cached: cachedSoon},
			wantToken: "cached",
		},
		{
			name:      "an environment token inside the reuse margin is exchanged",
			opts:      reuseOpts{envToken: insideMarginEnv},
			wantToken: "exchanged", wantExchanges: 1,
		},
		{
			name:      "strict, an attributed environment token with minutes left is reused",
			opts:      reuseOpts{requireValue: "true", envToken: attributedEnv},
			wantToken: "env",
		},
		{
			name:          "a failed exchange is an error",
			opts:          reuseOpts{exchangeStatus: http.StatusUnauthorized, envToken: insideMarginEnv},
			wantExchanges: 1,
			wantErr:       "failed to get Artifact Central token",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newReuseFixture(t, tc.opts)

			user, token, err := f.helper.getArtifactRegistryToken(t.Context(), reuseTestRegistry)

			assert.Equal(t, tc.wantExchanges, f.count.Load())
			assert.Empty(t, f.errOut.String())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				var noFallback *noFallbackError
				assert.NotErrorAs(t, err, &noFallback)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "__token__", user)
			want := map[string]string{"exchanged": f.exchanged, "env": tc.opts.envToken, "cached": "cached"}[tc.wantToken]
			assert.Equal(t, want, token)
		})
	}
}

func TestHelper_getArtifactRegistryToken_StrictInsideTheReuseMarginFailsWithoutExchanging(t *testing.T) {
	envToken := tokenexchangetest.MakeJWTWithJob(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(artifactcentral.CacheReuseMargin / 2)),
	})
	f := newReuseFixture(t, reuseOpts{requireValue: "true", envToken: envToken, failOnRequest: true})

	_, _, err := f.helper.getArtifactRegistryToken(t.Context(), reuseTestRegistry)

	require.ErrorIs(t, err, artifactcentral.ErrBuildAttributionRequired)
	require.ErrorContains(t, err, "no attributed token for this job")
	var noFallback *noFallbackError
	require.ErrorAs(t, err, &noFallback)
	assert.Zero(t, f.count.Load())
}

func TestHelper_Get_FallsBackToContainerRegistryCredentialsWhenTheExchangeFails(t *testing.T) {
	f := newReuseFixture(t, reuseOpts{exchangeStatus: http.StatusUnauthorized, container: true})

	user, token, err := f.helper.Get(reuseTestRegistry)

	require.NoError(t, err)
	assert.Equal(t, "user1", user)
	assert.Equal(t, "token1", token)
	assert.Contains(t, f.errOut.String(), "falling back")
}

func TestHelper_getArtifactRegistryToken_IgnoresTheTokensOfAnotherInstance(t *testing.T) {
	opts := reuseOpts{
		ciServerURL: "http://gitlab.other.example.com",
		envToken:    mintToken(t, time.Now().Add(time.Hour)),
		cached:      &artifactcentral.ExchangeResult{Token: "cached", ExpiresAt: time.Now().Add(time.Hour), BuildAttribution: true},
	}

	t.Run("not strict, the token is exchanged", func(t *testing.T) {
		f := newReuseFixture(t, opts)

		_, token, err := f.helper.getArtifactRegistryToken(t.Context(), reuseTestRegistry)

		require.NoError(t, err)
		assert.Equal(t, f.exchanged, token)
		assert.EqualValues(t, 1, f.count.Load())
	})

	t.Run("strict, there is no attributed token", func(t *testing.T) {
		opts.requireValue = "true"
		f := newReuseFixture(t, opts)

		_, _, err := f.helper.getArtifactRegistryToken(t.Context(), reuseTestRegistry)

		require.ErrorIs(t, err, artifactcentral.ErrBuildAttributionRequired)
		require.ErrorContains(t, err, "build attribution is only available for the CI_SERVER_URL instance, and it belongs to gitlab.example.com")
		assert.NotContains(t, err.Error(), "glab artifact-central login")
		var noFallback *noFallbackError
		require.ErrorAs(t, err, &noFallback)
		assert.Zero(t, f.count.Load())
	})
}

func TestHelper_getArtifactRegistryToken_ReadsNoCacheWhenTheEnvironmentHoldsAnAttributedToken(t *testing.T) {
	envToken := tokenexchangetest.MakeJWTWithJob(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	})
	f := newReuseFixture(t, reuseOpts{envToken: envToken})
	cacheDir := t.TempDir()
	unreadable := filepath.Join(cacheDir, strings.Repeat("0", 64)+".json")
	require.NoError(t, os.WriteFile(unreadable, []byte("not json"), 0o600))
	f.helper.cacheDir = cacheDir

	_, token, err := f.helper.getArtifactRegistryToken(t.Context(), reuseTestRegistry)

	require.NoError(t, err)
	assert.Equal(t, envToken, token)
	assert.Zero(t, f.count.Load())
	assert.FileExists(t, unreadable)
}

func TestHelper_getArtifactRegistryToken_UsesTheDefaultCacheDirectory(t *testing.T) {
	tokenexchangetest.ClearJobEnv(t)
	cacheHome := t.TempDir()
	t.Setenv("HOME", cacheHome)
	t.Setenv("USERPROFILE", cacheHome)
	t.Setenv("CI_SERVER_URL", "http://gitlab.example.com")
	t.Setenv("CI_JOB_ID", "42")
	dir, err := artifactcentral.DefaultTokenCacheDir()
	require.NoError(t, err)
	require.NoError(t, artifactcentral.NewTokenCache(dir).Put(reuseTestRegistry, "42", &artifactcentral.ExchangeResult{Token: "cached", ExpiresAt: time.Now().Add(time.Hour)}))
	cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    artifact_central_domains: ` + reuseTestRegistry + `
`)

	helper := Helper{cfg: cfg}
	_, token, err := helper.getArtifactRegistryToken(t.Context(), reuseTestRegistry)

	require.NoError(t, err)
	assert.Equal(t, "cached", token)
}

func mintToken(t *testing.T, expiresAt time.Time) string {
	t.Helper()

	return tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(expiresAt),
	})
}

func TestHelper_StrictAttributionMiss(t *testing.T) {
	strict := reuseOpts{requireValue: "true", failOnRequest: true}
	keyringLocked := func(f *reuseFixture) {
		f.helper.cfg = failingConfig{Config: f.helper.cfg, failKey: "artifact_central_domains", err: errors.New("keyring is locked")}
	}
	wantStrictError := func(t *testing.T, err error) {
		t.Helper()

		require.ErrorIs(t, err, artifactcentral.ErrBuildAttributionRequired)
		assert.Contains(t, err.Error(), "no attributed token for this job (ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION=true)")
		assert.Contains(t, err.Error(), "run `glab artifact-central login --docker --registry "+reuseTestRegistry+"` in this job")
	}

	t.Run("an artifact-registry-only domain", func(t *testing.T) {
		f := newReuseFixture(t, strict)

		user, token, err := f.helper.Get(reuseTestRegistry)

		wantStrictError(t, err)
		assert.Empty(t, user)
		assert.Empty(t, token)
	})

	t.Run("a dual-listed domain does not fall back to stored credentials", func(t *testing.T) {
		opts := strict
		opts.container = true
		f := newReuseFixture(t, opts)

		user, token, err := f.helper.Get(reuseTestRegistry)

		wantStrictError(t, err)
		assert.Empty(t, user)
		assert.Empty(t, token)
		assert.NotContains(t, f.errOut.String(), "falling back")
	})

	t.Run("a cache hit still works", func(t *testing.T) {
		opts := strict
		opts.container = true
		opts.cached = &artifactcentral.ExchangeResult{Token: "cached", ExpiresAt: time.Now().Add(time.Hour), BuildAttribution: true}
		f := newReuseFixture(t, opts)

		user, token, err := f.helper.Get(reuseTestRegistry)

		require.NoError(t, err)
		assert.Equal(t, "__token__", user)
		assert.Equal(t, "cached", token)
	})

	t.Run("a registry that is not Artifact Central still falls back", func(t *testing.T) {
		const other = "registry.unrelated.example.com"
		f := newReuseFixture(t, strict)
		f.helper.cfg = config.NewFromString(`
---
hosts:
  gitlab.example.com:
    user: user1
    token: token1
    container_registry_domains: ` + other + `
`)

		user, token, err := f.helper.Get(other)

		require.NoError(t, err)
		assert.Equal(t, "user1", user)
		assert.Equal(t, "token1", token)
	})

	t.Run("not strict, a config that cannot be read falls back to stored credentials", func(t *testing.T) {
		f := newReuseFixture(t, reuseOpts{failOnRequest: true, container: true})
		keyringLocked(f)

		user, token, err := f.helper.Get(reuseTestRegistry)

		require.NoError(t, err)
		assert.Equal(t, "user1", user)
		assert.Equal(t, "token1", token)
	})

	failures := []struct {
		name         string
		requireValue string
		unreadable   bool
		wantInvalid  bool
		wantContains string
	}{
		{name: "an invalid value", requireValue: "yes", wantInvalid: true, wantContains: `got "yes"`},
		{name: "a config that cannot be read", requireValue: "true", unreadable: true, wantContains: "keyring is locked"},
		{name: "an invalid value and a config that cannot be read", requireValue: "yes", unreadable: true, wantInvalid: true, wantContains: "keyring is locked"},
	}
	for _, tc := range failures {
		t.Run(tc.name+" does not fall back to stored credentials or a cached token", func(t *testing.T) {
			opts := strict
			opts.requireValue = tc.requireValue
			opts.container = true
			opts.cached = &artifactcentral.ExchangeResult{Token: "cached", ExpiresAt: time.Now().Add(time.Hour), BuildAttribution: true}
			f := newReuseFixture(t, opts)
			if tc.unreadable {
				keyringLocked(f)
			}

			user, token, err := f.helper.Get(reuseTestRegistry)

			require.ErrorContains(t, err, tc.wantContains)
			if tc.wantInvalid {
				require.ErrorIs(t, err, artifactcentral.ErrInvalidRequireBuildAttribution)
			}
			assert.Empty(t, user)
			assert.Empty(t, token)
			assert.NotContains(t, f.errOut.String(), "falling back")
		})
	}
}
