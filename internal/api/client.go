package api

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/oauth2"
)

// ClientOption configures a Client.
type ClientOption interface {
	applyClient(*Client) error
}

type clientOptionFunc func(*Client) error

func (f clientOptionFunc) applyClient(c *Client) error {
	return f(c)
}

type BuildInfo struct {
	Version, Commit, Platform, Architecture string
	// CodingAgent is DetectCodingAgent's result, for telemetry.
	CodingAgent string
	// RunningAgent is DetectRunningAgent's result: a coding agent that runs
	// glab, not an IDE terminal.
	RunningAgent string
}

func (i BuildInfo) UserAgent() string {
	ua := fmt.Sprintf("glab/%s (%s, %s)", i.Version, i.Platform, i.Architecture)
	if i.CodingAgent != "" {
		ua += " Coding-Agent/" + i.CodingAgent
	}
	return ua
}

// Client represents an argument to NewClient
type Client struct {
	// gitlabClient represents GitLab API client.
	gitlabClient *gitlab.Client
	// internal http client
	httpClient *http.Client
	// custom certificate
	caFile string
	// client certificate files
	clientCertFile     string
	clientKeyFile      string
	clientCertPassword func() (string, error)

	baseURL    string
	authSource gitlab.AuthSource

	allowInsecure bool

	userAgent       string
	httpDebugWriter io.Writer

	customHeaders          map[string]string
	customHeaderExtraHosts map[string]struct{}
	// proxyURL is nil when the proxy comes from the environment.
	proxyURL   *url.URL
	transports *TransportCache

	sameHostRedirectsOnly bool
}

func (c *Client) HTTPClient() *http.Client {
	return c.httpClient
}

// AuthSource returns the auth source
// TODO: clarify use cases for this.
func (c *Client) AuthSource() gitlab.AuthSource {
	return c.authSource
}

func (c *Client) BaseURL() string {
	return c.baseURL
}

// Lab returns the initialized GitLab client.
func (c *Client) Lab() *gitlab.Client {
	return c.gitlabClient
}

var secureCipherSuites = []uint16{
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
}

type newAuthSource func(c *http.Client) (authSource gitlab.AuthSource, err error)

// NewClient initializes a api client for use throughout glab.
func NewClient(newAuthSource newAuthSource, options ...ClientOption) (*Client, error) {
	// 0. initialize empty Client
	client := &Client{}

	// 1. apply provided option functions to populate client
	for _, option := range options {
		if err := option.applyClient(client); err != nil {
			return nil, fmt.Errorf("failed to apply client option: %w", err)
		}
	}

	// 2. initialize HTTP client used by the auth source and by the GitLab client
	if err := client.initializeHTTPClient(); err != nil {
		return nil, err
	}

	// 3. initialize the auth source
	// We need to delay this because sources like OAuth2 need a valid
	// HTTP client to refresh the token.
	authSource, err := newAuthSource(client.httpClient)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize auth source: %w", err)
	}
	client.authSource = authSource

	// 4. initialize the GitLab client
	if client.gitlabClient != nil {
		return client, nil
	}

	if client.authSource == nil {
		return nil, errors.New("unable to initialize GitLab Client because no authentication source is provided. Login first")
	}

	gitlabClient, err := gitlab.NewAuthSourceClient(
		client.authSource,
		gitlab.WithHTTPClient(client.httpClient),
		gitlab.WithBaseURL(client.baseURL),
		gitlab.WithUserAgent(client.userAgent),
		// A retried POST can duplicate a resource the server already created.
		gitlab.WithOnlyIdempotentRetries(),
		// GitLab's endpoint rate limits set Retry-After to the whole window,
		// so a quick retry gets another 429. Fail at once; the error says how
		// long to wait. A 429 with Ratelimit-Reset is still retried.
		gitlab.WithRetryAfterMax(0),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize GitLab client: %w", err)
	}

	client.gitlabClient = gitlabClient
	return client, nil
}

func (c *Client) initializeHTTPClient() error {
	if c.httpClient != nil {
		return nil
	}

	u, err := url.Parse(c.baseURL)
	if err != nil {
		return err
	}
	clientCertPassword, err := pkcs12Password(c.clientCertFile, c.clientKeyFile, c.clientCertPassword)
	if err != nil {
		return err
	}

	key := transportKey{
		caFile:             c.caFile,
		clientCertFile:     c.clientCertFile,
		clientKeyFile:      c.clientKeyFile,
		clientCertPassword: clientCertPassword,
		insecure:           c.allowInsecure,
		gitlabCom:          !glinstance.IsSelfHosted(u.Hostname()),
	}
	if c.proxyURL != nil {
		key.proxyURL = c.proxyURL.String()
	}

	var rt http.RoundTripper
	if c.transports != nil {
		t, err := c.transports.transport(key)
		if err != nil {
			return err
		}
		rt = &pooledTransport{rt: t}
	} else {
		t, err := newTransport(key)
		if err != nil {
			return err
		}
		rt = t
	}

	if c.httpDebugWriter != nil {
		rt = &debugTransport{rt: rt, w: c.httpDebugWriter}
	}

	if len(c.customHeaders) > 0 {
		allowedHosts := make(map[string]struct{}, len(c.customHeaderExtraHosts)+1)
		for host := range c.customHeaderExtraHosts {
			allowedHosts[strings.ToLower(host)] = struct{}{}
		}
		allowedHosts[strings.ToLower(u.Host)] = struct{}{}
		rt = &customHeadersTransport{rt: rt, headers: c.customHeaders, allowedHosts: allowedHosts}
	}

	checkRedirect := refuseMethodChangingRedirect
	if c.sameHostRedirectsOnly {
		checkRedirect = refuseCrossHostRedirect(checkRedirect)
	}
	c.httpClient = &http.Client{Transport: rt, CheckRedirect: checkRedirect}
	return nil
}

// HTTPDebugWriterOption is returned by WithHTTPDebugWriter. It is both a
// ClientOption and a FromConfigOption, so the same option works with
// NewClient and NewClientFromConfig.
type HTTPDebugWriterOption struct {
	w io.Writer
}

func (o HTTPDebugWriterOption) applyClient(c *Client) error {
	c.httpDebugWriter = o.w
	return nil
}

func (o HTTPDebugWriterOption) applyFromConfig(f *fromConfigOptions) {
	f.clientOptions = append(f.clientOptions, o)
}

// WithHTTPDebugWriter writes redacted HTTP diagnostics to w. A nil writer disables them.
func WithHTTPDebugWriter(w io.Writer) HTTPDebugWriterOption {
	return HTTPDebugWriterOption{w: w}
}

// WithProxy routes requests through proxyURL. A nil proxyURL uses the proxy
// from the environment.
func WithProxy(proxyURL *url.URL) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.proxyURL = proxyURL
		return nil
	})
}

// WithCustomHeaders sets custom headers for requests to the client's base URL.
// extraHosts covers destinations the base URL does not, notably the OAuth refresh
// endpoint, which uses the configured host even when api_host points elsewhere.
func WithCustomHeaders(headers map[string]string, extraHosts ...string) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.customHeaders = headers
		c.customHeaderExtraHosts = make(map[string]struct{}, len(extraHosts))
		for _, host := range extraHosts {
			c.customHeaderExtraHosts[strings.ToLower(host)] = struct{}{}
		}
		return nil
	})
}

// WithCustomCA configures the client to use a custom CA certificate
func WithCustomCA(caFile string) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.caFile = caFile
		return nil
	})
}

// WithClientCertificate configures the client to use client certificates for mTLS.
// An empty keyFile means certFile is tried as a PKCS#12 bundle, and if it is not
// one, no certificate is sent. password is called only for a bundle that needs one.
func WithClientCertificate(certFile, keyFile string, password func() (string, error)) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.clientCertFile = certFile
		c.clientKeyFile = keyFile
		c.clientCertPassword = password
		return nil
	})
}

// WithSafeRetries overrides gitlab.WithOnlyIdempotentRetries and
// gitlab.WithoutRetries for one request, so a POST or PATCH is also retried on
// 5xx and on network errors after the request was written. Use it only for a
// request that is safe to send twice.
func WithSafeRetries() gitlab.RequestOptionFunc {
	return gitlab.WithRequestRetry(safeRetryPolicy)
}

func safeRetryPolicy(ctx context.Context, resp *http.Response, err error) (bool, error) {
	// An unknown host stays unknown, so match client-go and fail at once.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return false, err
	}
	// The same request meets the same refusal.
	if errors.Is(err, errCrossHostRedirect) {
		return false, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	// WithRequestRetry bypasses gitlab.WithRetryAfterMax, so apply it here.
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests && resp.Header.Get("Ratelimit-Reset") == "" {
		if wait, ok := RetryAfter(resp.Header, time.Now()); ok && wait > 0 {
			return false, nil
		}
	}
	return retryablehttp.DefaultRetryPolicy(ctx, resp, err)
}

// WithInsecureSkipVerify configures the client to skip TLS verification
func WithInsecureSkipVerify(skip bool) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.allowInsecure = skip
		return nil
	})
}

// WithHTTPClient configures the HTTP client
func WithHTTPClient(httpClient *http.Client) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.httpClient = httpClient
		return nil
	})
}

// WithGitLabClient configures the GitLab client
func WithGitLabClient(client *gitlab.Client) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.gitlabClient = client
		return nil
	})
}

// WithBaseURL configures the base URL for the GitLab instance
func WithBaseURL(baseURL string) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.baseURL = baseURL
		return nil
	})
}

// WithUserAgent configures the user agent to use
func WithUserAgent(userAgent string) ClientOption {
	return clientOptionFunc(func(c *Client) error {
		c.userAgent = userAgent
		return nil
	})
}

// FromConfigOption customizes how NewClientFromConfig resolves credentials
// out of config and how it builds the client.
//
// A ClientOption is not a FromConfigOption in general, so callers can't
// override settings that come from config, such as the API host, TLS, or
// custom headers. Only options that config never sets, such as
// WithHTTPDebugWriter, implement both interfaces.
type FromConfigOption interface {
	applyFromConfig(*fromConfigOptions)
}

type fromConfigOptionFunc func(*fromConfigOptions)

func (f fromConfigOptionFunc) applyFromConfig(o *fromConfigOptions) {
	f(o)
}

type fromConfigOptions struct {
	// searchEnvForIdentity controls whether the access token and the
	// is_oauth2 flag may come from the environment (GITLAB_TOKEN,
	// GITLAB_ACCESS_TOKEN, GLAB_IS_OAUTH2) in addition to config. job_token
	// is deliberately excluded from this option: CI_JOB_TOKEN authentication
	// must keep working under CI auto-login regardless.
	searchEnvForIdentity bool

	withoutAuthentication bool

	fallbackCAFile string

	sameHostRedirectsOnly bool

	apiBaseURL string

	verifyTLS bool

	transports *TransportCache

	// clientOptions are applied after the config-derived options. Only
	// options that implement both ClientOption and FromConfigOption, such
	// as HTTPDebugWriterOption, end up here.
	clientOptions []ClientOption
}

// WithoutTokenFromEnvironment resolves the access token and the is_oauth2
// flag from config only, ignoring GITLAB_TOKEN, GITLAB_ACCESS_TOKEN, and
// GLAB_IS_OAUTH2.
//
// Use it wherever glab acts on behalf of another process that inherits the
// user's shell environment, such as a Docker credential helper, so a stray
// environment variable cannot decide which identity the request is made as
// or which auth flow (OAuth2 vs. PAT) it uses. job_token is unaffected, so
// CI_JOB_TOKEN authentication keeps working under CI auto-login.
func WithoutTokenFromEnvironment() FromConfigOption {
	return fromConfigOptionFunc(func(o *fromConfigOptions) {
		o.searchEnvForIdentity = false
	})
}

// WithoutAuthentication builds an unauthenticated client that still uses the
// host's transport settings from config (proxy, CA, client certificate,
// skip_tls_verify, API host, and custom headers). Tokens from config, the
// keyring, and the environment are neither read nor sent, so a missing or
// unreadable keyring entry does not fail the build.
//
// Use it where a missing token is expected, such as the OAuth2 flow in
// `glab auth login`, which sets use_keyring before it stores a token, or
// where only the host's transport is needed, such as the Docker credential
// helper.
func WithoutAuthentication() FromConfigOption {
	return fromConfigOptionFunc(func(o *fromConfigOptions) {
		o.withoutAuthentication = true
	})
}

// WithFallbackCAFile trusts the certificates in path, in addition to the
// system pool, when the host has no ca_cert configured. A file that can't be
// read or holds no certificate is ignored, so the client trusts the system
// pool alone.
func WithFallbackCAFile(path string) FromConfigOption {
	return fromConfigOptionFunc(func(o *fromConfigOptions) {
		o.fallbackCAFile = path
	})
}

// WithSameHostRedirectsOnly makes the client refuse any redirect to a host
// other than the one it requested, besides the refusals every client makes.
//
// Use it where a credential travels in a header net/http does not strip on a
// cross-domain redirect.
func WithSameHostRedirectsOnly() FromConfigOption {
	return fromConfigOptionFunc(func(o *fromConfigOptions) {
		o.sameHostRedirectsOnly = true
	})
}

// WithAPIBaseURL makes the client call baseURL instead of the REST endpoint
// that the host's api_protocol, api_host and subfolder settings give. An empty
// baseURL keeps those settings. It has no effect on a GraphQL client.
func WithAPIBaseURL(baseURL string) FromConfigOption {
	return fromConfigOptionFunc(func(o *fromConfigOptions) {
		o.apiBaseURL = baseURL
	})
}

// WithVerifiedTLS ignores the host's skip_tls_verify and keeps the rest of its
// transport settings (proxy, CA, client certificate).
//
// Use it for a request to a host other than the GitLab host, where the user's
// skip_tls_verify was never meant to apply, such as Artifact Central
// requests that decide which signing keys apt trusts.
func WithVerifiedTLS() FromConfigOption {
	return fromConfigOptionFunc(func(o *fromConfigOptions) {
		o.verifyTLS = true
	})
}

// WithTransportCache makes the client share its connection pool with other
// clients built with the same cache and the same transport settings.
func WithTransportCache(cache *TransportCache) FromConfigOption {
	return fromConfigOptionFunc(func(o *fromConfigOptions) {
		o.transports = cache
	})
}

// organizationIDHeader is spelled as it goes out on the wire. GitLab's
// documentation writes it X-GitLab-Organization-ID; http.Header.Set
// canonicalizes to this form, and header names are case-insensitive.
const organizationIDHeader = "X-Gitlab-Organization-Id"

// validateOrganizationID accepts the positive int64 the Cells HTTP router parses
// the header with. Anything else, including a path or slug, makes the router
// drop the claim and fall back to its other routing rules without reporting
// anything, so rejecting it here is the only place a typo surfaces. Restricting
// the value to digits also keeps a header value from carrying a line break.
func validateOrganizationID(id string) error {
	value, err := strconv.ParseInt(id, 10, 64)
	if err != nil || value <= 0 {
		return fmt.Errorf("invalid GITLAB_ORGANIZATION_ID %q: it must be the positive integer that identifies a GitLab organization", id)
	}
	return nil
}

// NewClientFromConfig initializes the global api with the config data
func NewClientFromConfig(repoHost string, cfg config.Config, isGraphQL bool, userAgent string, opts ...FromConfigOption) (*Client, error) {
	fromCfg := fromConfigOptions{searchEnvForIdentity: true}
	for _, opt := range opts {
		opt.applyFromConfig(&fromCfg)
	}

	apiHost, _ := cfg.Get(repoHost, "api_host")
	if apiHost == "" {
		apiHost = repoHost
	}
	subfolder, _ := cfg.Get(repoHost, "subfolder")

	apiProtocol, _ := cfg.Get(repoHost, "api_protocol")
	if apiProtocol == "" {
		apiProtocol = glinstance.DefaultProtocol
	}

	isOAuth2Cfg, isOAuth2Source, _ := cfg.GetWithSource(repoHost, "is_oauth2", fromCfg.searchEnvForIdentity)

	var token, tokenSource, jobToken string
	if !fromCfg.withoutAuthentication {
		// token and job_token may be backed by the OS keyring. Surface read errors
		// (locked keyring, denied access, unavailable backend) instead of silently
		// treating them as an empty credential, which produces confusing downstream
		// auth errors. A credential that is simply not stored returns "" with no
		// error.
		var err error
		token, tokenSource, err = cfg.GetWithSource(repoHost, "token", fromCfg.searchEnvForIdentity)
		if err != nil {
			return nil, fmt.Errorf("failed to read the access token for %q: %w", repoHost, err)
		}
		jobToken, err = cfg.Get(repoHost, "job_token")
		if err != nil {
			return nil, fmt.Errorf("failed to read the job token for %q: %w", repoHost, err)
		}
	}

	isOAuth2 := isOAuth2Cfg == "true"
	isEnvironmentPAT := tokenSource == "GITLAB_TOKEN" || tokenSource == "GITLAB_ACCESS_TOKEN"
	isEnvironmentOAuth2 := isOAuth2Source == "GLAB_IS_OAUTH2"
	isEnvironmentToken := slices.Contains(config.EnvKeyEquivalence("token"), tokenSource)
	if isEnvironmentPAT && !isEnvironmentOAuth2 {
		isOAuth2 = false
	}
	skipTlsVerify := !fromCfg.verifyTLS && SkipsTLSVerify(cfg, repoHost)
	caCert, _ := cfg.Get(repoHost, "ca_cert")
	if caCert == "" && fromCfg.fallbackCAFile != "" {
		switch data, err := os.ReadFile(fromCfg.fallbackCAFile); {
		case err != nil:
			dbg.Debugf("ignoring fallback CA file %q: %v", fromCfg.fallbackCAFile, err)
		case !x509.NewCertPool().AppendCertsFromPEM(data):
			dbg.Debugf("ignoring fallback CA file %q: it holds no PEM certificate", fromCfg.fallbackCAFile)
		default:
			caCert = fromCfg.fallbackCAFile
		}
	}
	clientCert, _ := cfg.Get(repoHost, "client_cert")
	keyFile, _ := cfg.Get(repoHost, "client_key")
	proxyURL, err := config.ResolveHostProxy(cfg, repoHost)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve proxy: %w", err)
	}

	// Build options based on configuration
	options := []ClientOption{
		WithUserAgent(userAgent),
		WithProxy(proxyURL),
		clientOptionFunc(func(c *Client) error {
			c.transports = fromCfg.transports
			c.sameHostRedirectsOnly = fromCfg.sameHostRedirectsOnly
			return nil
		}),
	}

	headers, err := config.ResolveCustomHeaders(cfg, repoHost)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve custom headers: %w", err)
	}

	// GITLAB_ORGANIZATION_ID is read directly rather than through KeySchema
	// because it has no config-file equivalent: a config key and a flag wait on
	// usage data about how people actually configure a cell. See
	// https://gitlab.com/gitlab-org/cli/-/merge_requests/4385#note_4298775863
	if orgID := os.Getenv("GITLAB_ORGANIZATION_ID"); orgID != "" {
		if err := validateOrganizationID(orgID); err != nil {
			return nil, err
		}
		if headers == nil {
			headers = make(map[string]string, 1)
		}
		headers[organizationIDHeader] = orgID
	}

	// DUO_WORKFLOW_WORKFLOW_ID is an internal contract intentionally not in user-facing
	// env-var docs. Set by GitLab's Workflow service so the API server can correlate
	// CLI traffic back to the originating workflow. Takes precedence over the same
	// header set via config. Read directly rather than via EnvKeyEquivalence because
	// the value is per-process with no config-file equivalent. Skip the header entirely
	// on malformed input (CR/LF/NUL).
	if duoWorkflowID := os.Getenv("DUO_WORKFLOW_WORKFLOW_ID"); duoWorkflowID != "" && !strings.ContainsAny(duoWorkflowID, "\r\n\x00") {
		if headers == nil {
			headers = make(map[string]string, 1)
		}
		headers["X-Gitlab-Duo-Workflow-Id"] = duoWorkflowID
	}

	if len(headers) > 0 {
		// OAuth refresh uses repoHost even when API requests use a separately
		// configured api_host, so allow both destinations.
		options = append(options, WithCustomHeaders(headers, repoHost))
	}

	// determine auth source
	var newAuthSource newAuthSource
	switch {
	case fromCfg.withoutAuthentication:
		newAuthSource = func(*http.Client) (gitlab.AuthSource, error) {
			return gitlab.Unauthenticated{}, nil
		}
	case isOAuth2 && isEnvironmentToken && isEnvironmentOAuth2:
		// GLAB_IS_OAUTH2 marks an environment token that a tool owns and uses
		// without a refresh flow, so the stored login's refresh token is not
		// paired with it. OAUTH_TOKEN alone still keeps the stored session.
		newAuthSource = func(*http.Client) (gitlab.AuthSource, error) {
			return oauth2AccessTokenOnlyAuthSource{token: token, host: repoHost}, nil
		}
	case isOAuth2:
		// If the refresh token can't be read but a usable access token is still
		// present, fall through to access-token-only auth rather than failing
		// the whole client build. Log the read failure (surfaced with DEBUG) so
		// it is not lost; a hard error still occurs at refresh time when renewal
		// is actually attempted.
		refreshToken, refreshErr := cfg.Get(repoHost, "oauth2_refresh_token")
		if refreshErr != nil {
			if token == "" {
				return nil, fmt.Errorf("failed to read the OAuth2 refresh token for %q: %w", repoHost, refreshErr)
			}
			dbg.Debugf("failed to read oauth2_refresh_token for %q: %v", repoHost, refreshErr)
		}
		if refreshToken == "" {
			if token == "" {
				return nil, unauthenticatedError{fmt.Errorf("OAuth2 authentication is configured for %q but no access or refresh token was found (the stored credentials may be missing or incomplete); run `glab auth login --hostname %s` to re-authenticate", repoHost, repoHost)}
			}

			// The stored expiry belongs to the stored token, not one from the environment.
			var expiry time.Time
			if !isEnvironmentToken {
				expiry = storedOAuth2Expiry(cfg, repoHost)
			}

			newAuthSource = func(client *http.Client) (gitlab.AuthSource, error) {
				return oauth2AccessTokenOnlyAuthSource{token: token, host: repoHost, expiry: expiry}, nil
			}
			break
		}

		newAuthSource = func(client *http.Client) (gitlab.AuthSource, error) {
			ts, err := oauth2.NewConfigTokenSource(cfg, client, glinstance.DefaultProtocol, repoHost, fromCfg.searchEnvForIdentity)
			if err != nil {
				return nil, err
			}
			return gitlab.OAuthTokenSource{TokenSource: ts}, nil
		}
	case token != "":
		// Check for PAT first since it's more common than job tokens
		newAuthSource = func(*http.Client) (gitlab.AuthSource, error) {
			return gitlab.AccessTokenAuthSource{Token: token}, nil
		}
	case jobToken != "":
		newAuthSource = func(*http.Client) (gitlab.AuthSource, error) {
			return gitlab.JobTokenAuthSource{Token: jobToken}, nil
		}
	default:
		if config.HostUsesKeyring(cfg, repoHost) {
			return nil, unauthenticatedError{fmt.Errorf("the token for %q is missing from the operating system keyring; run `glab auth login --hostname %s` to re-authenticate", repoHost, repoHost)}
		}

		// NOTE: use an unauthenticated client.
		newAuthSource = func(*http.Client) (gitlab.AuthSource, error) {
			return gitlab.Unauthenticated{}, nil
		}
	}

	var baseURL string
	if isGraphQL {
		baseURL = glinstance.GraphQLEndpoint(repoHost, apiProtocol, apiHost, subfolder)
	} else {
		baseURL = glinstance.APIEndpoint(repoHost, apiProtocol, apiHost, subfolder)
		if fromCfg.apiBaseURL != "" {
			baseURL = fromCfg.apiBaseURL
		}
	}
	options = append(options, WithBaseURL(baseURL))

	if caCert != "" {
		options = append(options, WithCustomCA(caCert))
	}

	if clientCert != "" {
		clientCertPassword := func() (string, error) {
			password, err := cfg.Get(repoHost, "client_cert_password")
			if err != nil {
				return "", fmt.Errorf("failed to read client_cert_password for %q: %w", repoHost, err)
			}
			return password, nil
		}
		options = append(options, WithClientCertificate(clientCert, keyFile, clientCertPassword))
	}

	if skipTlsVerify {
		options = append(options, WithInsecureSkipVerify(skipTlsVerify))
	}

	return NewClient(newAuthSource, append(options, fromCfg.clientOptions...)...)
}

// SkipsTLSVerify reports whether repoHost's skip_tls_verify is set, from the
// configuration file or the environment.
func SkipsTLSVerify(cfg config.Config, repoHost string) bool {
	v, _ := cfg.Get(repoHost, "skip_tls_verify")
	return v == "true" || v == "1"
}

func NewHTTPRequest(ctx context.Context, c *Client, method string, baseURL *url.URL, body io.Reader, headers []string, bodyIsJSON bool) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, baseURL.String(), body)
	if err != nil {
		return nil, err
	}

	// Add any headers passed directly to this function
	for _, h := range headers {
		idx := strings.IndexRune(h, ':')
		if idx == -1 {
			return nil, fmt.Errorf("header %q requires a value separated by ':'", h)
		}
		name, value := h[0:idx], strings.TrimSpace(h[idx+1:])
		if strings.EqualFold(name, "Content-Length") {
			length, err := strconv.ParseInt(value, 10, 0)
			if err != nil {
				return nil, err
			}
			req.ContentLength = length
		} else {
			req.Header.Add(name, value)
		}
	}

	if bodyIsJSON && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}

	if c.Lab().UserAgent != "" {
		req.Header.Set("User-Agent", c.Lab().UserAgent)
	}

	// gitlab.Unauthenticated's Header returns a sentinel error; the go-gitlab
	// client's AllHeadersAuthStrategy skips the header in that case. Mirror
	// that here so `glab api` works on public endpoints without auth.
	if _, ok := c.authSource.(gitlab.Unauthenticated); !ok {
		name, value, err := c.authSource.Header(ctx)
		if err != nil {
			return nil, err
		}
		req.Header.Set(name, value)
	}

	return req, nil
}

// Is404 checks if the error represents a 404 response
func Is404(err error) bool {
	// If the error is a typed response
	errResponse := &gitlab.ErrorResponse{}
	if errors.As(err, &errResponse) &&
		errResponse.Response != nil &&
		errResponse.Response.StatusCode == http.StatusNotFound {
		return true
	}

	// This can also come back as a string 404 from gitlab client-go
	if err != nil && err.Error() == "404 Not Found" {
		return true
	}

	return false
}

// storedOAuth2Expiry reports the expiry recorded for the host, or the zero time
// when there is nothing usable stored. There is no refresh token in this path,
// so an unreadable date is not worth failing the client build over.
func storedOAuth2Expiry(cfg config.Config, repoHost string) time.Time {
	stored, err := cfg.Get(repoHost, "oauth2_expiry_date")
	if err != nil || stored == "" {
		dbg.Debugf("no usable oauth2_expiry_date for %q: %v", repoHost, err)
		return time.Time{}
	}

	expiry, err := oauth2.ParseExpiryDate(stored)
	if err != nil {
		dbg.Debugf("could not parse oauth2_expiry_date for %q: %v", repoHost, err)
		return time.Time{}
	}

	return expiry
}
