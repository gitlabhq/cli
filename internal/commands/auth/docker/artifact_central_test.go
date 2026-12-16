//go:build !integration

package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/docker/docker-credential-helpers/credentials"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

func TestHelper_findArtifactRegistryHostname(t *testing.T) {
	t.Run("resolves the matching host", func(t *testing.T) {
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    artifact_central_domains: registry.gitlab.example.com
`)
		helper := Helper{cfg: cfg}

		hostname, err := helper.findArtifactRegistryHostname("registry.gitlab.example.com")
		require.NoError(t, err)
		assert.Equal(t, "gitlab.example.com", hostname)
	})

	t.Run("picks the right host among several", func(t *testing.T) {
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    artifact_central_domains: registry.gitlab.example.com
  gdk.example.com:
    artifact_central_domains: registry.gdk.example.com
`)
		helper := Helper{cfg: cfg}

		hostname, err := helper.findArtifactRegistryHostname("registry.gdk.example.com")
		require.NoError(t, err)
		assert.Equal(t, "gdk.example.com", hostname)
	})

	t.Run("returns the fall-through sentinel when unconfigured", func(t *testing.T) {
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    token: token1
`)
		helper := Helper{cfg: cfg}

		_, err := helper.findArtifactRegistryHostname("registry.gitlab.example.com")
		require.ErrorIs(t, err, errNotArtifactRegistry)
	})

	t.Run("does not match on container_registry_domains", func(t *testing.T) {
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    container_registry_domains: registry.gitlab.example.com
`)
		helper := Helper{cfg: cfg}

		_, err := helper.findArtifactRegistryHostname("registry.gitlab.example.com")
		require.ErrorIs(t, err, errNotArtifactRegistry)
	})

	t.Run("propagates a real read failure", func(t *testing.T) {
		cfg := failingConfig{
			Config: config.NewFromString(`
---
hosts:
  gitlab.example.com:
    token: token1
`),
			failKey: "artifact_central_domains",
			err:     errors.New("keyring is locked"),
		}
		helper := Helper{cfg: cfg}

		_, err := helper.findArtifactRegistryHostname("registry.gitlab.example.com")
		require.ErrorContains(t, err, "keyring is locked")
		require.NotErrorIs(t, err, errNotArtifactRegistry)
	})

	t.Run("a broken host does not hide a matching host", func(t *testing.T) {
		cfg := failingConfig{
			Config: config.NewFromString(`
---
hosts:
  broken.example.com:
    token: token1
  gdk.example.com:
    artifact_central_domains: registry.gdk.example.com
`),
			failHost: "broken.example.com",
			failKey:  "artifact_central_domains",
			err:      errors.New("keyring is locked"),
		}
		ios, _, _, _ := cmdtest.TestIOStreams()
		helper := Helper{cfg: cfg, io: ios}

		hostname, err := helper.findArtifactRegistryHostname("registry.gdk.example.com")
		require.NoError(t, err)
		assert.Equal(t, "gdk.example.com", hostname)
	})
}

func TestHelper_getArtifactRegistryToken(t *testing.T) {
	tokenexchangetest.ClearJobEnv(t)

	t.Run("no host configured", func(t *testing.T) {
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    token: token1
`)
		helper := Helper{cfg: cfg}

		_, _, err := helper.getArtifactRegistryToken(t.Context(), "registry.gitlab.example.com")
		require.ErrorIs(t, err, errNotArtifactRegistry)
	})

	t.Run("a server error is not mistaken for the fall-through sentinel", func(t *testing.T) {
		srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"artifact registry is disabled for this project"}`))
		})
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    token: token1
    artifact_central_domains: registry.gitlab.example.com
    api_host: ` + apiHost(t, srv) + `
    api_protocol: http
`)
		helper := Helper{cfg: cfg}

		_, _, err := helper.getArtifactRegistryToken(t.Context(), "registry.gitlab.example.com")
		require.Error(t, err)
		require.NotErrorIs(t, err, errNotArtifactRegistry)
		assert.Contains(t, err.Error(), "artifact registry is disabled for this project")
	})

	t.Run("success returns the token convention Docker expects", func(t *testing.T) {
		wantToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
			Issuer:    "https://gitlab.example.com",
			Subject:   "gid://gitlab/User/1",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		})
		var gotBody tokenexchangetest.WireRequest
		srv, count := tokenexchangetest.NewTokenExchangeServer(t, wantToken, &gotBody)
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    token: token1
    artifact_central_domains: registry.gitlab.example.com
    api_host: ` + apiHost(t, srv) + `
    api_protocol: http
`)
		var debug bytes.Buffer
		exec := cmdtest.SetupCmdForTest(t, NewCmdCredentialHelper, false,
			cmdtest.WithConfig(cfg), cmdtest.WithStdin("registry.gitlab.example.com"), cmdtest.WithHTTPDebugWriter(&debug))
		out, err := exec("get")
		require.NoError(t, err)
		var got credentials.Credentials
		require.NoError(t, json.Unmarshal([]byte(out.String()), &got))
		assert.Equal(t, "__token__", got.Username)
		assert.Equal(t, wantToken, got.Secret)
		assert.Contains(t, debug.String(), "/api/v4/token_exchange")
		assert.Contains(t, debug.String(), "[REDACTED]")
		assert.NotContains(t, debug.String(), "token1")
		assert.EqualValues(t, 1, count.Load())
		// Pins artifactcentral.DockerHelperDuration's value at 1 hour (in
		// seconds, the wire format): without this, the request body is never
		// inspected, so a change to the duration this helper requests would go
		// unnoticed. Hardcoded rather than derived from the constant itself,
		// so the assertion cannot silently follow a future change to it.
		assert.Equal(t, int(time.Hour.Seconds()), gotBody.ExpiresIn)
	})
}

// TestHelper_getArtifactRegistryToken_IgnoresEnvironmentToken pins the same
// rule the container-registry path already relies on: a Docker credential
// helper runs as a subprocess that inherits the user's shell environment, so
// a stray GITLAB_TOKEN must not decide which identity mints the token.
func TestHelper_getArtifactRegistryToken_IgnoresEnvironmentToken(t *testing.T) {
	tokenexchangetest.ClearJobEnv(t)
	t.Setenv("GITLAB_TOKEN", "env-token")

	srv, _ := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "config-token", r.Header.Get("Private-Token"))

		wantToken := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
			Issuer:    "https://gitlab.example.com",
			Subject:   "gid://gitlab/User/1",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"token":"` + wantToken + `"}`))
	})
	cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    token: config-token
    artifact_central_domains: registry.gitlab.example.com
    api_host: ` + apiHost(t, srv) + `
    api_protocol: http
`)
	helper := Helper{cfg: cfg}

	_, _, err := helper.getArtifactRegistryToken(t.Context(), "registry.gitlab.example.com")
	require.NoError(t, err)
}

func TestHelper_Get_LegacyArtifactRegistryDomains(t *testing.T) {
	const registry = "registry.gitlab.example.com"
	const renamed = "renamed to artifact_central_domains"
	const relogin = "run 'GITLAB_HOST=gitlab.example.com glab artifact-central login --docker --registry " + registry + "' again."

	t.Run("warns when only the old config key lists the domain", func(t *testing.T) {
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    user: user1
    token: token1
    artifact_registry_domains: ` + registry + `
`)
		ios, _, _, stderr := cmdtest.TestIOStreams()
		helper := Helper{cfg: cfg, io: ios}

		_, _, err := helper.Get(registry)
		require.ErrorContains(t, err, "no hostname associated", "the old key must not pick a host")
		assert.Contains(t, stderr.String(), renamed)
		assert.Contains(t, stderr.String(), relogin)
	})

	// --hostname rejects both of these hosts, so the hint must not use it.
	for _, host := range []string{"gitlab.example.com:8443", "gl.test/gitlab"} {
		t.Run("names "+host+" through GITLAB_HOST", func(t *testing.T) {
			cfg := config.NewFromString(`
---
hosts:
  ` + host + `:
    user: user1
    token: token1
    artifact_registry_domains: ` + registry + `
`)
			ios, _, _, stderr := cmdtest.TestIOStreams()
			helper := Helper{cfg: cfg, io: ios}

			_, _, err := helper.Get(registry)
			require.ErrorContains(t, err, "no hostname associated", "the old key must not pick a host")
			assert.Contains(t, stderr.String(), "run 'GITLAB_HOST="+host+" glab artifact-central login --docker --registry "+registry+"' again.")
			assert.NotContains(t, stderr.String(), "--hostname")
		})
	}

	for _, name := range []string{"GLAB_ARTIFACT_REGISTRY_DOMAINS", "ARTIFACT_REGISTRY_DOMAINS"} {
		// The helper never read domains from the environment, so these
		// variables cannot be the reason a pull lost its credentials.
		t.Run("does not warn when "+name+" lists the domain", func(t *testing.T) {
			t.Setenv(name, "other.example.com, "+registry)
			cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    user: user1
    token: token1
`)
			ios, _, _, stderr := cmdtest.TestIOStreams()
			helper := Helper{cfg: cfg, io: ios}

			_, _, err := helper.Get(registry)
			require.Error(t, err)
			assert.NotContains(t, stderr.String(), renamed)
		})
	}

	t.Run("warns but still uses container registry credentials", func(t *testing.T) {
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    user: user1
    token: token1
    container_registry_domains: ` + registry + `
    artifact_registry_domains: ` + registry + `
`)
		ios, _, _, stderr := cmdtest.TestIOStreams()
		helper := Helper{cfg: cfg, io: ios}

		user, token, err := helper.Get(registry)
		require.NoError(t, err)
		assert.Equal(t, "user1", user)
		assert.Equal(t, "token1", token)
		assert.Contains(t, stderr.String(), renamed)
	})

	t.Run("stays quiet when the old key lists a different domain", func(t *testing.T) {
		cfg := config.NewFromString(`
---
hosts:
  gitlab.example.com:
    user: user1
    token: token1
    container_registry_domains: ` + registry + `
    artifact_registry_domains: other.example.com
`)
		ios, _, _, stderr := cmdtest.TestIOStreams()
		helper := Helper{cfg: cfg, io: ios}

		_, _, err := helper.Get(registry)
		require.NoError(t, err)
		assert.Empty(t, stderr.String())
	})
}
