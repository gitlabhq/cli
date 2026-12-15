package login

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dockercredhelper"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

// validateDockerDuration rejects a --duration that --docker can't honor. Only
// the ID token path sends --duration, and its token is cached, so the value
// must be in range and outlive the cache's reuse margin. The variable being set
// is a conservative signal that the path runs: Obtain skips it for a usable
// ARTIFACT_CENTRAL_TOKEN or a host other than CI_SERVER_URL's, and run then
// warns that the flag is ignored. A bad value is rejected here too, before any
// exchange, rather than ignored.
func (o *options) validateDockerDuration() error {
	if !o.durationChanged || !artifactcentral.HasIDToken() {
		return nil
	}
	if err := artifactcentral.ValidateDuration(o.duration); err != nil {
		return &cmdutils.FlagError{Err: err}
	}
	if o.duration.Round(time.Second) <= artifactcentral.CacheReuseMargin {
		return &cmdutils.FlagError{Err: fmt.Errorf("duration must be longer than %s for the token to be cached for the Docker credential helper", artifactcentral.CacheReuseMargin)}
	}
	return nil
}

// runDocker exchanges the token for a --docker login, caches it when the job's
// ID token produced it, and installs the credential helper.
func (o *options) runDocker(ctx context.Context, hostname string) error {
	// Outside the ID token path the token is exchanged only to confirm the
	// exchange itself works, then discarded: in a job the Docker credential
	// helper reuses ARTIFACT_CENTRAL_TOKEN when it is valid, and otherwise
	// mints a fresh one on every request. Without this, a login with no
	// working credential would still install the shim and write config, and
	// the first sign of trouble would be an unrelated-looking `docker pull`
	// failure.
	//
	// MinDuration, not the server default: nothing ever sends that token, so
	// the shortest lifetime the server will issue verifies just as much while
	// leaving a live credential valid for a second instead of five minutes.
	out, err := artifactcentral.Obtain(ctx, o.obtainOptions(hostname, artifactcentral.MinDuration, func() (*api.Client, error) {
		return o.credHelperApiClient(hostname)
	}))

	// Warned before any failure is returned, so the user still learns the
	// flag did nothing on a run that then fails. Only known after Obtain,
	// which decides whether the ID token path runs.
	if o.durationChanged && !out.IDTokenPresented {
		o.io.LogErrorf("%s --duration is ignored for --docker logins: the Docker credential helper uses a valid ARTIFACT_CENTRAL_TOKEN for the CI_SERVER_URL host, and otherwise exchanges a fresh token for every request.\n", o.io.Color().WarnIcon())
	}
	if err != nil {
		// Only a failed exchange of the token the helper would mint itself gets
		// the hint that `docker pull` would fail the same way.
		var exchangeErr *artifactcentral.LegacyExchangeError
		if errors.As(err, &exchangeErr) {
			return o.exchangeError(hostname, dockerExchange, err)
		}
		return fmt.Errorf("failed to get Artifact Central token: %w", err)
	}

	// Obtain already rejected an invalid value.
	strict, _ := artifactcentral.RequireAttribution(o.requireAttribution)
	cached, err := o.cacheJobToken(out, strict)
	if err != nil {
		return err
	}
	if err := loginDocker(o.io, o.cfg, hostname, o.registry); err != nil {
		if !cached {
			return err
		}
		return errors.Join(err, o.deleteJobToken())
	}
	return nil
}

// cacheJobToken stores the token of a login that presented the ID token, so
// the Docker credential helper can reuse it for the rest of the job, and
// reports whether it did. A token that can't be cached is an error only when
// build attribution is required, since without the cache the helper exchanges
// its own token, which carries none.
func (o *options) cacheJobToken(out *artifactcentral.Outcome, strict bool) (bool, error) {
	if !out.IDTokenPresented {
		o.dropEarlierJobToken()
		return false, nil
	}

	err := o.putJobToken(out.Result)
	if err == nil {
		if o.durationChanged && o.duration < artifactcentral.JobDuration() {
			o.io.LogErrorf("%s The token for the Docker credential helper expires after %s, before this job's timeout. A pull or push still running when it expires fails partway. Pass a longer --duration, or omit it so the token lasts as long as the job.\n",
				o.io.Color().WarnIcon(), o.duration)
		}
		return true, nil
	}
	if strict {
		return false, fmt.Errorf("failed to cache the Artifact Central token for the Docker credential helper: %w", err)
	}
	o.io.LogErrorf("%s Not caching the token for the Docker credential helper (%v). It will exchange its own token, which has no build attribution.\n", o.io.Color().WarnIcon(), err)
	return false, nil
}

// dropEarlierJobToken removes the token an earlier login in this job cached
// for the registry. This login presents no ID token, so that token came from
// another credential or host than the one the helper is now configured for.
func (o *options) dropEarlierJobToken() {
	if artifactcentral.JobID() == "" {
		return
	}
	if err := o.deleteJobToken(); err != nil {
		o.io.LogErrorf("%s Could not remove the token an earlier login cached for the Docker credential helper (%v). The helper may reuse it.\n", o.io.Color().WarnIcon(), err)
	}
}

func (o *options) putJobToken(result *artifactcentral.ExchangeResult) error {
	jobID := artifactcentral.JobID()
	if jobID == "" {
		return errors.New("CI_JOB_ID is not set")
	}
	dir, err := artifactcentral.DefaultTokenCacheDir()
	if err != nil {
		return err
	}
	return artifactcentral.NewTokenCache(dir).Put(o.registry, jobID, result)
}

func (o *options) deleteJobToken() error {
	dir, err := artifactcentral.DefaultTokenCacheDir()
	if err != nil {
		return err
	}
	return artifactcentral.NewTokenCache(dir).Delete(o.registry, artifactcentral.JobID())
}

// loginDocker configures Docker to authenticate against registry using
// glab's Docker credential helper: it installs the docker-credential-glab
// shim, wires it into Docker's credHelpers for registry, and records
// registry in hostname's artifact_central_domains config key so the
// credential helper (internal/commands/auth/docker.Helper.Get) can find it
// later.
func loginDocker(io *iostreams.IOStreams, cfg config.Config, hostname, registry string) error {
	installation, err := dockercredhelper.Install()
	if err != nil {
		return err
	}
	if !installation.OnPath {
		io.LogErrorf("%s %s\n", io.Color().WarnIcon(), installation.PathWarning())
	}

	dir, err := dockercredhelper.ConfigDir()
	if err != nil {
		return err
	}

	registrations, err := dockercredhelper.Register(dir, registry)
	if err != nil {
		return err
	}

	// Read-modify-write, not compare-and-swap: two concurrent `glab
	// artifact-central login` runs against the same $HOME still race when they
	// add different domains, and the last writer's update wins. Acceptable for
	// an interactively-invoked CLI.
	domains, _, err := cfg.GetWithSource(hostname, "artifact_central_domains", false)
	if err != nil {
		return unrecordedRegistryError(registry, fmt.Errorf("reading artifact_central_domains: %w", err))
	}

	// The Set and the Write are skipped when the domain is already recorded, not
	// just the append: a re-login has nothing to add, and writing anyway would
	// rewrite the file from this snapshot, dropping a domain a concurrent login
	// added after the read. That narrows the race above to logins that really
	// change something.
	if parsed := config.ParseDomains(domains); !slices.Contains(parsed, registry) {
		parsed = append(parsed, registry)

		if err := cfg.Set(hostname, "artifact_central_domains", strings.Join(parsed, ",")); err != nil {
			return unrecordedRegistryError(registry, fmt.Errorf("setting artifact_central_domains: %w", err))
		}
		if err := cfg.Write(); err != nil {
			return unrecordedRegistryError(registry, fmt.Errorf("writing config: %w", err))
		}
	}

	io.LogInfof("%s Configured Docker credential helper for %s.\n", io.Color().GreenCheck(), registry)
	for _, reg := range registrations {
		if reg.ShadowedLogin {
			io.LogErrorf("%s %s\n", io.Color().WarnIcon(), reg.ShadowedLoginWarning())
		}
	}

	warnIfAnotherHostResolvesRegistry(io, cfg, hostname, registry)
	warnIfContainerRegistryDomain(io, cfg, hostname, registry)

	return nil
}

// unrecordedRegistryError annotates any configuration failure between
// Register and the config write landing, by which point Docker's credHelpers
// already points at glab for registry.
// Docker now calls the credential helper, which resolves a registry through
// artifact_central_domains and will not find this one, so `docker pull` fails
// until the value is recorded.
//
// Register deliberately runs first, so a registry another helper already owns
// is refused without touching the configuration file. That ordering makes this
// window the price, so name it in the error rather than reporting a bare write
// failure.
func unrecordedRegistryError(registry string, err error) error {
	return fmt.Errorf("%w; Docker is already pointed at glab for %s but the registry was not recorded, so docker pull fails against it until this command is rerun", err, registry)
}

// warnIfAnotherHostResolvesRegistry warns when a host other than hostname is
// the one the Docker credential helper will resolve registry through.
// artifact_central_domains is per-host, but the helper takes the first host
// that lists the domain (internal/commands/auth/docker.Helper's
// findHostnameByDomain, over cfg.Hosts(), which puts gitlab.com first and then
// keeps configuration order), so registering a domain a second time under a
// later host writes an entry nothing will ever read: this login reports
// success while `docker pull` keeps authenticating against the earlier host.
//
// Called after the write, so the host being configured is already in the list
// and the loop below sees exactly the state the helper will see.
//
// A read failure is reported and skipped, as in warnIfContainerRegistryDomain.
// That can make an unreadable earlier host look like it does not list the
// domain, but the failure is on stderr either way.
func warnIfAnotherHostResolvesRegistry(io *iostreams.IOStreams, cfg config.Config, hostname, registry string) {
	hostnames, err := cfg.Hosts()
	if err != nil {
		io.LogErrorf("%s Could not check whether another host also lists %s: %v\n", io.Color().WarnIcon(), registry, err)
		return
	}

	for _, candidate := range hostnames {
		domains, _, err := cfg.GetWithSource(candidate, "artifact_central_domains", false)
		if err != nil {
			io.LogErrorf("%s Could not read artifact_central_domains for %s: %v\n", io.Color().WarnIcon(), candidate, err)
			continue
		}
		if !slices.Contains(config.ParseDomains(domains), registry) {
			continue
		}

		if candidate == hostname {
			return
		}

		io.LogErrorf("%s %s is also listed in artifact_central_domains for %s. The Docker credential helper takes the first host that lists a domain, so docker pull authenticates against %s, not %s. To use %s, drop %s from the other host with `glab config set artifact_central_domains <remaining domains> --host %s`.\n",
			io.Color().WarnIcon(), registry, candidate, candidate, hostname, hostname, registry, candidate)
		return
	}
}

// warnIfContainerRegistryDomain warns when registry is also listed in some
// host's container_registry_domains. Both keys feed the same credential
// helper, which prefers the Artifact Central token exchange and falls back to
// the container-registry credentials only when that exchange fails
// (internal/commands/auth/docker.Helper.Get).
//
// The warning says the fallback will not fire, because for this domain it
// cannot: run only reaches loginDocker once the exchange has succeeded, so
// Helper.Get takes the Artifact Central branch and returns. The dangerous
// case is a container registry listed here by mistake, which
// `glab auth login` puts in container_registry_domains for gitlab.com,
// registry.gitlab.com, and gitlab.com:443 by default: `docker pull` worked
// before this login and now hard-fails on an Artifact Central token the
// container registry rejects. So the message leads with undoing this login,
// and keeps dropping the container_registry_domains entry as the remedy for a
// domain Artifact Central really backs.
//
// A read failure here is reported, not returned: the login itself already
// succeeded, and failing it now would misreport work that is on disk.
func warnIfContainerRegistryDomain(io *iostreams.IOStreams, cfg config.Config, arHostname, registry string) {
	hostnames, err := cfg.Hosts()
	if err != nil {
		io.LogErrorf("%s Could not check whether %s is also a container registry domain: %v\n", io.Color().WarnIcon(), registry, err)
		return
	}

	for _, hostname := range hostnames {
		domains, _, err := cfg.GetWithSource(hostname, "container_registry_domains", false)
		if err != nil {
			io.LogErrorf("%s Could not read container_registry_domains for %s: %v\n", io.Color().WarnIcon(), hostname, err)
			continue
		}
		if slices.Contains(config.ParseDomains(domains), registry) {
			io.LogErrorf("%s %s is also listed in container_registry_domains for %s. The Docker credential helper falls back to those credentials only when the Artifact Central exchange fails, and this login just verified the exchange succeeds, so the fallback will not fire: docker pull now authenticates with an Artifact Central token. If %s is a container registry, it rejects that token; undo this login with `glab config set artifact_central_domains <remaining domains> --host %s`. If Artifact Central backs %s, drop the container_registry_domains entry instead with `glab config set container_registry_domains <remaining domains> --host %s`.\n",
				io.Color().WarnIcon(), registry, hostname, registry, arHostname, registry, hostname)
		}
	}
}
