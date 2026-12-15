package docker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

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

// noFallbackError marks a failure after which Helper.Get must not try the
// stored container-registry credentials, which carry no build attribution.
type noFallbackError struct {
	err error
}

func (e *noFallbackError) Error() string { return e.err.Error() }

func (e *noFallbackError) Unwrap() error { return e.err }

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

// getArtifactRegistryToken returns an Artifact Central access token scoped to
// registryURL's instance as a (username, secret) pair for basic auth, the same
// way the container-registry path returns its own credentials. In a CI/CD job
// it reuses the token the job's environment or its login already holds;
// otherwise it exchanges the caller's GitLab credential for a short-lived one.
// When build attribution is required, it returns an error wrapping
// artifactcentral.ErrBuildAttributionRequired instead of exchanging. An error
// that wraps a noFallbackError must not be followed by the container-registry
// credentials.
func (h *Helper) getArtifactRegistryToken(ctx context.Context, registryURL string) (string, string, error) {
	strict, strictErr := artifactcentral.RequireAttribution(false)

	hostname, err := h.findArtifactRegistryHostname(registryURL)
	if err != nil {
		if (strict || strictErr != nil) && !errors.Is(err, errNotArtifactRegistry) {
			return "", "", &noFallbackError{err: errors.Join(err, strictErr)}
		}
		return "", "", err
	}
	if strictErr != nil {
		return "", "", &noFallbackError{err: strictErr}
	}

	if reusable := h.reusableToken(hostname, registryURL, strict); reusable != nil {
		return "__token__", reusable.Token, nil
	}

	if strict {
		if !artifactcentral.IsCIServerHost(hostname, h.cfg, h.userAgent) {
			return "", "", &noFallbackError{err: fmt.Errorf("%w for %s: build attribution is only available for the CI_SERVER_URL instance, and it belongs to %s (%s=true)",
				artifactcentral.ErrBuildAttributionRequired, registryURL, hostname, artifactcentral.RequireBuildAttributionEnv)}
		}
		return "", "", &noFallbackError{err: fmt.Errorf("%w for %s: no attributed token for this job (%s=true); run `glab artifact-central login --docker --registry %s` in this job",
			artifactcentral.ErrBuildAttributionRequired, registryURL, artifactcentral.RequireBuildAttributionEnv, registryURL)}
	}

	secret, err := h.exchangeToken(ctx, hostname)
	if err != nil {
		return "", "", err
	}

	// "__token__" is a placeholder username Artifact Central ignores; it
	// only checks the secret. Do not change this to "<token>": that exact
	// string is Docker's own sentinel (see docker/cli's tokenUsername) for
	// "treat the secret as an OAuth2 IdentityToken and refresh it through the
	// registry's separate token endpoint" — a different auth flow than the
	// basic auth this secret is meant for, and returning it here would break
	// the exchange.
	return "__token__", secret, nil
}

// exchangeToken exchanges the credential in the configuration for hostname for
// a short-lived Artifact Central token.
func (h *Helper) exchangeToken(ctx context.Context, hostname string) (string, error) {
	// WithoutTokenFromEnvironment: Docker runs this helper as a subprocess
	// that inherits the user's shell environment, so a stray
	// GITLAB_TOKEN/GITLAB_ACCESS_TOKEN must not decide which identity mints
	// the Artifact Central token.
	apiClient, err := api.NewClientFromConfig(hostname, h.cfg, false, h.userAgent, api.WithoutTokenFromEnvironment(), api.WithHTTPDebugWriter(h.httpDebugWriter))
	if err != nil {
		return "", fmt.Errorf("failed to build Artifact Central API client for %q: %w", hostname, err)
	}

	result, err := artifactcentral.NewClient(apiClient.Lab()).ExchangeToken(ctx, artifactcentral.DockerHelperDuration)
	if err != nil {
		return "", fmt.Errorf("failed to get Artifact Central token: %w", err)
	}
	return result.Token, nil
}

// reusableToken returns the token a CI/CD job already holds for registryURL:
// the one its template exports in the environment for hostname's instance, or
// the one its login cached. Docker runs this helper as a child of the job's
// shell, so it sees that environment. Both sources already refuse a token
// within artifactcentral.CacheReuseMargin of expiry. A cache failure is only
// logged. Without strict attribution the exchange that follows works without
// the cache. With it, the caller returns an error that tells the user to log in
// again whatever the cause, so the cause shows only in debug output. It returns
// nil when nothing is reusable.
func (h *Helper) reusableToken(hostname, registryURL string, strict bool) *artifactcentral.ExchangeResult {
	now := time.Now()
	env := h.envToken(hostname, now)

	var cached *artifactcentral.ExchangeResult
	if env == nil || !env.BuildAttribution {
		cached = h.cachedToken(hostname, registryURL, now)
	}

	chosen := pick(env, cached, strict)
	if chosen == nil && strict {
		if env != nil {
			dbg.Debugf("docker helper: skipping %s: it carries no build attribution", artifactcentral.TokenEnv)
		}
		if cached != nil {
			dbg.Debugf("docker helper: skipping the cached token for %q: it carries no build attribution", registryURL)
		}
	}
	return chosen
}

// pick chooses between the environment token and the cached one, either of
// which may be nil. A token with build attribution wins over one without, and
// the environment token wins a tie. When strict, a token without attribution
// is never chosen.
func pick(env, cached *artifactcentral.ExchangeResult, strict bool) *artifactcentral.ExchangeResult {
	for _, t := range []*artifactcentral.ExchangeResult{env, cached} {
		if t != nil && t.BuildAttribution {
			return t
		}
	}
	switch {
	case strict:
		return nil
	case env != nil:
		return env
	default:
		return cached
	}
}

// envToken returns the token the job's template exports for hostname's
// instance, or nil when it is unusable, as TokenFromEnv decides.
func (h *Helper) envToken(hostname string, now time.Time) *artifactcentral.ExchangeResult {
	env, ok := artifactcentral.TokenFromEnv(hostname, h.cfg, h.userAgent, now)
	if !ok {
		return nil
	}
	return env
}

// cachedToken returns the token this job's login cached for registryURL, or
// nil. The cache only holds a token for the CI_SERVER_URL instance, so it is
// not read for another hostname.
func (h *Helper) cachedToken(hostname, registryURL string, now time.Time) *artifactcentral.ExchangeResult {
	jobID := artifactcentral.JobID()
	if jobID == "" {
		return nil
	}
	if !artifactcentral.IsCIServerHost(hostname, h.cfg, h.userAgent) {
		dbg.Debugf("docker helper: not reading the cached token for %q: %s is not the CI_SERVER_URL instance", registryURL, hostname)
		return nil
	}
	dir := h.cacheDir
	if dir == "" {
		var err error
		if dir, err = artifactcentral.DefaultTokenCacheDir(); err != nil {
			dbg.Debugf("docker helper: no token cache directory: %v", err)
			return nil
		}
	}
	result, ok := artifactcentral.NewTokenCache(dir).GetAttributed(registryURL, jobID, now)
	if !ok {
		dbg.Debugf("docker helper: no cached token for %q in job %s", registryURL, jobID)
		return nil
	}
	return result
}
