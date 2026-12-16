package artifactcentral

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
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

const (
	// IDTokenEnv names the variable that holds the job's CI/CD ID token for
	// the token exchange.
	IDTokenEnv = "ARTIFACT_CENTRAL_ID_TOKEN"
	// RequireBuildAttributionEnv, when set to exactly "true", makes Obtain
	// fail instead of falling back to CI_JOB_TOKEN. It accepts only "true",
	// "false" or nothing.
	RequireBuildAttributionEnv = "ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION"
	// TokenEnv names the variable in which the CI/CD template exports the
	// token it minted.
	TokenEnv = "ARTIFACT_CENTRAL_TOKEN"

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

// tokenExpiryMargin is how long before it expires Obtain treats an
// ARTIFACT_CENTRAL_TOKEN as expired.
const tokenExpiryMargin = time.Minute

// LegacyExchangeError is the error Obtain returns when the exchange that runs
// without an ID token fails. A failure to build its client, to read the
// duration or to present the ID token is not one.
type LegacyExchangeError struct {
	Err error
}

func (e *LegacyExchangeError) Error() string { return e.Err.Error() }

func (e *LegacyExchangeError) Unwrap() error { return e.Err }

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
	// FromJob reports that Result came from the job's own credentials:
	// TokenEnv, the ID token or CI_JOB_TOKEN. Nothing outside the job can
	// obtain such a token again. It is false for an exchange through
	// Options.Legacy, even when that client sends CI_JOB_TOKEN under CI
	// auto-login.
	FromJob bool
}

// NewBareClient builds a client for host that sends no credential of its own
// and trusts CI_SERVER_TLS_CA_FILE in addition to the system pool. It refuses a
// redirect to another host.
//
// When host is the host of CI_SERVER_URL and the host's api_host setting does
// not point elsewhere, the client calls CI_SERVER_URL's scheme and path, so an
// http:// instance or one under a relative URL root works without extra
// configuration. An api_protocol the user set for host replaces that scheme, so
// the ID token check against CI_SERVER_URL refuses a mismatch instead of the
// client following CI_SERVER_URL to plain http.
func NewBareClient(host string, cfg config.Config, userAgent string, opts ...api.FromConfigOption) (*api.Client, error) {
	clientOpts := append([]api.FromConfigOption{
		api.WithoutAuthentication(),
		api.WithFallbackCAFile(os.Getenv(ciServerCAEnv)),
		api.WithSameHostRedirectsOnly(),
		api.WithAPIBaseURL(ciServerAPIURL(host, cfg)),
	}, opts...)

	return api.NewClientFromConfig(host, cfg, false, userAgent, clientOpts...)
}

// ciServerAPIURL returns the API endpoint of the CI_SERVER_URL instance, or ""
// when host is not that instance's host, CI_SERVER_URL is not an absolute URL,
// api_host sends the host's API calls elsewhere, or the api_protocol the user
// set is neither http nor https.
func ciServerAPIURL(host string, cfg config.Config) string {
	u, err := url.Parse(os.Getenv(ciServerURLEnv))
	if err != nil || u.Scheme == "" || u.Host == "" || !strings.EqualFold(u.Host, host) {
		return ""
	}
	if apiHost, _ := cfg.Get(host, "api_host"); apiHost != "" && !strings.EqualFold(apiHost, host) {
		return ""
	}
	scheme := u.Scheme
	if config.HasExplicitValue(cfg, host, "api_protocol") {
		scheme, _ = cfg.Get(host, "api_protocol")
		scheme = strings.ToLower(scheme)
		if scheme != "http" && scheme != "https" {
			return ""
		}
	}
	base := url.URL{Scheme: scheme, Host: u.Host, Path: strings.TrimRight(u.Path, "/") + "/api/v4/"}
	return base.String()
}

// HasIDToken reports whether the job has a CI/CD ID token for the exchange.
func HasIDToken() bool {
	return os.Getenv(IDTokenEnv) != ""
}

// HasJobCredentials reports whether the job has an ID token or a token from
// the CI/CD template. Without either, Obtain exchanges only through
// Options.Legacy, whose client may still send CI_JOB_TOKEN under CI
// auto-login.
func HasJobCredentials() bool {
	return HasIDToken() || os.Getenv(TokenEnv) != ""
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
// token for the exchange or a token from the CI/CD template, and fallback
// otherwise.
func DefaultHostname(fallback string) string {
	if !HasJobCredentials() {
		return fallback
	}
	u, err := url.Parse(os.Getenv(ciServerURLEnv))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fallback
	}
	return u.Host
}

// JobDuration returns the lifetime a job's token should have: CI_JOB_TIMEOUT
// when it is a whole number of seconds below MaxDuration, and MaxDuration
// otherwise.
func JobDuration() time.Duration {
	seconds, err := strconv.ParseUint(os.Getenv(ciJobTimeoutEnv), 10, 64)
	if err != nil || seconds == 0 || seconds >= uint64(MaxDuration/time.Second) {
		return MaxDuration
	}
	return time.Duration(seconds) * time.Second
}

type envTokenState int

const (
	envTokenUsable envTokenState = iota
	envTokenUnset
	envTokenExpired
	envTokenUnusable
)

// TokenFromEnv returns the token the CI/CD template exports in TokenEnv, and
// false when it is unset, holds a byte outside visible ASCII (0x21 to 0x7e, so
// a space is rejected too), expires within a minute of now, or host is not the
// CI_SERVER_URL instance. A value that is not in JWS form is returned as is,
// with a zero expiry and no build attribution; one in JWS form whose claims
// cannot be decoded is not used. It does not apply strict mode: the caller
// checks BuildAttribution on the result.
func TokenFromEnv(host string, cfg config.Config, userAgent string, now time.Time) (*ExchangeResult, bool) {
	if os.Getenv(TokenEnv) == "" {
		return nil, false
	}
	if !IsCIServerHost(host, cfg, userAgent) {
		dbg.Debugf("%s is ignored: %s is not the %s instance", TokenEnv, host, ciServerURLEnv)
		return nil, false
	}
	result, state := envToken(now)
	return result, state == envTokenUsable
}

func envToken(now time.Time) (*ExchangeResult, envTokenState) {
	token := os.Getenv(TokenEnv)
	if token == "" {
		return nil, envTokenUnset
	}
	if !isPrintableASCII(token) {
		return nil, envTokenUnusable
	}
	result, err := tokenexchange.Parse(token)
	if errors.Is(err, tokenexchange.ErrNotJWS) {
		return &ExchangeResult{Token: token}, envTokenUsable
	}
	if err != nil {
		return nil, envTokenUnusable
	}
	if !result.ExpiresAt.IsZero() && !result.ExpiresAt.After(now.Add(tokenExpiryMargin)) {
		return nil, envTokenExpired
	}
	return result, envTokenUsable
}

// isPrintableASCII also rejects a space: a space or line break would corrupt
// the .npmrc and Gradle lines login writes later.
func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// Obtain returns a token for the job.
//
// It uses the first of these that applies:
//  1. The token the CI/CD template exports in TokenEnv, as is, without a
//     request.
//  2. A token exchanged for the CI/CD ID token in IDTokenEnv, presented to
//     the CI_SERVER_URL instance.
//  3. A token exchanged for CI_JOB_TOKEN, when the ID token exchange fails
//     with anything but a 409.
//
// When build attribution is required, Obtain skips a TokenEnv token that
// carries none, and fails instead of using the third tier or an exchanged
// token that carries none. Without an ID token or TokenEnv, it exchanges with
// the client from Options.Legacy, or fails when build attribution is required.
func Obtain(ctx context.Context, o Options) (*Outcome, error) {
	strict, err := RequireAttribution(o.RequireAttribution)
	if err != nil {
		return &Outcome{}, err
	}
	idToken := os.Getenv(IDTokenEnv)
	hasEnvToken := os.Getenv(TokenEnv) != ""

	var bare *api.Client
	var hostErr, envHostErr error
	if hasEnvToken || idToken != "" {
		bare, hostErr = buildBareClient(o)
		envHostErr = hostErr
		if hostErr == nil {
			hostErr = checkCIServer(bare, sameServer)
			envHostErr = checkCIServer(bare, sameServerIgnoringScheme)
		}
	}

	hostWarned := false
	if hasEnvToken {
		if envHostErr != nil {
			if strict {
				return &Outcome{}, fmt.Errorf("%w: %s is not used: %w", ErrBuildAttributionRequired, TokenEnv, envHostErr)
			}
			if idToken != "" {
				warn(o, fmt.Sprintf("%s and %s are not used: %v. Exchanging without them.", TokenEnv, IDTokenEnv, envHostErr))
			} else {
				warn(o, fmt.Sprintf("%s is not used: %v.", TokenEnv, envHostErr))
			}
			hostWarned = true
		} else {
			result, state := envToken(time.Now())
			switch {
			case state == envTokenUnusable:
				warn(o, fmt.Sprintf("%s is not a usable token.", TokenEnv))
			case state == envTokenExpired:
				warn(o, fmt.Sprintf("%s is expired or about to expire.", TokenEnv))
			case strict && !result.BuildAttribution:
				warn(o, TokenEnv+" carries no build attribution.")
			default:
				return &Outcome{Result: result, FromJob: true}, nil
			}
		}
	}

	if idToken == "" {
		if strict {
			return &Outcome{}, fmt.Errorf("%w: %s is not set", ErrBuildAttributionRequired, IDTokenEnv)
		}
		return obtainLegacy(ctx, o)
	}

	if hostErr != nil {
		if strict {
			return &Outcome{}, fmt.Errorf("%w: %s is not presented: %w", ErrBuildAttributionRequired, IDTokenEnv, hostErr)
		}
		if !hostWarned {
			warn(o, fmt.Sprintf("%s is not presented: %v. Exchanging without it.", IDTokenEnv, hostErr))
		}
		return obtainLegacy(ctx, o)
	}

	d := JobDuration()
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
		out.Result, out.FromJob = result, true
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
	out.Result, out.FromJob = result, true
	return out, nil
}

func buildBareClient(o Options) (*api.Client, error) {
	bare, err := o.BareClient()
	if err != nil {
		return nil, fmt.Errorf("could not build the client for the %s instance (%w)", ciServerURLEnv, err)
	}
	return bare, nil
}

// checkCIServer takes sameServer for the ID token, which is sent in a request
// to the client's base URL, so the scheme must match. It takes
// sameServerIgnoringScheme for the TokenEnv token, which is only returned to
// the caller.
func checkCIServer(bare *api.Client, same func(*url.URL, string) bool) error {
	if base := bare.Lab().BaseURL(); !same(base, os.Getenv(ciServerURLEnv)) {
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
		return &Outcome{}, &LegacyExchangeError{Err: err}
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
	have, want, ok := endpointsOf(baseURL, ciServerURL)
	return ok && have == want
}

// sameServerIgnoringScheme is sameServer without the scheme comparison.
func sameServerIgnoringScheme(baseURL *url.URL, ciServerURL string) bool {
	have, want, ok := endpointsOf(baseURL, ciServerURL)
	have.scheme, want.scheme = "", ""
	return ok && have == want
}

func endpointsOf(baseURL *url.URL, ciServerURL string) (endpoint, endpoint, bool) {
	u, err := url.Parse(ciServerURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return endpoint{}, endpoint{}, false
	}
	want := newEndpoint(u)
	want.path += "/api/v4"
	return newEndpoint(baseURL), want, true
}
