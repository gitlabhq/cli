//go:build !integration

package artifactcentral

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

const (
	testIDToken  = "id-token-for-tests"
	testJobToken = "job-token-for-tests"
	testPAT      = "pat-for-tests"
)

type fakeExchange struct {
	*tokenexchangetest.JobServer

	cfg      config.Config
	warnings []string
}

func newFakeExchange(t *testing.T, idStatus, jobStatus int) *fakeExchange {
	t.Helper()

	f := &fakeExchange{JobServer: tokenexchangetest.NewJobServer(t, idStatus, jobStatus)}
	t.Setenv("GITLAB_TOKEN", "")
	t.Setenv("GITLAB_ACCESS_TOKEN", "")
	t.Setenv(IDTokenEnv, testIDToken)
	t.Setenv("CI_JOB_TOKEN", testJobToken)

	f.cfg = config.NewBlankConfig()
	require.NoError(t, f.cfg.Set(f.Host, "api_protocol", "http"))
	require.NoError(t, f.cfg.Set(f.Host, "token", testPAT))

	return f
}

func (f *fakeExchange) options() Options {
	return Options{
		BareClient: func() (*api.Client, error) {
			return NewBareClient(f.Host, f.cfg, "glab-test")
		},
		Legacy: func() (*api.Client, error) {
			return api.NewClientFromConfig(f.Host, f.cfg, false, "glab-test")
		},
		LegacyDuration: 15 * time.Minute,
		Warn:           func(msg string) { f.warnings = append(f.warnings, msg) },
	}
}

func assertNoSecrets(t *testing.T, err error, warnings []string) {
	t.Helper()

	var texts []string
	if err != nil {
		texts = append(texts, err.Error())
	}
	texts = append(texts, warnings...)
	for _, text := range texts {
		assert.NotContains(t, text, testIDToken)
		assert.NotContains(t, text, testJobToken)
		assert.NotContains(t, text, testPAT)
	}
}

func TestObtain_PresentsIDToken(t *testing.T) {
	f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
	t.Setenv("CI_JOB_TIMEOUT", "3600")
	t.Setenv("GITLAB_TOKEN", "env-pat-for-tests")

	out, err := Obtain(t.Context(), f.options())
	require.NoError(t, err)

	require.Len(t, f.Recorded(), 1)
	got := f.Recorded()[0]
	assert.Equal(t, "Bearer "+testIDToken, got.Header.Get("Authorization"))
	assert.Empty(t, got.Header.Get("Private-Token"))
	assert.Empty(t, got.Header.Get("Job-Token"))
	assert.Equal(t, wireRequest{Audience: "gitlab-artifact-registry", ExpiresIn: 3600}, got.Body)

	assert.True(t, out.IDTokenPresented)
	assert.True(t, out.FromJob)
	assert.True(t, out.Result.BuildAttribution)
	assert.NotEmpty(t, out.Result.Token)
	assert.Empty(t, f.warnings)
}

func TestObtain_Duration(t *testing.T) {
	tests := []struct {
		name        string
		jobTimeout  string
		duration    time.Duration
		durationSet bool
		wantSeconds int
	}{
		{name: "job timeout", jobTimeout: "900", wantSeconds: 900},
		{name: "job timeout of one second", jobTimeout: "1", wantSeconds: 1},
		{name: "unset", jobTimeout: "", wantSeconds: 43200},
		{name: "zero", jobTimeout: "0", wantSeconds: 43200},
		{name: "not a number", jobTimeout: "abc", wantSeconds: 43200},
		{name: "negative", jobTimeout: "-5", wantSeconds: 43200},
		{name: "signed", jobTimeout: "+5", wantSeconds: 43200},
		{name: "decimal", jobTimeout: "1.5", wantSeconds: 43200},
		{name: "twelve hours", jobTimeout: "43200", wantSeconds: 43200},
		{name: "over the limit", jobTimeout: "50000", wantSeconds: 43200},
		{name: "overflow", jobTimeout: "99999999999999999999999", wantSeconds: 43200},
		{name: "explicit duration wins", jobTimeout: "900", duration: 2 * time.Minute, durationSet: true, wantSeconds: 120},
		{name: "explicit duration without a job timeout", duration: time.Hour, durationSet: true, wantSeconds: 3600},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			t.Setenv("CI_JOB_TIMEOUT", tc.jobTimeout)
			opts := f.options()
			opts.Duration = tc.duration
			opts.DurationSet = tc.durationSet

			_, err := Obtain(t.Context(), opts)
			require.NoError(t, err)

			require.Len(t, f.Recorded(), 1)
			assert.Equal(t, tc.wantSeconds, f.Recorded()[0].Body.ExpiresIn)
		})
	}
}

func TestObtain_RejectsInvalidExplicitDuration(t *testing.T) {
	f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
	opts := f.options()
	opts.Duration = 13 * time.Hour
	opts.DurationSet = true

	_, err := Obtain(t.Context(), opts)
	require.ErrorContains(t, err, "duration must be between")
	assert.Empty(t, f.Recorded())
}

func TestObtain_FallsBackToJobToken(t *testing.T) {
	for _, status := range []int{
		http.StatusUnauthorized,
		http.StatusBadRequest,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusTooManyRequests,
	} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := newFakeExchange(t, status, http.StatusCreated)
			t.Setenv("CI_JOB_TIMEOUT", "1800")
			t.Setenv("GITLAB_TOKEN", "env-pat-for-tests")

			out, err := Obtain(t.Context(), f.options())
			require.NoError(t, err)

			// The client retries a 429 before the exchange gives up on the ID token.
			requests := f.Recorded()
			require.GreaterOrEqual(t, len(requests), 2)
			if status != http.StatusTooManyRequests {
				require.Len(t, requests, 2)
			}
			first, second := requests[0], requests[len(requests)-1]
			for _, idRequest := range requests[:len(requests)-1] {
				assert.Equal(t, "Bearer "+testIDToken, idRequest.Header.Get("Authorization"))
			}
			assert.Equal(t, testJobToken, second.Header.Get("Job-Token"))
			assert.Empty(t, second.Header.Get("Authorization"))
			assert.Empty(t, second.Header.Get("Private-Token"))
			assert.Equal(t, 1800, second.Body.ExpiresIn)
			assert.Equal(t, first.Body, second.Body)

			assert.True(t, out.IDTokenPresented)
			assert.True(t, out.FromJob)
			assert.False(t, out.Result.BuildAttribution)

			require.Len(t, f.warnings, 1)
			assert.Contains(t, f.warnings[0], "ID token exchange failed (")
			assert.Contains(t, f.warnings[0], "Using CI_JOB_TOKEN: the token has no build attribution.")
			assert.Contains(t, f.warnings[0], "--require-build-attribution")
			assert.Contains(t, f.warnings[0], RequireBuildAttributionEnv+` to "true"`)
			assertNoSecrets(t, nil, f.warnings)
		})
	}
}

func TestObtain_ExchangedTokenWithoutBuildAttribution(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			plain := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
				Issuer:    "https://gitlab.example.com",
				Subject:   "gid://gitlab/User/1",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			})
			var jobTokenRequests atomic.Int32
			srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Job-Token") != "" {
					jobTokenRequests.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"token":"` + plain + `"}`))
			})
			tokenexchangetest.ClearJobEnv(t)
			t.Setenv(IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_TOKEN", testJobToken)
			t.Setenv("CI_SERVER_URL", srv.URL)
			host := strings.TrimPrefix(srv.URL, "http://")
			cfg := config.NewBlankConfig()
			require.NoError(t, cfg.Set(host, "api_protocol", "http"))
			var warnings []string

			out, err := Obtain(t.Context(), Options{
				BareClient: func() (*api.Client, error) {
					return NewBareClient(host, cfg, "glab-test")
				},
				RequireAttribution: strict,
				Warn:               func(msg string) { warnings = append(warnings, msg) },
			})

			assert.EqualValues(t, 1, count.Load())
			assert.Zero(t, jobTokenRequests.Load())
			assert.True(t, out.IDTokenPresented)
			assert.Empty(t, warnings)
			assertNoSecrets(t, err, warnings)
			if strict {
				require.ErrorIs(t, err, ErrBuildAttributionRequired)
				require.ErrorContains(t, err, "the exchanged token carries no build attribution")
				assert.Nil(t, out.Result)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, plain, out.Result.Token)
			assert.False(t, out.Result.BuildAttribution)
		})
	}
}

func TestObtain_CancelledContextDoesNotFallBack(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				cancel()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"401 Unauthorized"}`))
			})
			tokenexchangetest.ClearJobEnv(t)
			t.Setenv(IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_TOKEN", testJobToken)
			t.Setenv("CI_SERVER_URL", srv.URL)
			host := strings.TrimPrefix(srv.URL, "http://")
			cfg := config.NewBlankConfig()
			require.NoError(t, cfg.Set(host, "api_protocol", "http"))
			var warnings []string

			out, err := Obtain(ctx, Options{
				BareClient: func() (*api.Client, error) {
					return NewBareClient(host, cfg, "glab-test")
				},
				RequireAttribution: strict,
				Warn:               func(msg string) { warnings = append(warnings, msg) },
			})

			require.Error(t, err)
			require.NotErrorIs(t, err, ErrBuildAttributionRequired)
			assert.Nil(t, out.Result)
			assert.EqualValues(t, 1, count.Load())
			assert.Empty(t, warnings)
			assertNoSecrets(t, err, warnings)
		})
	}
}

func TestObtain_MultipleOrganizations(t *testing.T) {
	t.Run("on the ID token attempt", func(t *testing.T) {
		for _, strict := range []bool{false, true} {
			t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
				f := newFakeExchange(t, http.StatusConflict, http.StatusCreated)
				opts := f.options()
				opts.RequireAttribution = strict

				_, err := Obtain(t.Context(), opts)
				require.ErrorIs(t, err, ErrMultipleOrganizations)
				require.NotErrorIs(t, err, ErrBuildAttributionRequired)
				require.ErrorContains(t, err, "https://gitlab.com/gitlab-org/gitlab/-/work_items/636235")

				assert.Len(t, f.Recorded(), 1)
				assert.Empty(t, f.warnings)
				assertNoSecrets(t, err, f.warnings)
			})
		}
	})

	t.Run("on the fallback", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusUnauthorized, http.StatusConflict)

		_, err := Obtain(t.Context(), f.options())
		require.ErrorIs(t, err, ErrMultipleOrganizations)

		assert.Len(t, f.Recorded(), 2)
		assert.Len(t, f.warnings, 1)
		assertNoSecrets(t, err, f.warnings)
	})
}

func TestObtain_FallbackRefusesRedirectToAnotherHost(t *testing.T) {
	f := newFakeExchange(t, http.StatusUnauthorized, http.StatusCreated)
	other, otherRequests := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	f.RedirectJobToken(other.URL + "/api/v4/token_exchange")

	out, err := Obtain(t.Context(), f.options())

	assert.Zero(t, otherRequests.Load())
	require.ErrorContains(t, err, "CI_JOB_TOKEN exchange failed")
	require.ErrorContains(t, err, "refusing to follow the 307 redirect")
	require.ErrorContains(t, err, other.URL+"/api/v4/token_exchange")
	assert.Len(t, f.Recorded(), 2)
	assert.True(t, out.IDTokenPresented)
	assert.Nil(t, out.Result)
	assertNoSecrets(t, err, f.warnings)
}

func TestObtain_FallbackFailures(t *testing.T) {
	t.Run("the job token is refused", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusUnauthorized, http.StatusForbidden)

		out, err := Obtain(t.Context(), f.options())
		require.ErrorContains(t, err, "CI_JOB_TOKEN exchange failed")
		require.NotErrorIs(t, err, ErrMultipleOrganizations)
		assert.True(t, out.IDTokenPresented)
		assert.Nil(t, out.Result)
		assert.Len(t, f.Recorded(), 2)
		assertNoSecrets(t, err, f.warnings)
	})

	t.Run("the job token is empty", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusUnauthorized, http.StatusCreated)
		t.Setenv("CI_JOB_TOKEN", "")

		out, err := Obtain(t.Context(), f.options())
		require.ErrorContains(t, err, "CI_JOB_TOKEN is not set")
		var errResp *gitlab.ErrorResponse
		require.ErrorAs(t, err, &errResp)
		assert.True(t, errResp.HasStatusCode(http.StatusUnauthorized))
		assert.True(t, out.IDTokenPresented)
		assert.Len(t, f.Recorded(), 1)
		assert.Empty(t, f.warnings)
		assertNoSecrets(t, err, f.warnings)
	})
}

func TestObtain_RequireBuildAttribution(t *testing.T) {
	tests := []struct {
		name       string
		flag       bool
		env        string
		wantStrict bool
	}{
		{name: "flag", flag: true, wantStrict: true},
		{name: "env true", env: "true", wantStrict: true},
		{name: "env false", env: "false"},
		{name: "env empty"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeExchange(t, http.StatusUnauthorized, http.StatusCreated)
			t.Setenv(RequireBuildAttributionEnv, tc.env)
			opts := f.options()
			opts.RequireAttribution = tc.flag

			out, err := Obtain(t.Context(), opts)

			if !tc.wantStrict {
				require.NoError(t, err)
				assert.Len(t, f.Recorded(), 2)
				assert.Len(t, f.warnings, 1)
				assert.False(t, out.Result.BuildAttribution)
				return
			}
			require.ErrorIs(t, err, ErrBuildAttributionRequired)
			require.NotErrorIs(t, err, ErrMultipleOrganizations)
			assert.True(t, out.IDTokenPresented)
			assert.Len(t, f.Recorded(), 1)
			assert.Empty(t, f.warnings)
			assertNoSecrets(t, err, f.warnings)
		})
	}
}

func TestObtain_RejectsInvalidRequireBuildAttribution(t *testing.T) {
	for _, env := range []string{"1", "True", "TRUE", "yes", " true", "true "} {
		for _, flag := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q flag=%t", env, flag), func(t *testing.T) {
				f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
				t.Setenv(RequireBuildAttributionEnv, env)
				opts := f.options()
				opts.RequireAttribution = flag

				out, err := Obtain(t.Context(), opts)

				require.ErrorIs(t, err, ErrInvalidRequireBuildAttribution)
				require.ErrorContains(t, err, fmt.Sprintf("got %q", env))
				require.NotNil(t, out)
				assert.False(t, out.IDTokenPresented)
				assert.Nil(t, out.Result)
				assert.Empty(t, f.Recorded())
				assert.Empty(t, f.warnings)
				assertNoSecrets(t, err, f.warnings)
			})
		}
	}
}

func TestObtain_StrictWithoutIDToken(t *testing.T) {
	tests := []struct {
		name string
		flag bool
		env  string
	}{
		{name: "flag", flag: true},
		{name: "env", env: "true"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			t.Setenv(IDTokenEnv, "")
			t.Setenv(RequireBuildAttributionEnv, tc.env)
			opts := f.options()
			opts.RequireAttribution = tc.flag

			out, err := Obtain(t.Context(), opts)
			require.ErrorIs(t, err, ErrBuildAttributionRequired)
			require.ErrorContains(t, err, IDTokenEnv)
			assert.False(t, out.IDTokenPresented)
			assert.Empty(t, f.Recorded())
			assert.Empty(t, f.warnings)
		})
	}
}

func TestObtain_WithoutIDTokenKeepsTheLegacyPath(t *testing.T) {
	f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
	t.Setenv(IDTokenEnv, "")
	opts := f.options()
	opts.BareClient = func() (*api.Client, error) {
		t.Error("the unauthenticated client must not be built without an ID token")
		return nil, errors.New("unexpected call")
	}
	opts.LegacyDuration = 7 * time.Minute
	opts.Duration = time.Minute
	opts.DurationSet = true

	out, err := Obtain(t.Context(), opts)
	require.NoError(t, err)

	require.Len(t, f.Recorded(), 1)
	got := f.Recorded()[0]
	assert.Equal(t, testPAT, got.Header.Get("Private-Token"))
	assert.Empty(t, got.Header.Get("Authorization"))
	assert.Equal(t, 420, got.Body.ExpiresIn)
	assert.False(t, out.IDTokenPresented)
	assert.False(t, out.FromJob)
	assert.False(t, out.Result.BuildAttribution)
	assert.Empty(t, f.warnings)
}

func TestObtain_WithoutIDTokenMarksAFailedExchange(t *testing.T) {
	f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
	t.Setenv(IDTokenEnv, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	cfg := config.NewBlankConfig()
	require.NoError(t, cfg.Set(u.Host, "api_protocol", "http"))
	require.NoError(t, cfg.Set(u.Host, "token", testPAT))
	opts := f.options()
	opts.Legacy = func() (*api.Client, error) {
		return api.NewClientFromConfig(u.Host, cfg, false, "glab-test")
	}

	_, err = Obtain(t.Context(), opts)

	var exchangeErr *LegacyExchangeError
	require.ErrorAs(t, err, &exchangeErr)
	assert.Equal(t, exchangeErr.Err.Error(), err.Error())
}

func TestObtain_OnlyTheExchangeWithoutIDTokenIsMarked(t *testing.T) {
	f := newFakeExchange(t, http.StatusConflict, http.StatusCreated)

	_, err := Obtain(t.Context(), f.options())

	require.ErrorIs(t, err, ErrMultipleOrganizations)
	var exchangeErr *LegacyExchangeError
	assert.NotErrorAs(t, err, &exchangeErr)
}

func TestObtain_WithoutIDTokenPassesLegacyErrorsThrough(t *testing.T) {
	f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
	t.Setenv(IDTokenEnv, "")
	wantErr := errors.New("no stored token")
	opts := f.options()
	opts.Legacy = func() (*api.Client, error) { return nil, wantErr }

	_, err := Obtain(t.Context(), opts)
	assert.Equal(t, wantErr, err)
}

func TestObtain_PresentsIDTokenToCIServerURLScheme(t *testing.T) {
	tests := []struct {
		name     string
		rootPath string
		wantPath string
	}{
		{name: "http", wantPath: "/api/v4/token_exchange"},
		{name: "relative URL root", rootPath: "/gitlab", wantPath: "/gitlab/api/v4/token_exchange"},
		{name: "relative URL root with a trailing slash", rootPath: "/gitlab/", wantPath: "/gitlab/api/v4/token_exchange"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			t.Setenv("CI_SERVER_URL", f.Server.URL+tc.rootPath)
			f.cfg = config.NewBlankConfig()
			require.NoError(t, f.cfg.Set(f.Host, "token", testPAT))
			opts := f.options()
			opts.RequireAttribution = true

			out, err := Obtain(t.Context(), opts)
			require.NoError(t, err)

			require.Len(t, f.Recorded(), 1)
			got := f.Recorded()[0]
			assert.Equal(t, tc.wantPath, got.Path)
			assert.Equal(t, "Bearer "+testIDToken, got.Header.Get("Authorization"))
			assert.True(t, out.IDTokenPresented)
			assert.True(t, out.Result.BuildAttribution)
			assert.Empty(t, f.warnings)
		})
	}
}

func TestObtain_DoesNotPresentIDTokenBeyondCIServerURL(t *testing.T) {
	tests := []struct {
		name     string
		hostname string
		apiHost  string
	}{
		{name: "another hostname", hostname: "other.example.com"},
		{name: "api_host elsewhere", apiHost: "other.example.com"},
	}

	for _, tc := range tests {
		for _, strict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/strict=%t", tc.name, strict), func(t *testing.T) {
				f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
				hostname := cmp.Or(tc.hostname, f.Host)
				bareCfg := config.NewBlankConfig()
				require.NoError(t, bareCfg.Set(hostname, "token", testPAT))
				if tc.apiHost != "" {
					require.NoError(t, bareCfg.Set(hostname, "api_host", tc.apiHost))
				}
				opts := f.options()
				opts.BareClient = func() (*api.Client, error) {
					return NewBareClient(hostname, bareCfg, "glab-test")
				}
				opts.RequireAttribution = strict

				out, err := Obtain(t.Context(), opts)

				for _, req := range f.Recorded() {
					assert.Empty(t, req.Header.Get("Authorization"))
				}
				assert.False(t, out.IDTokenPresented)
				assertNoSecrets(t, err, f.warnings)
				if strict {
					require.ErrorIs(t, err, ErrBuildAttributionRequired)
					require.ErrorContains(t, err, "applies only to the CI_SERVER_URL instance")
					assert.Empty(t, f.Recorded())
					return
				}
				require.NoError(t, err)
				require.Len(t, f.warnings, 1)
				assert.Contains(t, f.warnings[0], "applies only to the CI_SERVER_URL instance")
			})
		}
	}
}

func TestObtain_ExplicitAPIProtocolThatDiffersFromCIServerURL(t *testing.T) {
	tests := []struct {
		name        string
		ciServerURL string
		apiProtocol string
	}{
		{name: "https over an http CI_SERVER_URL", apiProtocol: "https"},
		{name: "http over an https CI_SERVER_URL", ciServerURL: "https://%s", apiProtocol: "http"},
		{name: "an invalid value", apiProtocol: "ftp"},
	}

	for _, tc := range tests {
		for _, strict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/strict=%t", tc.name, strict), func(t *testing.T) {
				f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
				if tc.ciServerURL != "" {
					t.Setenv("CI_SERVER_URL", fmt.Sprintf(tc.ciServerURL, f.Host))
				}
				legacyCfg := f.cfg
				bareCfg := config.NewBlankConfig()
				require.NoError(t, bareCfg.Set(f.Host, "api_protocol", tc.apiProtocol))
				opts := f.options()
				opts.BareClient = func() (*api.Client, error) {
					return NewBareClient(f.Host, bareCfg, "glab-test")
				}
				opts.Legacy = func() (*api.Client, error) {
					return api.NewClientFromConfig(f.Host, legacyCfg, false, "glab-test")
				}
				opts.RequireAttribution = strict

				out, err := Obtain(t.Context(), opts)

				for _, req := range f.Recorded() {
					assert.Empty(t, req.Header.Get("Authorization"))
				}
				assert.False(t, out.IDTokenPresented)
				assertNoSecrets(t, err, f.warnings)
				if strict {
					require.ErrorIs(t, err, ErrBuildAttributionRequired)
					require.ErrorContains(t, err, "applies only to the CI_SERVER_URL instance")
					assert.Empty(t, f.Recorded())
					return
				}
				require.NoError(t, err)
				require.Len(t, f.warnings, 1)
				assert.Contains(t, f.warnings[0], "applies only to the CI_SERVER_URL instance")
				require.Len(t, f.Recorded(), 1)
				assert.Equal(t, testPAT, f.Recorded()[0].Header.Get("Private-Token"))
			})
		}
	}
}

func TestObtain_EnvTokenWithExplicitAPIProtocolThatDiffersFromCIServerURL(t *testing.T) {
	tests := []struct {
		name        string
		ciServerURL string
		apiProtocol string
	}{
		{name: "https over an http CI_SERVER_URL", apiProtocol: "https"},
		{name: "http over an https CI_SERVER_URL", ciServerURL: "https://%s", apiProtocol: "http"},
		{name: "an invalid value", apiProtocol: "ftp"},
		{name: "https over an http CI_SERVER_URL under a relative URL root", ciServerURL: "http://%s/gitlab", apiProtocol: "https"},
	}

	for _, tc := range tests {
		for _, strict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/strict=%t", tc.name, strict), func(t *testing.T) {
				f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
				if tc.ciServerURL != "" {
					t.Setenv("CI_SERVER_URL", fmt.Sprintf(tc.ciServerURL, f.Host))
				}
				token := mintEnvToken(t, true, time.Now().Add(time.Hour))
				t.Setenv(TokenEnv, token)
				bareCfg := config.NewBlankConfig()
				require.NoError(t, bareCfg.Set(f.Host, "api_protocol", tc.apiProtocol))
				opts := f.options()
				opts.BareClient = func() (*api.Client, error) {
					return NewBareClient(f.Host, bareCfg, "glab-test")
				}
				opts.RequireAttribution = strict

				out, err := Obtain(t.Context(), opts)
				require.NoError(t, err)

				assert.Equal(t, token, out.Result.Token)
				assert.True(t, out.Result.BuildAttribution)
				assert.False(t, out.IDTokenPresented)
				assert.Empty(t, f.Recorded())
				assert.Empty(t, f.warnings)
			})
		}
	}
}

func TestObtain_EnvTokenIsRefusedForAnotherInstanceDespiteAnExplicitAPIProtocol(t *testing.T) {
	tests := []struct {
		name        string
		ciServerURL string
		apiProtocol string
	}{
		{name: "another host", ciServerURL: "https://gitlab.other.example.com", apiProtocol: "https"},
		{name: "another port", ciServerURL: "http://127.0.0.1:1", apiProtocol: "https"},
		{name: "another path", ciServerURL: "http://%s/gitlab", apiProtocol: "ftp"},
	}

	for _, tc := range tests {
		for _, strict := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/strict=%t", tc.name, strict), func(t *testing.T) {
				f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
				t.Setenv("CI_SERVER_URL", strings.ReplaceAll(tc.ciServerURL, "%s", f.Host))
				token := mintEnvToken(t, true, time.Now().Add(time.Hour))
				t.Setenv(TokenEnv, token)
				bareCfg := config.NewBlankConfig()
				require.NoError(t, bareCfg.Set(f.Host, "api_protocol", tc.apiProtocol))
				opts := f.options()
				opts.BareClient = func() (*api.Client, error) {
					return NewBareClient(f.Host, bareCfg, "glab-test")
				}
				opts.RequireAttribution = strict

				out, err := Obtain(t.Context(), opts)

				assert.False(t, out.IDTokenPresented)
				for _, req := range f.Recorded() {
					assert.Empty(t, req.Header.Get("Authorization"))
				}
				if strict {
					require.ErrorIs(t, err, ErrBuildAttributionRequired)
					require.ErrorContains(t, err, "applies only to the CI_SERVER_URL instance")
					assert.NotContains(t, err.Error(), token)
					assert.Empty(t, f.Recorded())
					return
				}
				require.NoError(t, err)
				assert.NotEqual(t, token, out.Result.Token)
				require.Len(t, f.warnings, 1)
				assert.Contains(t, f.warnings[0], TokenEnv)
				assert.Contains(t, f.warnings[0], "applies only to the CI_SERVER_URL instance")
				assert.NotContains(t, f.warnings[0], token)
			})
		}
	}
}

func TestObtain_HostThatIsNotCIServerURL(t *testing.T) {
	tests := []struct {
		name        string
		ciServerURL string
	}{
		{name: "another host", ciServerURL: "http://gitlab.other.example.com"},
		{name: "CI_SERVER_URL unset", ciServerURL: ""},
		{name: "CI_SERVER_URL is not a URL", ciServerURL: "://"},
		{name: "CI_SERVER_URL is words", ciServerURL: "not a url"},
		{name: "CI_SERVER_URL without a scheme", ciServerURL: "gitlab.example.com"},
	}

	for _, tc := range tests {
		t.Run(tc.name+"/not strict", func(t *testing.T) {
			f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			t.Setenv("CI_SERVER_URL", tc.ciServerURL)
			opts := f.options()
			opts.LegacyDuration = 7 * time.Minute

			out, err := Obtain(t.Context(), opts)
			require.NoError(t, err)

			require.Len(t, f.Recorded(), 1)
			got := f.Recorded()[0]
			assert.Empty(t, got.Header.Get("Authorization"))
			assert.Equal(t, testPAT, got.Header.Get("Private-Token"))
			assert.Equal(t, 420, got.Body.ExpiresIn)
			assert.False(t, out.IDTokenPresented)
			assert.False(t, out.FromJob)
			require.Len(t, f.warnings, 1)
			assert.Contains(t, f.warnings[0], "CI_SERVER_URL")
			assertNoSecrets(t, nil, f.warnings)
		})

		t.Run(tc.name+"/strict", func(t *testing.T) {
			f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			t.Setenv("CI_SERVER_URL", tc.ciServerURL)
			opts := f.options()
			opts.RequireAttribution = true

			out, err := Obtain(t.Context(), opts)
			require.ErrorIs(t, err, ErrBuildAttributionRequired)
			require.ErrorContains(t, err, "CI_SERVER_URL")
			assert.False(t, out.IDTokenPresented)
			assert.Empty(t, f.Recorded())
			assert.Empty(t, f.warnings)
			assertNoSecrets(t, err, f.warnings)
		})
	}
}

func TestObtain_BareClientFailure(t *testing.T) {
	buildErr := errors.New("bad proxy")

	t.Run("not strict", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		opts := f.options()
		opts.BareClient = func() (*api.Client, error) { return nil, buildErr }

		out, err := Obtain(t.Context(), opts)
		require.NoError(t, err)
		assert.False(t, out.IDTokenPresented)
		require.Len(t, f.Recorded(), 1)
		assert.Empty(t, f.Recorded()[0].Header.Get("Authorization"))
		assert.Len(t, f.warnings, 1)
	})

	t.Run("strict", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		opts := f.options()
		opts.BareClient = func() (*api.Client, error) { return nil, buildErr }
		opts.RequireAttribution = true

		_, err := Obtain(t.Context(), opts)
		require.ErrorIs(t, err, ErrBuildAttributionRequired)
		require.ErrorIs(t, err, buildErr)
		assert.Empty(t, f.Recorded())
	})
}

func TestObtain_BareClientFailureWordingDiffersFromAHostMismatch(t *testing.T) {
	buildErr := errors.New("bad proxy")
	const (
		buildWording    = "could not build the client"
		mismatchWording = "applies only to the CI_SERVER_URL instance"
	)

	for _, withEnvToken := range []bool{false, true} {
		t.Run(fmt.Sprintf("warning/env token=%t", withEnvToken), func(t *testing.T) {
			build := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			mismatch := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
			t.Setenv("CI_SERVER_URL", "http://gitlab.other.example.com")
			if withEnvToken {
				t.Setenv(TokenEnv, mintEnvToken(t, true, time.Now().Add(time.Hour)))
			}

			buildOpts := build.options()
			buildOpts.BareClient = func() (*api.Client, error) { return nil, buildErr }
			_, err := Obtain(t.Context(), buildOpts)
			require.NoError(t, err)
			_, err = Obtain(t.Context(), mismatch.options())
			require.NoError(t, err)

			require.Len(t, build.warnings, 1)
			assert.Contains(t, build.warnings[0], buildWording)
			assert.Contains(t, build.warnings[0], "CI_SERVER_URL")
			assert.NotContains(t, build.warnings[0], mismatchWording)
			require.Len(t, mismatch.warnings, 1)
			assert.Contains(t, mismatch.warnings[0], mismatchWording)
			assert.NotContains(t, mismatch.warnings[0], buildWording)
		})
	}

	t.Run("strict error", func(t *testing.T) {
		f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)
		opts := f.options()
		opts.BareClient = func() (*api.Client, error) { return nil, buildErr }
		opts.RequireAttribution = true

		_, err := Obtain(t.Context(), opts)
		require.ErrorIs(t, err, ErrBuildAttributionRequired)
		require.ErrorIs(t, err, buildErr)
		assert.Contains(t, err.Error(), buildWording)
		assert.NotContains(t, err.Error(), mismatchWording)

		t.Setenv("CI_SERVER_URL", "http://gitlab.other.example.com")
		opts = f.options()
		opts.RequireAttribution = true
		_, err = Obtain(t.Context(), opts)
		require.ErrorIs(t, err, ErrBuildAttributionRequired)
		assert.Contains(t, err.Error(), mismatchWording)
		assert.NotContains(t, err.Error(), buildWording)
	})
}

func TestSameServer(t *testing.T) {
	tests := []struct {
		name        string
		baseURL     string
		ciServerURL string
		want        bool
	}{
		{name: "identical", baseURL: "https://gitlab.example.com/api/v4/", ciServerURL: "https://gitlab.example.com", want: true},
		{name: "trailing slash in CI_SERVER_URL", baseURL: "https://gitlab.example.com/api/v4/", ciServerURL: "https://gitlab.example.com/", want: true},
		{name: "no trailing slash in the base URL", baseURL: "https://gitlab.example.com/api/v4", ciServerURL: "https://gitlab.example.com", want: true},
		{name: "host case", baseURL: "https://GitLab.Example.com/api/v4/", ciServerURL: "https://gitlab.example.COM", want: true},
		{name: "explicit default https port", baseURL: "https://gitlab.example.com:443/api/v4/", ciServerURL: "https://gitlab.example.com", want: true},
		{name: "explicit default http port", baseURL: "http://gitlab.example.com/api/v4/", ciServerURL: "http://gitlab.example.com:80", want: true},
		{name: "same non-default port", baseURL: "http://127.0.0.1:8080/api/v4/", ciServerURL: "http://127.0.0.1:8080", want: true},
		{name: "relative URL root", baseURL: "https://example.com/gitlab/api/v4/", ciServerURL: "https://example.com/gitlab/", want: true},
		{name: "another host", baseURL: "https://gitlab.com/api/v4/", ciServerURL: "https://gitlab.example.com", want: false},
		{name: "another port", baseURL: "http://127.0.0.1:8080/api/v4/", ciServerURL: "http://127.0.0.1:8081", want: false},
		{name: "another scheme", baseURL: "http://gitlab.example.com/api/v4/", ciServerURL: "https://gitlab.example.com", want: false},
		{name: "http port on https", baseURL: "https://gitlab.example.com:80/api/v4/", ciServerURL: "https://gitlab.example.com", want: false},
		{name: "another path", baseURL: "https://example.com/api/v4/", ciServerURL: "https://example.com/gitlab", want: false},
		{name: "empty CI_SERVER_URL", baseURL: "https://gitlab.example.com/api/v4/", ciServerURL: "", want: false},
		{name: "CI_SERVER_URL without a host", baseURL: "https://gitlab.example.com/api/v4/", ciServerURL: "/gitlab", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base, err := url.Parse(tc.baseURL)
			require.NoError(t, err)

			assert.Equal(t, tc.want, sameServer(base, tc.ciServerURL))
		})
	}
}

func TestSameServerIgnoringScheme(t *testing.T) {
	tests := []struct {
		name        string
		baseURL     string
		ciServerURL string
		want        bool
	}{
		{name: "identical", baseURL: "https://gitlab.example.com/api/v4/", ciServerURL: "https://gitlab.example.com", want: true},
		{name: "https over http", baseURL: "https://gitlab.example.com/api/v4/", ciServerURL: "http://gitlab.example.com", want: true},
		{name: "http over https", baseURL: "http://gitlab.example.com/api/v4/", ciServerURL: "https://gitlab.example.com", want: true},
		{name: "an invalid scheme", baseURL: "ftp://gitlab.example.com/api/v4/", ciServerURL: "https://gitlab.example.com", want: true},
		{name: "another scheme and a non-default port", baseURL: "https://127.0.0.1:8080/api/v4/", ciServerURL: "http://127.0.0.1:8080", want: true},
		{name: "another scheme and a relative URL root", baseURL: "https://example.com/gitlab/api/v4/", ciServerURL: "http://example.com/gitlab/", want: true},
		{name: "another scheme with a default port spelled out", baseURL: "https://gitlab.example.com:443/api/v4/", ciServerURL: "http://gitlab.example.com", want: true},
		{name: "another host", baseURL: "https://gitlab.com/api/v4/", ciServerURL: "http://gitlab.example.com", want: false},
		{name: "another host with the same scheme", baseURL: "https://gitlab.com/api/v4/", ciServerURL: "https://gitlab.example.com", want: false},
		{name: "another port", baseURL: "https://127.0.0.1:8080/api/v4/", ciServerURL: "http://127.0.0.1:8081", want: false},
		{name: "another port with the same scheme", baseURL: "http://127.0.0.1:8080/api/v4/", ciServerURL: "http://127.0.0.1:8081", want: false},
		{name: "a port on one side only", baseURL: "https://gitlab.example.com:8080/api/v4/", ciServerURL: "http://gitlab.example.com", want: false},
		{name: "another path", baseURL: "https://example.com/api/v4/", ciServerURL: "http://example.com/gitlab", want: false},
		{name: "another path with the same scheme", baseURL: "http://example.com/api/v4/", ciServerURL: "http://example.com/gitlab", want: false},
		{name: "empty CI_SERVER_URL", baseURL: "https://gitlab.example.com/api/v4/", ciServerURL: "", want: false},
		{name: "CI_SERVER_URL without a host", baseURL: "https://gitlab.example.com/api/v4/", ciServerURL: "/gitlab", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base, err := url.Parse(tc.baseURL)
			require.NoError(t, err)

			assert.Equal(t, tc.want, sameServerIgnoringScheme(base, tc.ciServerURL))
		})
	}
}

func TestJobDuration(t *testing.T) {
	tests := []struct {
		jobTimeout string
		want       time.Duration
	}{
		{jobTimeout: "", want: 12 * time.Hour},
		{jobTimeout: "600", want: 10 * time.Minute},
		{jobTimeout: "43199", want: 43199 * time.Second},
		{jobTimeout: "43200", want: 12 * time.Hour},
		{jobTimeout: "43201", want: 12 * time.Hour},
		{jobTimeout: "0", want: 12 * time.Hour},
		{jobTimeout: "99999999999", want: 12 * time.Hour},
		{jobTimeout: "1h", want: 12 * time.Hour},
		{jobTimeout: " 600", want: 12 * time.Hour},
	}

	for _, tc := range tests {
		t.Run(tc.jobTimeout, func(t *testing.T) {
			t.Setenv("CI_JOB_TIMEOUT", tc.jobTimeout)

			assert.Equal(t, tc.want, JobDuration())
		})
	}
}

func TestDefaultHostname(t *testing.T) {
	tests := []struct {
		name        string
		idToken     string
		envToken    string
		ciServerURL string
		want        string
	}{
		{name: "ID token and CI_SERVER_URL", idToken: testIDToken, ciServerURL: "https://gitlab.example.com", want: "gitlab.example.com"},
		{name: "keeps the port", idToken: testIDToken, ciServerURL: "http://gitlab.example.com:8080/", want: "gitlab.example.com:8080"},
		{name: "ignores the path", idToken: testIDToken, ciServerURL: "https://example.com/gitlab", want: "example.com"},
		{name: "ARTIFACT_CENTRAL_TOKEN without an ID token", envToken: "opaque-value", ciServerURL: "https://gitlab.example.com", want: "gitlab.example.com"},
		{name: "ARTIFACT_CENTRAL_TOKEN and CI_SERVER_URL unset", envToken: "opaque-value", want: "fallback.example.com"},
		{name: "no ID token", ciServerURL: "https://gitlab.example.com", want: "fallback.example.com"},
		{name: "CI_SERVER_URL unset", idToken: testIDToken, want: "fallback.example.com"},
		{name: "CI_SERVER_URL without a host", idToken: testIDToken, ciServerURL: "gitlab.example.com", want: "fallback.example.com"},
		{name: "CI_SERVER_URL is not a URL", idToken: testIDToken, ciServerURL: "://", want: "fallback.example.com"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(IDTokenEnv, tc.idToken)
			t.Setenv(TokenEnv, tc.envToken)
			t.Setenv("CI_SERVER_URL", tc.ciServerURL)

			assert.Equal(t, tc.want, DefaultHostname("fallback.example.com"))
		})
	}
}

func TestNewBareClient(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "env-pat-for-tests")
	t.Setenv("GITLAB_ACCESS_TOKEN", "")

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Private-Token"))
		assert.Empty(t, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	host := strings.TrimPrefix(srv.URL, "https://")
	cfg := config.NewBlankConfig()
	require.NoError(t, cfg.Set(host, "token", testPAT))

	get := func(t *testing.T, client *api.Client) error {
		t.Helper()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
		require.NoError(t, err)
		resp, err := client.HTTPClient().Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}

	t.Run("trusts CI_SERVER_TLS_CA_FILE", func(t *testing.T) {
		caPath := filepath.Join(t.TempDir(), "ca.pem")
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
		require.NoError(t, os.WriteFile(caPath, pemBytes, 0o600))
		t.Setenv("CI_SERVER_TLS_CA_FILE", caPath)

		client, err := NewBareClient(host, cfg, "glab-test")
		require.NoError(t, err)

		require.NoError(t, get(t, client))
	})

	t.Run("an unreadable CI_SERVER_TLS_CA_FILE leaves the system pool", func(t *testing.T) {
		t.Setenv("CI_SERVER_TLS_CA_FILE", filepath.Join(t.TempDir(), "missing.pem"))

		client, err := NewBareClient(host, cfg, "glab-test")
		require.NoError(t, err)

		require.ErrorContains(t, get(t, client), "certificate")
	})

	t.Run("sends no credential of its own", func(t *testing.T) {
		t.Setenv("CI_SERVER_TLS_CA_FILE", "")

		client, err := NewBareClient(host, cfg, "glab-test")
		require.NoError(t, err)

		_, _, err = client.AuthSource().Header(t.Context())
		require.ErrorContains(t, err, "unauthenticated")
	})
}

func TestNewBareClient_BaseURL(t *testing.T) {
	const host = "gitlab.example.com"

	tests := []struct {
		name        string
		host        string
		ciServerURL string
		apiHost     string
		apiProtocol string
		env         map[string]string
		want        string
	}{
		{name: "CI_SERVER_URL unset", ciServerURL: "", want: "https://gitlab.example.com/api/v4/"},
		{name: "https", ciServerURL: "https://gitlab.example.com", want: "https://gitlab.example.com/api/v4/"},
		{name: "http", ciServerURL: "http://gitlab.example.com", want: "http://gitlab.example.com/api/v4/"},
		{name: "http with a port", host: "gitlab.example.com:8080", ciServerURL: "http://gitlab.example.com:8080", want: "http://gitlab.example.com:8080/api/v4/"},
		{name: "relative URL root", ciServerURL: "https://gitlab.example.com/gitlab", want: "https://gitlab.example.com/gitlab/api/v4/"},
		{name: "relative URL root with a trailing slash", ciServerURL: "https://gitlab.example.com/gitlab/", want: "https://gitlab.example.com/gitlab/api/v4/"},
		{name: "http and relative URL root", ciServerURL: "http://gitlab.example.com/a/b", want: "http://gitlab.example.com/a/b/api/v4/"},
		{name: "host case", ciServerURL: "http://GitLab.Example.com", want: "http://GitLab.Example.com/api/v4/"},
		{name: "drops credentials, query and fragment", ciServerURL: "http://user:secret@gitlab.example.com/gitlab?x=1#y", want: "http://gitlab.example.com/gitlab/api/v4/"},
		{name: "api_host is the host", apiHost: host, ciServerURL: "http://gitlab.example.com", want: "http://gitlab.example.com/api/v4/"},
		{name: "another host", host: "other.example.com", ciServerURL: "http://gitlab.example.com", want: "https://other.example.com/api/v4/"},
		{name: "another port", ciServerURL: "http://gitlab.example.com:8080", want: "https://gitlab.example.com/api/v4/"},
		{name: "api_host elsewhere", apiHost: "other.example.com", ciServerURL: "http://gitlab.example.com", want: "https://other.example.com/api/v4/"},
		{name: "not a URL", ciServerURL: "://", want: "https://gitlab.example.com/api/v4/"},
		{name: "words", ciServerURL: "not a url", want: "https://gitlab.example.com/api/v4/"},
		{name: "host only", ciServerURL: "gitlab.example.com", want: "https://gitlab.example.com/api/v4/"},
		{name: "host and port only", host: "gitlab.example.com:8080", ciServerURL: "gitlab.example.com:8080", want: "https://gitlab.example.com:8080/api/v4/"},
		{name: "scheme-relative", ciServerURL: "//gitlab.example.com", want: "https://gitlab.example.com/api/v4/"},
		{name: "path only", ciServerURL: "/gitlab", want: "https://gitlab.example.com/api/v4/"},
		{name: "api_protocol https over an http CI_SERVER_URL", ciServerURL: "http://gitlab.example.com", apiProtocol: "https", want: "https://gitlab.example.com/api/v4/"},
		{name: "api_protocol http over an https CI_SERVER_URL", ciServerURL: "https://gitlab.example.com", apiProtocol: "http", want: "http://gitlab.example.com/api/v4/"},
		{name: "api_protocol http with an http CI_SERVER_URL", ciServerURL: "http://gitlab.example.com", apiProtocol: "http", want: "http://gitlab.example.com/api/v4/"},
		{name: "api_protocol https with an https CI_SERVER_URL", ciServerURL: "https://gitlab.example.com", apiProtocol: "https", want: "https://gitlab.example.com/api/v4/"},
		{name: "api_protocol and a relative URL root", ciServerURL: "http://gitlab.example.com/gitlab/", apiProtocol: "https", want: "https://gitlab.example.com/gitlab/api/v4/"},
		{name: "api_protocol keeps the port", host: "gitlab.example.com:8080", ciServerURL: "http://gitlab.example.com:8080", apiProtocol: "https", want: "https://gitlab.example.com:8080/api/v4/"},
		{name: "api_protocol is invalid", ciServerURL: "https://gitlab.example.com", apiProtocol: "ftp", want: "ftp://gitlab.example.com/api/v4/"},
		{name: "api_protocol in upper case over an https CI_SERVER_URL under a relative URL root", ciServerURL: "https://gitlab.example.com/gitlab", apiProtocol: "HTTPS", want: "https://gitlab.example.com/gitlab/api/v4/"},
		{name: "api_protocol in upper case over an http CI_SERVER_URL", ciServerURL: "http://gitlab.example.com/gitlab", apiProtocol: "HTTP", want: "http://gitlab.example.com/gitlab/api/v4/"},
		{name: "api_protocol in upper case over another CI_SERVER_URL scheme", ciServerURL: "http://gitlab.example.com/gitlab", apiProtocol: "HTTPS", want: "https://gitlab.example.com/gitlab/api/v4/"},
		{name: "api_protocol in mixed case", ciServerURL: "http://gitlab.example.com/gitlab", apiProtocol: "Https", want: "https://gitlab.example.com/gitlab/api/v4/"},
		{name: "api_protocol in upper case is invalid", ciServerURL: "https://gitlab.example.com/gitlab", apiProtocol: "FTP", want: "ftp://gitlab.example.com/api/v4/"},
		{name: "api_protocol with another host", host: "other.example.com", ciServerURL: "http://gitlab.example.com", apiProtocol: "http", want: "http://other.example.com/api/v4/"},
		{name: "api_protocol with api_host elsewhere", apiHost: "other.example.com", ciServerURL: "http://gitlab.example.com", apiProtocol: "https", want: "https://other.example.com/api/v4/"},
		{
			name: "GLAB_API_PROTOCOL", ciServerURL: "http://gitlab.example.com",
			env:  map[string]string{"GLAB_API_PROTOCOL": "https"},
			want: "https://gitlab.example.com/api/v4/",
		},
		{
			name: "GLAB_API_PROTOCOL in upper case under a relative URL root", ciServerURL: "https://gitlab.example.com/gitlab",
			env:  map[string]string{"GLAB_API_PROTOCOL": "HTTPS"},
			want: "https://gitlab.example.com/gitlab/api/v4/",
		},
		{
			name: "CI_SERVER_PROTOCOL without CI auto-login", ciServerURL: "http://gitlab.example.com",
			env:  map[string]string{"CI_SERVER_PROTOCOL": "https"},
			want: "http://gitlab.example.com/api/v4/",
		},
		{
			name: "CI auto-login with the CI_SERVER_URL scheme", ciServerURL: "http://gitlab.example.com",
			env:  map[string]string{"GLAB_ENABLE_CI_AUTOLOGIN": "true", "GITLAB_CI": "true", "CI_SERVER_PROTOCOL": "http"},
			want: "http://gitlab.example.com/api/v4/",
		},
		{
			name: "CI auto-login with CI_SERVER_PROTOCOL set to https", ciServerURL: "http://gitlab.example.com",
			env:  map[string]string{"GLAB_ENABLE_CI_AUTOLOGIN": "true", "GITLAB_CI": "true", "CI_SERVER_PROTOCOL": "https"},
			want: "https://gitlab.example.com/api/v4/",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CI_SERVER_URL", tc.ciServerURL)
			for _, name := range []string{"GLAB_API_PROTOCOL", "API_PROTOCOL", "CI_SERVER_PROTOCOL", "GLAB_ENABLE_CI_AUTOLOGIN", "GITLAB_CI"} {
				t.Setenv(name, "")
			}
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			clientHost := cmp.Or(tc.host, host)
			cfg := config.NewBlankConfig()
			if tc.apiHost != "" {
				require.NoError(t, cfg.Set(clientHost, "api_host", tc.apiHost))
			}
			if tc.apiProtocol != "" {
				require.NoError(t, cfg.Set(clientHost, "api_protocol", tc.apiProtocol))
			}

			client, err := NewBareClient(clientHost, cfg, "glab-test")
			require.NoError(t, err)

			assert.Equal(t, tc.want, client.Lab().BaseURL().String())
		})
	}
}

func TestRequireAttribution(t *testing.T) {
	tests := []struct {
		name string
		flag bool
		env  string
		want bool
	}{
		{name: "neither"},
		{name: "flag", flag: true, want: true},
		{name: "environment true", env: "true", want: true},
		{name: "environment true and flag", flag: true, env: "true", want: true},
		{name: "environment false", env: "false"},
		{name: "environment false and flag", flag: true, env: "false", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(RequireBuildAttributionEnv, tc.env)

			got, err := RequireAttribution(tc.flag)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRequireAttribution_RejectsOtherValues(t *testing.T) {
	for _, env := range []string{"1", "0", "True", "TRUE", "False", "yes", " true", "true ", "t"} {
		for _, flag := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q flag=%t", env, flag), func(t *testing.T) {
				t.Setenv(RequireBuildAttributionEnv, env)

				got, err := RequireAttribution(flag)
				require.ErrorIs(t, err, ErrInvalidRequireBuildAttribution)
				require.ErrorContains(t, err, fmt.Sprintf("%s must be \"true\" or \"false\", got %q", RequireBuildAttributionEnv, env))
				assert.False(t, got)
			})
		}
	}
}

func TestHasIDToken(t *testing.T) {
	t.Setenv(IDTokenEnv, "")
	assert.False(t, HasIDToken())

	t.Setenv(IDTokenEnv, testIDToken)
	assert.True(t, HasIDToken())
}

func TestHasJobCredentials(t *testing.T) {
	tests := []struct {
		name     string
		idToken  string
		envToken string
		want     bool
	}{
		{name: "neither"},
		{name: "ID token", idToken: testIDToken, want: true},
		{name: "token from the template", envToken: "template-token", want: true},
		{name: "both", idToken: testIDToken, envToken: "template-token", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(IDTokenEnv, tc.idToken)
			t.Setenv(TokenEnv, tc.envToken)

			assert.Equal(t, tc.want, HasJobCredentials())
		})
	}
}

func TestOutcome_MarshalJSON(t *testing.T) {
	t.Run("keeps IDTokenPresented and redacts the token", func(t *testing.T) {
		out := Outcome{Result: &ExchangeResult{Token: testIDToken}, IDTokenPresented: true}

		data, err := json.Marshal(out)
		require.NoError(t, err)

		assert.JSONEq(t, `{"Result":{"token":"REDACTED","expires_at":"0001-01-01T00:00:00Z","issuer":"","subject":"","audience":"","build_attribution":false},"IDTokenPresented":true,"FromJob":false}`, string(data))
		assert.NotContains(t, string(data), testIDToken)
	})

	t.Run("does not panic without a result", func(t *testing.T) {
		data, err := json.Marshal(&Outcome{IDTokenPresented: true})
		require.NoError(t, err)

		assert.JSONEq(t, `{"Result":null,"IDTokenPresented":true,"FromJob":false}`, string(data))
	})
}
