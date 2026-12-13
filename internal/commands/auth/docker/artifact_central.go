package docker

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// errNotArtifactRegistry signals that registryURL is not configured under
// artifact_central_domains for any host: the fall-through case, not a
// failure worth reporting on its own.
var errNotArtifactRegistry = errors.New("registryURL is not configured for Artifact Central")

// legacyArtifactRegistryDomainsKey is the config file key that
// artifact_central_domains had before the rename. It is read only to tell the
// user to log in again, never to pick a host or token. Environment variables
// are not checked: the helper has never read domains from the environment.
const legacyArtifactRegistryDomainsKey = "artifact_registry_domains"

// warnIfLegacyArtifactRegistryDomain prints a warning when registryURL is
// listed under the pre-rename key in the config file, so a docker pull that
// fails for that reason says how to fix it. Logging in again writes the new key.
func (h *Helper) warnIfLegacyArtifactRegistryDomain(registryURL string) {
	hostname, ok := h.legacyArtifactRegistryDomainsHost(registryURL)
	if !ok {
		return
	}
	// The host is required: without it, login writes the domain under the
	// default host, which may not be the one that lists it. GITLAB_HOST, unlike
	// --hostname, accepts a host with a port or a path.
	h.io.LogErrorf("%s %s is listed under %s, which glab no longer reads. The key was renamed to artifact_central_domains. To use Artifact Central credentials for it, run 'GITLAB_HOST=%s glab artifact-central login --docker --registry %s' again.\n",
		h.io.Color().WarnIcon(), registryURL, legacyArtifactRegistryDomainsKey, hostname, registryURL)
}

// legacyArtifactRegistryDomainsHost returns the host that lists registryURL
// under the pre-rename key in the config file.
func (h *Helper) legacyArtifactRegistryDomainsHost(registryURL string) (string, bool) {
	hostnames, err := h.cfg.Hosts()
	if err != nil {
		dbg.Debugf("docker helper: could not list hosts to check %s: %v", legacyArtifactRegistryDomainsKey, err)
		return "", false
	}
	for _, hostname := range hostnames {
		domains, err := readDomains(h.cfg, hostname, legacyArtifactRegistryDomainsKey)
		if err != nil {
			dbg.Debugf("docker helper: %v", err)
			continue
		}
		if slices.Contains(domains, registryURL) {
			return hostname, true
		}
	}
	return "", false
}

// findArtifactRegistryHostname takes a registry URL and finds its associated
// GitLab instance's hostname among hosts that list it under
// artifact_central_domains.
func (h *Helper) findArtifactRegistryHostname(registryURL string) (string, error) {
	hostname, err := h.findHostnameByDomain("artifact_central_domains", registryURL)
	if errors.Is(err, errNoHostnameForDomain) {
		return "", errNotArtifactRegistry
	}
	return hostname, err
}

// getArtifactRegistryToken exchanges the caller's GitLab credential for a
// short-lived Artifact Central access token scoped to registryURL's
// instance, returning it as a (username, secret) pair for basic auth, the
// same way the container-registry path returns its own credentials.
func (h *Helper) getArtifactRegistryToken(ctx context.Context, registryURL string) (string, string, error) {
	hostname, err := h.findArtifactRegistryHostname(registryURL)
	if err != nil {
		return "", "", err
	}

	// WithoutTokenFromEnvironment: Docker runs this helper as a subprocess
	// that inherits the user's shell environment, so a stray
	// GITLAB_TOKEN/GITLAB_ACCESS_TOKEN must not decide which identity mints
	// the Artifact Central token.
	apiClient, err := api.NewClientFromConfig(hostname, h.cfg, false, h.userAgent, api.WithoutTokenFromEnvironment(), api.WithHTTPDebugWriter(h.httpDebugWriter))
	if err != nil {
		return "", "", fmt.Errorf("failed to build Artifact Central API client for %q: %w", hostname, err)
	}

	result, err := artifactcentral.NewClient(apiClient.Lab()).ExchangeToken(ctx, artifactcentral.DockerHelperDuration)
	if err != nil {
		return "", "", fmt.Errorf("failed to get Artifact Central token: %w", err)
	}

	// "__token__" is a placeholder username Artifact Central ignores; it
	// only checks the secret. Do not change this to "<token>": that exact
	// string is Docker's own sentinel (see docker/cli's tokenUsername) for
	// "treat the secret as an OAuth2 IdentityToken and refresh it through the
	// registry's separate token endpoint" — a different auth flow than the
	// basic auth this secret is meant for, and returning it here would break
	// the exchange.
	return "__token__", result.Token, nil
}
