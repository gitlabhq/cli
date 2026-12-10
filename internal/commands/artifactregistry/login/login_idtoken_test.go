//go:build !integration

package login

import (
	"fmt"
	"net/http"
	"os"
	"strings"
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

const (
	testIDToken  = "id-token-for-tests"
	testJobToken = "job-token-for-tests"
)

func clearJobEnv(t *testing.T) {
	t.Helper()

	tokenexchangetest.ClearJobEnv(t)
}

func invalidRequireBuildAttribution(value string) string {
	return fmt.Sprintf("%s must be \"true\" or \"false\", got %q", artifactregistry.RequireBuildAttributionEnv, value)
}

// writerExec runs the command with a config that reaches the server over http.
// A request without Authorization or Job-Token comes from the legacy client.
func writerExec(t *testing.T, s *tokenexchangetest.JobServer, defaultHostname string, legacyHosts *[]string) cmdtest.CmdExecFunc {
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

func requireWrittenToken(t *testing.T, flag, home, want string) {
	t.Helper()

	got, err := os.ReadFile(writerPaths[flag](home))
	require.NoError(t, err, "%s must write its own file", flag)
	assert.Contains(t, string(got), want, "%s must write the exchanged token", flag)
}

func requireNothingWritten(t *testing.T, home string) {
	t.Helper()

	for flag, path := range writerPaths {
		_, err := os.Stat(path(home))
		assert.ErrorIs(t, err, os.ErrNotExist, "%s must write nothing", flag)
	}
}

func TestLogin_Writers_PresentIDToken(t *testing.T) {
	for flag := range writerPaths {
		t.Run(flag, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			home := t.TempDir()
			setHome(t, home)
			t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_TIMEOUT", "3600")
			t.Setenv("CI_JOB_ID", "42")
			t.Setenv("GITLAB_TOKEN", "env-credential")

			var legacyHosts []string
			out, err := writerExec(t, s, "unrelated.example.com", &legacyHosts)(flag + " --registry https://ar.example.com")
			require.NoError(t, err)

			require.Len(t, s.Recorded(), 1)
			got := s.Recorded()[0]
			assert.Equal(t, "Bearer "+testIDToken, got.Header.Get("Authorization"))
			assert.Empty(t, got.Header.Get("Private-Token"))
			assert.Empty(t, got.Header.Get("Job-Token"))
			assert.Equal(t, 3600, got.Body.ExpiresIn)
			assert.Empty(t, legacyHosts, "the legacy client must not be built")

			requireWrittenToken(t, flag, home, s.IDJWT)
			assert.Empty(t, out.ErrBuf.String())
			assert.NotContains(t, out.OutBuf.String(), testIDToken)
			assert.NoDirExists(t, jobTokenCacheDir(t), "only --docker caches the token")
		})
	}
}

func TestLogin_Writers_ExplicitDurationWinsOverTheJobTimeout(t *testing.T) {
	s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
	setHome(t, t.TempDir())
	t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
	t.Setenv("CI_JOB_TIMEOUT", "3600")

	_, err := writerExec(t, s, "unrelated.example.com", nil)("--npm --registry https://ar.example.com --duration 2h")
	require.NoError(t, err)

	require.Len(t, s.Recorded(), 1)
	assert.Equal(t, 7200, s.Recorded()[0].Body.ExpiresIn)
}

func TestLogin_Writers_FallBackToJobToken(t *testing.T) {
	for flag := range writerPaths {
		t.Run(flag, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusUnauthorized, http.StatusCreated)
			home := t.TempDir()
			setHome(t, home)
			t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_TOKEN", testJobToken)
			t.Setenv("GITLAB_TOKEN", "env-credential")

			out, err := writerExec(t, s, "unrelated.example.com", nil)(flag + " --registry https://ar.example.com")
			require.NoError(t, err)

			require.Len(t, s.Recorded(), 2)
			assert.Equal(t, testJobToken, s.Recorded()[1].Header.Get("Job-Token"))
			requireWrittenToken(t, flag, home, s.PlainJWT)

			assert.Equal(t, 1, strings.Count(out.ErrBuf.String(), "ID token exchange failed"))
			assert.NotContains(t, out.ErrBuf.String(), testIDToken)
			assert.NotContains(t, out.ErrBuf.String(), testJobToken)
			assert.NotContains(t, out.OutBuf.String(), "ID token exchange failed")
		})
	}
}

func TestLogin_Writers_Failures(t *testing.T) {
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
		{name: "strict by flag", args: "--require-build-attribution", env: idAndJob, idStatus: http.StatusUnauthorized, jobStatus: http.StatusCreated, wantErr: "build attribution is required", wantRequests: 1},
		{name: "strict by environment", env: map[string]string{artifactregistry.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken, artifactregistry.RequireBuildAttributionEnv: "true"}, idStatus: http.StatusUnauthorized, jobStatus: http.StatusCreated, wantErr: "build attribution is required", wantRequests: 1},
		{name: "invalid environment value", env: map[string]string{artifactregistry.IDTokenEnv: testIDToken, "CI_JOB_TOKEN": testJobToken, artifactregistry.RequireBuildAttributionEnv: "yes"}, idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: invalidRequireBuildAttribution("yes")},
		{name: "invalid environment value with the flag", args: "--require-build-attribution", env: map[string]string{artifactregistry.IDTokenEnv: testIDToken, artifactregistry.RequireBuildAttributionEnv: "True"}, idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: invalidRequireBuildAttribution("True")},
		{name: "strict without an ID token", args: "--require-build-attribution", env: map[string]string{"CI_JOB_TOKEN": testJobToken}, idStatus: http.StatusCreated, jobStatus: http.StatusCreated, wantErr: artifactregistry.IDTokenEnv + " is not set"},
		{name: "fallback without CI_JOB_TOKEN", env: map[string]string{artifactregistry.IDTokenEnv: testIDToken}, idStatus: http.StatusUnauthorized, jobStatus: http.StatusCreated, wantErr: "CI_JOB_TOKEN is not set", wantRequests: 1},
	}

	for _, tc := range tests {
		for flag := range writerPaths {
			t.Run(tc.name+"/"+flag, func(t *testing.T) {
				s := tokenexchangetest.NewJobServer(t, tc.idStatus, tc.jobStatus)
				home := t.TempDir()
				setHome(t, home)
				for k, v := range tc.env {
					t.Setenv(k, v)
				}

				out, err := writerExec(t, s, "unrelated.example.com", nil)(strings.TrimSpace(flag + " --registry https://ar.example.com " + tc.args))
				require.Error(t, err)

				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Len(t, s.Recorded(), tc.wantRequests)
				requireNothingWritten(t, home)
				assert.NotContains(t, err.Error(), testIDToken)
				assert.NotContains(t, err.Error(), testJobToken)
				assert.NotContains(t, out.ErrBuf.String(), testIDToken)
				assert.NotContains(t, out.ErrBuf.String(), testJobToken)
			})
		}
	}
}

func TestLogin_Writers_DefaultHost(t *testing.T) {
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
			setHome(t, t.TempDir())
			t.Setenv(artifactregistry.IDTokenEnv, tc.idToken)

			var legacyHosts []string
			_, err := writerExec(t, s, "unrelated.example.com", &legacyHosts)(strings.TrimSpace("--npm --registry https://ar.example.com " + tc.args))
			require.NoError(t, err)

			assert.Equal(t, tc.wantLegacyHosts, legacyHosts)
			require.Len(t, s.Recorded(), 1)
			assert.Equal(t, tc.wantAuth, s.Recorded()[0].Header.Get("Authorization") != "")
		})
	}
}

func TestLogin_Writers_EnvironmentToken(t *testing.T) {
	claims := jwt.RegisteredClaims{Issuer: "https://gitlab.example.com", Subject: "gid://gitlab/User/1", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second))}

	for flag := range writerPaths {
		t.Run(flag+"/with build attribution", func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			home := t.TempDir()
			setHome(t, home)
			token := tokenexchangetest.MakeJWTWithJob(t, claims)
			t.Setenv(artifactregistry.TokenEnv, token)
			t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
			t.Setenv("CI_JOB_TOKEN", testJobToken)

			out, err := writerExec(t, s, "unrelated.example.com", nil)(flag + " --registry https://ar.example.com --require-build-attribution --duration 2h")
			require.NoError(t, err)

			assert.Empty(t, s.Recorded(), "the template's token needs no exchange")
			requireWrittenToken(t, flag, home, token)
			assert.Contains(t, out.OutBuf.String(), "Token expires at "+claims.ExpiresAt.Format(time.RFC3339))
			assert.Empty(t, out.ErrBuf.String())
		})

		t.Run(flag+"/without an expiry", func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			home := t.TempDir()
			setHome(t, home)
			const token = "opaque-template-token_123"
			t.Setenv(artifactregistry.TokenEnv, token)

			out, err := writerExec(t, s, s.Host, nil)(flag + " --registry https://ar.example.com")
			require.NoError(t, err)

			assert.Empty(t, s.Recorded())
			requireWrittenToken(t, flag, home, token)
			assert.NotContains(t, out.OutBuf.String(), "expires at")
			assert.NotContains(t, out.OutBuf.String(), "0001-01-01")
		})

		t.Run(flag+"/strict without build attribution", func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			home := t.TempDir()
			setHome(t, home)
			t.Setenv(artifactregistry.TokenEnv, tokenexchangetest.MakeJWT(t, claims))

			out, err := writerExec(t, s, s.Host, nil)(flag + " --registry https://ar.example.com --require-build-attribution")
			require.Error(t, err)

			require.ErrorIs(t, err, artifactregistry.ErrBuildAttributionRequired)
			assert.Contains(t, err.Error(), artifactregistry.IDTokenEnv+" is not set")
			assert.Contains(t, out.ErrBuf.String(), "carries no build attribution")
			assert.Empty(t, s.Recorded())
			requireNothingWritten(t, home)
		})
	}
}

// TestLogin_Writers_EnvironmentTokenWithALineBreakIsNeverWritten pins that a
// token holding a line break is not usable as is, so it can't become a line of
// a file the tool does not re-parse. The login exchanges for a new token
// instead.
func TestLogin_Writers_EnvironmentTokenWithALineBreakIsNeverWritten(t *testing.T) {
	for flag := range writerPaths {
		t.Run(flag, func(t *testing.T) {
			s := tokenexchangetest.NewJobServer(t, http.StatusCreated, http.StatusCreated)
			home := t.TempDir()
			setHome(t, home)
			t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
			t.Setenv(artifactregistry.TokenEnv, "injected-token\nEvil=1")

			out, err := writerExec(t, s, "unrelated.example.com", nil)(flag + " --registry https://ar.example.com")
			require.NoError(t, err)

			require.Len(t, s.Recorded(), 1)
			got, readErr := os.ReadFile(writerPaths[flag](home))
			require.NoError(t, readErr)
			assert.Contains(t, string(got), s.IDJWT)
			assert.NotContains(t, string(got), "injected-token")
			assert.NotContains(t, string(got), "Evil=1")

			assert.Equal(t, 1, strings.Count(out.ErrBuf.String(), "is not a usable token"))
			assert.NotContains(t, out.ErrBuf.String(), "injected-token")
		})
	}
}

func TestLogin_DNF_RequiredBuildAttribution(t *testing.T) {
	tests := []struct {
		name    string
		args    string
		env     string
		idToken bool
		wantErr string
	}{
		{name: "by flag", args: " --require-build-attribution", wantErr: "--dnf does not support build attribution"},
		{name: "by flag with an ID token", args: " --require-build-attribution", idToken: true, wantErr: "--dnf does not support build attribution"},
		{name: "by environment", env: "true", wantErr: "--dnf does not support build attribution"},
		{name: "by environment and flag", args: " --require-build-attribution", env: "true", wantErr: "--dnf does not support build attribution"},
		{name: "invalid environment value", env: "yes", wantErr: invalidRequireBuildAttribution("yes")},
		{name: "invalid environment value with the flag", args: " --require-build-attribution", env: "True", wantErr: invalidRequireBuildAttribution("True")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := newDNFTest(t)
			t.Setenv(artifactregistry.RequireBuildAttributionEnv, tc.env)
			if tc.idToken {
				t.Setenv(artifactregistry.IDTokenEnv, testIDToken)
			}

			_, err := d.exec("--dnf --registry " + d.repoURL + tc.args)

			require.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, d.exchanges())
			repo := d.repo(t)
			assert.NoFileExists(t, repo.repoFile())
			assert.NoFileExists(t, repo.varFile())
			assert.NoFileExists(t, repo.keyFile())
		})
	}
}

func TestLogin_DNF_RequiredBuildAttributionIsReportedBeforeThePreflight(t *testing.T) {
	d := newDNFTest(t)
	d.host.geteuid = func() int { return 1000 }

	_, err := d.rebuild(t)("--dnf --require-build-attribution --registry " + d.repoURL)

	require.ErrorContains(t, err, "--dnf does not support build attribution")
	assert.NotContains(t, err.Error(), "must run as root")
	assert.Empty(t, d.exchanges())
}

func TestLogin_DNF_AttributionNotRequiredStillWorks(t *testing.T) {
	d := newDNFTest(t)
	t.Setenv(artifactregistry.RequireBuildAttributionEnv, "false")

	_, err := d.exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Len(t, d.exchanges(), 1)
	assert.FileExists(t, d.repo(t).repoFile())
}

func TestLogin_HelpDocumentsTheBuildAttribution(t *testing.T) {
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
	assert.Contains(t, cmd.Long, artifactregistry.IDTokenEnv)
	assert.Contains(t, cmd.Example, "--docker")
}
