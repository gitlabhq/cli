package artifactregistry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/tokenexchange"
	"gitlab.com/gitlab-org/cli/internal/config"
)

const (
	// IDTokenEnv names the variable that holds the job's CI/CD ID token for
	// the token exchange.
	IDTokenEnv = "ARTIFACT_CENTRAL_ID_TOKEN"
	// RequireBuildAttributionEnv, when set to exactly "true", makes Obtain
	// fail instead of falling back to CI_JOB_TOKEN. It accepts only "true",
	// "false" or nothing.
	RequireBuildAttributionEnv = "ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION"

	ciServerURLEnv  = "CI_SERVER_URL"
	ciJobTokenEnv   = "CI_JOB_TOKEN"
	ciJobTimeoutEnv = "CI_JOB_TIMEOUT"
	ciServerCAEnv   = "CI_SERVER_TLS_CA_FILE"
)

var (
	// ErrBuildAttributionRequired is returned when build attribution is
	// required and the exchange can't present the ID token.
	ErrBuildAttributionRequired = errors.New("build attribution is required")
	// ErrInvalidRequireBuildAttribution is returned when
	// RequireBuildAttributionEnv holds anything but "true", "false" or
	// nothing.
	ErrInvalidRequireBuildAttribution = errors.New("invalid build attribution setting")
	// ErrMultipleOrganizations is returned when the exchange answers 409.
	ErrMultipleOrganizations = errors.New("the job's user is in more than one Artifact Central organization, which CI/CD jobs don't support yet; see https://gitlab.com/gitlab-org/gitlab/-/work_items/636235")
)

// Options configures Obtain.
type Options struct {
	// BareClient builds the unauthenticated client that carries the ID token.
	BareClient func() (*api.Client, error)
	// Legacy builds the client the command exchanges with when it doesn't
	// present an ID token.
	Legacy func() (*api.Client, error)
	// LegacyDuration is the lifetime requested on the path without an ID
	// token.
	LegacyDuration time.Duration
	// Duration is the lifetime requested when DurationSet is true.
	Duration time.Duration
	// DurationSet reports whether the user chose Duration explicitly.
	DurationSet bool
	// RequireAttribution fails instead of falling back to CI_JOB_TOKEN. The
	// environment variable has the same effect.
	RequireAttribution bool
	// Warn receives a one-line message for the user's stderr.
	Warn func(msg string)
}

// Outcome is the result of Obtain. Obtain returns a non-nil Outcome with a nil
// Result when it fails, so callers can still read IDTokenPresented.
//
// Result is a named field, not an embedded one, because ExchangeResult's
// MarshalJSON would be promoted and drop IDTokenPresented from the output.
type Outcome struct {
	Result *ExchangeResult
	// IDTokenPresented reports that the ID token was sent to the exchange,
	// even if the exchange then fell back to CI_JOB_TOKEN.
	IDTokenPresented bool
}

// NewBareClient builds a client for host that sends no credential of its own
// and trusts CI_SERVER_TLS_CA_FILE in addition to the system pool. It refuses a
// redirect to another host.
func NewBareClient(host string, cfg config.Config, userAgent string) (*api.Client, error) {
	return api.NewClientFromConfig(host, cfg, false, userAgent,
		api.WithoutAuthentication(),
		api.WithFallbackCAFile(os.Getenv(ciServerCAEnv)),
		api.WithSameHostRedirectsOnly(),
	)
}

// HasIDToken reports whether the job has a CI/CD ID token for the exchange.
func HasIDToken() bool {
	return os.Getenv(IDTokenEnv) != ""
}

// RequireAttribution reports whether build attribution is required: flag is
// set, or RequireBuildAttributionEnv is exactly "true". Any value of
// RequireBuildAttributionEnv other than "true", "false" or empty is an error
// wrapping ErrInvalidRequireBuildAttribution, even when flag is set, so a
// misspelling fails closed.
func RequireAttribution(flag bool) (bool, error) {
	switch v := os.Getenv(RequireBuildAttributionEnv); v {
	case "true":
		return true, nil
	case "", "false":
		return flag, nil
	default:
		return false, fmt.Errorf("%w: %s must be \"true\" or \"false\", got %q", ErrInvalidRequireBuildAttribution, RequireBuildAttributionEnv, v)
	}
}

// DefaultHostname returns the host of CI_SERVER_URL when the job has an ID
// token for the exchange, and fallback otherwise.
func DefaultHostname(fallback string) string {
	if !HasIDToken() {
		return fallback
	}
	u, err := url.Parse(os.Getenv(ciServerURLEnv))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fallback
	}
	return u.Host
}

// jobDuration returns the lifetime a job's token should have: CI_JOB_TIMEOUT
// when it is a whole number of seconds below MaxDuration, and MaxDuration
// otherwise.
func jobDuration() time.Duration {
	seconds, err := strconv.ParseUint(os.Getenv(ciJobTimeoutEnv), 10, 64)
	if err != nil || seconds == 0 || seconds >= uint64(MaxDuration/time.Second) {
		return MaxDuration
	}
	return time.Duration(seconds) * time.Second
}

// Obtain returns a token for the job.
//
// It uses the first of these that applies:
//  1. A token exchanged for the CI/CD ID token in IDTokenEnv, presented to
//     the CI_SERVER_URL instance.
//  2. A token exchanged for CI_JOB_TOKEN, when the ID token exchange fails
//     with anything but a 409.
//
// When build attribution is required, Obtain fails instead of using the
// second tier or an exchanged token that carries none. Without an ID token, it
// exchanges with the client from Options.Legacy, or fails when build
// attribution is required.
func Obtain(ctx context.Context, o Options) (*Outcome, error) {
	strict, err := RequireAttribution(o.RequireAttribution)
	if err != nil {
		return &Outcome{}, err
	}
	idToken := os.Getenv(IDTokenEnv)

	if idToken == "" {
		if strict {
			return &Outcome{}, fmt.Errorf("%w: %s is not set", ErrBuildAttributionRequired, IDTokenEnv)
		}
		return obtainLegacy(ctx, o)
	}

	bare, hostErr := presentableClient(o)
	if hostErr != nil {
		if strict {
			return &Outcome{}, fmt.Errorf("%w: %s is not presented: %w", ErrBuildAttributionRequired, IDTokenEnv, hostErr)
		}
		warn(o, fmt.Sprintf("%s is not presented: %v. Exchanging without it.", IDTokenEnv, hostErr))
		return obtainLegacy(ctx, o)
	}

	d := jobDuration()
	if o.DurationSet {
		d = o.Duration
	}
	if err := ValidateDuration(d); err != nil {
		return &Outcome{}, err
	}

	out := &Outcome{IDTokenPresented: true}
	result, err := exchangeWith(ctx, bare, d, gitlab.WithToken(gitlab.OAuthToken, idToken))
	if err == nil {
		if strict && !result.BuildAttribution {
			return out, fmt.Errorf("%w: the exchanged token carries no build attribution", ErrBuildAttributionRequired)
		}
		out.Result = result
		return out, nil
	}
	if errors.Is(err, ErrMultipleOrganizations) {
		return out, err
	}
	if ctx.Err() != nil {
		return out, err
	}
	if strict {
		return out, fmt.Errorf("%w: ID token exchange failed: %w", ErrBuildAttributionRequired, err)
	}

	jobToken := os.Getenv(ciJobTokenEnv)
	if jobToken == "" {
		return out, fmt.Errorf("%s is not set, so there is nothing to fall back to: %w", ciJobTokenEnv, err)
	}

	warn(o, fmt.Sprintf("ID token exchange failed (%v). Using CI_JOB_TOKEN: the token has no build attribution. To fail instead, pass --require-build-attribution or set %s to \"true\".", err, RequireBuildAttributionEnv))
	result, err = exchangeWith(ctx, bare, d, gitlab.WithToken(gitlab.JobToken, jobToken))
	if err != nil {
		if errors.Is(err, ErrMultipleOrganizations) {
			return out, err
		}
		return out, fmt.Errorf("CI_JOB_TOKEN exchange failed: %w", err)
	}
	out.Result = result
	return out, nil
}

func presentableClient(o Options) (*api.Client, error) {
	bare, err := o.BareClient()
	if err != nil {
		return nil, fmt.Errorf("could not build the client for the %s instance (%w)", ciServerURLEnv, err)
	}
	if err := checkCIServer(bare); err != nil {
		return nil, err
	}
	return bare, nil
}

func checkCIServer(bare *api.Client) error {
	if base := bare.Lab().BaseURL(); !sameServer(base, os.Getenv(ciServerURLEnv)) {
		return fmt.Errorf("it applies only to the %s instance (this exchange goes to %s)", ciServerURLEnv, base.Redacted())
	}
	return nil
}

func exchangeWith(ctx context.Context, bare *api.Client, d time.Duration, opt gitlab.RequestOptionFunc) (*tokenexchange.Result, error) {
	result, err := tokenexchange.Exchange(ctx, bare.Lab(), tokenExchangeAudience, d, opt)
	if isConflict(err) {
		return nil, fmt.Errorf("%w: %w", ErrMultipleOrganizations, err)
	}
	return result, err
}

func obtainLegacy(ctx context.Context, o Options) (*Outcome, error) {
	client, err := o.Legacy()
	if err != nil {
		return &Outcome{}, err
	}
	result, err := NewClient(client.Lab()).ExchangeToken(ctx, o.LegacyDuration)
	if err != nil {
		return &Outcome{}, err
	}
	return &Outcome{Result: result}, nil
}

func warn(o Options, msg string) {
	if o.Warn != nil {
		o.Warn(msg)
	}
}

func isConflict(err error) bool {
	var errResp *gitlab.ErrorResponse
	return errors.As(err, &errResp) && errResp.HasStatusCode(http.StatusConflict)
}

type endpoint struct {
	scheme, host, port, path string
}

func newEndpoint(u *url.URL) endpoint {
	e := endpoint{
		scheme: strings.ToLower(u.Scheme),
		host:   strings.ToLower(u.Hostname()),
		port:   u.Port(),
		path:   strings.TrimRight(u.Path, "/"),
	}
	if (e.scheme == "https" && e.port == "443") || (e.scheme == "http" && e.port == "80") {
		e.port = ""
	}
	return e
}

// sameServer reports whether baseURL is the API endpoint of the instance at
// ciServerURL.
func sameServer(baseURL *url.URL, ciServerURL string) bool {
	u, err := url.Parse(ciServerURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	want := newEndpoint(u)
	want.path += "/api/v4"
	return newEndpoint(baseURL) == want
}
