package proxy

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/http/httpproxy"

	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/policy"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/verdict"
	"gitlab.com/gitlab-org/cli/internal/text"
)

type certAuthority struct {
	cert    *x509.Certificate
	key     *rsa.PrivateKey
	certDER []byte

	mu    sync.Mutex
	cache map[string]*tls.Certificate
}

func newCertAuthority() (*certAuthority, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "glab Dependency Firewall CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &certAuthority{cert: cert, key: key, certDER: der, cache: map[string]*tls.Certificate{}}, nil
}

// randomSerial returns a cryptographically random 128-bit certificate serial
// number, as recommended by RFC 5280 §4.1.2.2.
func randomSerial() (*big.Int, error) {
	serialBytes := make([]byte, 16)
	if _, err := rand.Read(serialBytes); err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(serialBytes), nil
}

func (ca *certAuthority) leafFor(host string) (*tls.Certificate, error) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if c, ok := ca.cache[host]; ok {
		return c, nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{host},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return nil, err
	}
	leaf := &tls.Certificate{Certificate: [][]byte{der, ca.certDER}, PrivateKey: key}
	ca.cache[host] = leaf
	return leaf, nil
}

type Proxy struct {
	ca       *certAuthority
	listener net.Listener
	upstream *http.Transport
	matcher  Matcher
	checker  policy.Checker

	// upstreamProxyCert is applied after every option has run, so it wraps
	// whichever Proxy func and roots they set.
	upstreamProxyCert *tls.Certificate
	// unwrappedUpstream is upstream before upstreamProxyCert wraps it, so
	// Listen can apply its own options first and then wrap the result.
	unwrappedUpstream *http.Transport

	serversMu sync.Mutex
	servers   []*http.Server

	projectID string

	// ctx is the proxy-lifetime context; it bounds policy checks made on
	// hijacked MITM tunnels, which have no request-scoped context of their
	// own. cancel tears it down on Stop so in-flight checks are cancelled.
	ctx    context.Context
	cancel context.CancelFunc

	// inflight tracks CONNECT tunnels and plain-HTTP handlers. Shutdown skips
	// hijacked connections and Close waits for nothing, so Stop drains this
	// (bounded) before Verdicts(), or a late Block never reaches the CI log.
	inflight sync.WaitGroup
	// clientFirstWait is how long a tunnel waits for the client's first
	// bytes; see defaultClientFirstWait.
	clientFirstWait time.Duration

	mu       sync.Mutex
	verdicts []verdict.Entry
	seen     map[string]struct{}

	warnUpstreamFailure policy.Logf
	blockNotice         policy.Logf
	warnMu              sync.Mutex
	warnedAuthorities   map[string]struct{}

	onVerdict func(verdict.Entry)
}

// tunnelDrainTimeout bounds each of Stop's waits after the proxy context is
// cancelled: for plain-HTTP handlers to return, then for in-flight MITM
// tunnels to finish. A hung upstream or a client that will not close should
// not block shutdown forever; the cancelled context already unblocks policy
// checks, so a well-behaved request finishes well within this window.
const tunnelDrainTimeout = 5 * time.Second

// Option configures a Proxy at construction time.
type Option func(*Proxy)

// WithUpstreamRootCAs overrides the certificate pool the proxy uses to verify
// the upstream registry's TLS certificate, and the certificate of an https://
// outbound proxy in front of it. When unset, the proxy verifies against the
// system trust store.
func WithUpstreamRootCAs(pool *x509.CertPool) Option {
	return func(p *Proxy) {
		p.upstream.TLSClientConfig = &tls.Config{
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"http/1.1"}, // see New(): tunnel is HTTP/1.1
		}
	}
}

// WithUpstreamProxy overrides how the proxy picks an outbound proxy for each
// upstream registry request. When unset, it uses upstreamProxyFromEnvironment.
func WithUpstreamProxy(proxyFunc func(*http.Request) (*url.URL, error)) Option {
	return func(p *Proxy) {
		p.upstream.Proxy = proxyFunc
	}
}

// WithUpstreamProxyFor overrides the outbound proxy for upstream registry
// requests whose URL has the given scheme, such as a package manager's own
// proxy setting. Requests with any other scheme keep the proxy picked before.
func WithUpstreamProxyFor(scheme string, proxyFunc func(*http.Request) (*url.URL, error)) Option {
	return func(p *Proxy) {
		next := p.upstream.Proxy
		p.upstream.Proxy = func(r *http.Request) (*url.URL, error) {
			if r.URL.Scheme == scheme {
				return proxyFunc(r)
			}
			return next(r)
		}
	}
}

// upstreamProxyFromEnvironment reads glab's environment like
// http.ProxyFromEnvironment, but a plain-HTTP request falls back to
// HTTPS_PROXY, the outbound proxy glab documents, when HTTP_PROXY is unset.
func upstreamProxyFromEnvironment() func(*http.Request) (*url.URL, error) {
	// httpproxy.FromEnvironment reads the lowercase names first, unlike
	// http.ProxyFromEnvironment and the rest of glab.
	config := &httpproxy.Config{
		HTTPProxy:  cmp.Or(os.Getenv("HTTP_PROXY"), os.Getenv("http_proxy")),
		HTTPSProxy: cmp.Or(os.Getenv("HTTPS_PROXY"), os.Getenv("https_proxy")),
		NoProxy:    cmp.Or(os.Getenv("NO_PROXY"), os.Getenv("no_proxy")),
		CGI:        os.Getenv("REQUEST_METHOD") != "",
	}
	// In a CGI environment httpproxy refuses any HTTP_PROXY value, so keep going direct there.
	if config.HTTPProxy == "" && !config.CGI {
		config.HTTPProxy = config.HTTPSProxy
	}
	pick := config.ProxyFunc()
	return func(r *http.Request) (*url.URL, error) { return pick(r.URL) }
}

// WithUpstreamFailureWarning sets where the proxy reports a failed upstream
// registry request. It reports each registry authority at most once per
// proxy. When unset, failures are only debug-logged.
func WithUpstreamFailureWarning(warn policy.Logf) Option {
	return func(p *Proxy) {
		p.warnUpstreamFailure = warn
	}
}

// WithVerdictHook registers fn to be called once per newly recorded verdict, as
// it is recorded and before any blocked response is written to the client. The
// job-level proxy uses it to append each verdict to the CI log synchronously, so
// a `ci-summary` that runs immediately after a blocked install still sees the
// block. fn runs on a tunnel goroutine, must be safe for concurrent use, and
// must not call back into the proxy.
func WithVerdictHook(fn func(verdict.Entry)) Option {
	return func(p *Proxy) { p.onVerdict = fn }
}

// WithBlockNotice sets where the proxy reports each package it blocks, at the
// moment it blocks it, so the reason appears next to the package manager's
// own failure rather than only in the summary after it exits.
func WithBlockNotice(notice policy.Logf) Option {
	return func(p *Proxy) {
		p.blockNotice = notice
	}
}

// WithUpstreamProxyCertificate presents cert on the TLS handshake with an
// https:// outbound proxy that requires a client certificate. Registries never
// receive it, and the proxy is still verified against the upstream roots.
func WithUpstreamProxyCertificate(cert tls.Certificate) Option {
	return func(p *Proxy) {
		p.upstreamProxyCert = &cert
	}
}

func New(matcher Matcher, checker policy.Checker, projectID string, opts ...Option) (*Proxy, error) {
	ca, err := newCertAuthority()
	if err != nil {
		return nil, err
	}
	p := &Proxy{
		ca: ca,
		// Upstream verification uses the system trust store by default; the
		// package manager verifies the proxy via its configured CA bundle, and
		// the proxy in turn verifies the real registry.
		//
		// Force HTTP/1.1 upstream: the tunnel we serve back to the client is
		// HTTP/1.1 (bufio.NewReader + http.ReadRequest + resp.Write), so an
		// HTTP/2 response from the upstream would be re-serialized as HTTP/2
		// framing over an HTTP/1 tunnel and the client sees
		// `UnknownProtocol('HTTP/2.0')`.
		//
		// Only the package manager's environment points at this proxy, so the
		// caller's HTTPS_PROXY in glab's own environment cannot loop back here.
		upstream: &http.Transport{
			Proxy: upstreamProxyFromEnvironment(),
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
				NextProtos: []string{"http/1.1"},
			},
			TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
		},
		matcher:           matcher,
		checker:           checker,
		projectID:         projectID,
		seen:              map[string]struct{}{},
		warnedAuthorities: map[string]struct{}{},
		clientFirstWait:   defaultClientFirstWait,
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	for _, opt := range opts {
		opt(p)
	}
	p.unwrappedUpstream = p.upstream.Clone()
	if p.upstreamProxyCert != nil {
		presentCertToProxy(p.upstream, *p.upstreamProxyCert)
	}
	return p, nil
}

func (p *Proxy) CACertificate() *x509.Certificate { return p.ca.cert }

func (p *Proxy) Addr() string {
	if p.listener == nil {
		return ""
	}
	return p.listener.Addr().String()
}

func (p *Proxy) Start() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	p.listener = ln
	p.serve(ln, p.upstream)
	return nil
}

// Listen starts another listener on loopback and returns its address. It
// shares the proxy's CA, matcher, policy checks and verdicts, but its upstream
// requests use a copy of the proxy's transport with opts applied, so the
// job-level proxy can give each package manager the outbound proxy it would
// have used. Only options that configure the upstream transport, such as
// WithUpstreamProxyFor, have an effect. Stop closes it with the rest.
func (p *Proxy) Listen(opts ...Option) (string, error) {
	scoped := &Proxy{upstream: p.unwrappedUpstream.Clone(), upstreamProxyCert: p.upstreamProxyCert}
	for _, opt := range opts {
		opt(scoped)
	}
	if scoped.upstreamProxyCert != nil {
		presentCertToProxy(scoped.upstream, *scoped.upstreamProxyCert)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	p.serve(ln, scoped.upstream)
	return ln.Addr().String(), nil
}

func (p *Proxy) serve(ln net.Listener, upstream *http.Transport) {
	srv := &http.Server{
		Handler:           p.handler(upstream),
		ReadHeaderTimeout: 30 * time.Second,
	}
	p.serversMu.Lock()
	p.servers = append(p.servers, srv)
	p.serversMu.Unlock()
	go func() { _ = srv.Serve(ln) }()
}

func (p *Proxy) Stop() {
	if p.cancel != nil {
		p.cancel()
	}
	p.serversMu.Lock()
	servers := p.servers
	p.servers = nil
	p.serversMu.Unlock()
	if len(servers) > 0 {
		// A plain-HTTP handler forwarding an upload stays blocked reading the
		// client's body even once cancelled, so a stalled client could hold
		// Shutdown open forever.
		ctx, cancel := context.WithTimeout(context.Background(), tunnelDrainTimeout)
		defer cancel()
		var wg sync.WaitGroup
		for _, srv := range servers {
			wg.Go(func() {
				if err := srv.Shutdown(ctx); err != nil {
					dbg.Debugf("dependency firewall proxy shutdown: %v", err)
					_ = srv.Close()
				}
			})
		}
		wg.Wait()
	}
	// Drain inflight (bounded) before the caller reads Verdicts().
	done := make(chan struct{})
	go func() {
		p.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(tunnelDrainTimeout):
		dbg.Debugf("dependency firewall proxy: timed out draining in-flight requests")
	}
}

func (p *Proxy) Verdicts() []verdict.Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]verdict.Entry, len(p.verdicts))
	copy(out, p.verdicts)
	return out
}

func (p *Proxy) record(e verdict.Entry) bool {
	p.mu.Lock()
	if _, ok := p.seen[e.Key()]; ok {
		p.mu.Unlock()
		return false
	}
	p.seen[e.Key()] = struct{}{}
	p.verdicts = append(p.verdicts, e)
	hook := p.onVerdict
	p.mu.Unlock()
	// Called outside the lock: the hook may do I/O — the job-level proxy writes
	// the CI log here so a verdict is durable before the blocked response reaches
	// the client — and must not re-enter record while the lock is held.
	if hook != nil {
		hook(e)
	}
	return true
}

func (p *Proxy) recordBlock(e verdict.Entry, checkFailed bool) {
	// The caching checker already warns about a failed check, and its reason
	// is the raw API error.
	if !p.record(e) || checkFailed || p.blockNotice == nil {
		return
	}
	msg := strings.TrimSpace("dependency firewall blocked " + text.SanitizeInline(e.Package) + " " + text.SanitizeInline(e.Version))
	if reason := strings.TrimSuffix(text.SanitizeInline(e.Reason), "."); reason != "" {
		msg += ": " + reason
	}
	p.warnMu.Lock()
	defer p.warnMu.Unlock()
	p.blockNotice("%s. The summary at the end of this command lists every blocked package.\n", msg)
}

func (p *Proxy) warnUpstreamFailureOnce(authority string, err error) {
	if p.warnUpstreamFailure == nil {
		return
	}
	// The sink runs under warnMu so tunnels never write to it concurrently.
	p.warnMu.Lock()
	defer p.warnMu.Unlock()
	if _, ok := p.warnedAuthorities[authority]; ok {
		return
	}
	p.warnedAuthorities[authority] = struct{}{}
	p.warnUpstreamFailure("warning: dependency firewall request to registry %s failed: %v\n", authority, err)
}

// inboundBody records whether reading the package manager's request body
// failed, which the upstream round trip reports as its own error.
type inboundBody struct {
	io.ReadCloser
	readFailed atomic.Bool
}

func (b *inboundBody) Read(buf []byte) (int, error) {
	n, err := b.ReadCloser.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		b.readFailed.Store(true)
	}
	return n, err
}

func (p *Proxy) handler(upstream *http.Transport) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodConnect:
			p.handleConnect(w, r, upstream)
		case r.URL.IsAbs() && r.URL.Scheme == "http":
			p.handlePlain(w, r, upstream)
		default:
			http.Error(w, "only CONNECT and absolute-form http:// requests are supported", http.StatusMethodNotAllowed)
		}
	}
}

// plainBlockDrainTimeout keeps a stalled blocked upload from holding its connection open.
const plainBlockDrainTimeout = 2 * time.Second

var errUnpromptedSwitch = errors.New("registry switched protocols without being asked")

// handlePlain serves an absolute-form request for an http:// URL, which a
// client sends to its proxy in place of CONNECT, through the same policy
// check as a tunnelled request.
func (p *Proxy) handlePlain(w http.ResponseWriter, r *http.Request, upstream *http.Transport) {
	p.inflight.Add(1)
	defer p.inflight.Done()

	// Drop any upgrade offer rather than refuse it: libcurl offers h2c on every
	// request. With no Upgrade header ReverseProxy answers an upstream 101 with
	// 502 instead of splicing the client past the policy check.
	r.Header.Del("Upgrade")

	// Stop cancels the proxy context; tie this request to it so a slow check
	// or upstream round trip ends then. A client stalling mid-upload is left
	// to Stop's bounded Shutdown.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(p.ctx, cancel)() //nolint:contextcheck // Stop's proxy context must also end this request
	r = r.WithContext(ctx)

	if ecosystem, reason, _, ok := p.admit(ctx, r); !ok {
		contentType, body := blockBody(ecosystem, reason)
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set(firewallHeader, "blocked")
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, body)
		// Flush before draining so a client still uploading reads the 403 at once.
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		_ = rc.SetReadDeadline(time.Now().Add(plainBlockDrainTimeout))
		drainAndClose(r.Body)
		return
	}
	authority := r.URL.Host
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.Header.Set(firewallHeader, "allowed")
		},
		Transport: upstream,
		// Any 101 is unprompted once Upgrade is dropped. Refusing it here makes
		// ReverseProxy close the upstream connection, which its own 502 leaves open.
		ModifyResponse: func(res *http.Response) error {
			if res.StatusCode == http.StatusSwitchingProtocols {
				return errUnpromptedSwitch
			}
			return nil
		},
		ErrorLog: log.New(debugLog{}, "", 0),
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			dbg.Debugf("dependency firewall proxy: upstream request to %s failed: %v", authority, err)
			// net/http cancels the request when the client's connection drops,
			// as Stop does; neither is a registry failure.
			if req.Context().Err() == nil {
				p.warnUpstreamFailureOnce(authority, err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

// debugLog sends ReverseProxy's own messages, such as a registry dropping the
// connection mid-response, to the debug log rather than glab's stderr.
type debugLog struct{}

func (debugLog) Write(b []byte) (int, error) {
	dbg.Debugf("dependency firewall proxy: %s", bytes.TrimSuffix(b, []byte("\n")))
	return len(b), nil
}

func (p *Proxy) handleConnect(w http.ResponseWriter, r *http.Request, upstream *http.Transport) {
	authority := r.Host
	if r.URL.Host != "" {
		authority = r.URL.Host
	}
	host, _, err := net.SplitHostPort(authority)
	if err != nil {
		host = authority
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	// Track the tunnel so Stop can drain in-flight ones before the caller
	// snapshots Verdicts(): http.Server.Shutdown does not wait for hijacked
	// connections, so without this a policy check completing after the child
	// exits could record a Block that never reaches the CI log. Add before
	// Hijack: until then Shutdown waits for this request, so Stop cannot reach
	// Wait first.
	p.inflight.Add(1)
	defer p.inflight.Done()
	clientConn, brw, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()

	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	// Read on from clientConn, not through brw, which still reads through the
	// server's own connection reader.
	early, _ := brw.Reader.Peek(brw.Reader.Buffered())
	br := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(slices.Clone(early)), clientConn), maxClientHello)
	kind, ok := classifyTunnel(clientConn, br, p.clientFirstWait)
	if !ok {
		return
	}
	if kind == tunnelSilent {
		if p.relayServerFirst(p.ctx, clientConn, br, authority, upstream) {
			return
		}
		if kind, ok = classifyTunnel(clientConn, br, p.clientFirstWait); !ok {
			return
		}
	}
	client := &bufferedConn{Conn: clientConn, r: br}
	switch kind {
	case tunnelRelay:
		p.relay(p.ctx, clientConn, br, authority, upstream)
		return
	case tunnelHTTP:
		p.serveTunnel(p.ctx, client, "http", authority, upstream)
		return
	}

	leaf, err := p.ca.leafFor(host)
	if err != nil {
		return
	}
	tlsConn := tls.Server(client, &tls.Config{Certificates: []tls.Certificate{*leaf}}) //nolint:gosec // leaf cert dictates negotiated version; min version not required for localhost MITM
	if err := tlsConn.Handshake(); err != nil {
		return
	}
	defer tlsConn.Close()

	// A hijacked MITM tunnel outlives the CONNECT request and serves many
	// requests, so r.Context() (cancelled when handleConnect returns) is the
	// wrong lifetime. Use the proxy-lifetime context, which Stop cancels.
	p.serveTunnel(p.ctx, tlsConn, "https", authority, upstream)
}

// badGatewayResponse answers a tunnelled request whose registry round trip
// failed, as handlePlain's 502 does. twine, pip, Maven and Gradle print the
// reason phrase, so it names the firewall: a bare Bad Gateway reads as the
// registry's own answer.
const badGatewayResponse = "HTTP/1.1 502 GitLab Dependency Firewall could not get a response from the registry\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"

func (p *Proxy) serveTunnel(ctx context.Context, conn net.Conn, scheme, authority string, upstream *http.Transport) {
	br := bufio.NewReader(conn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}

		req.URL.Scheme = scheme
		req.URL.Host = authority
		req.RequestURI = ""
		req.Header.Del("Accept-Encoding")
		// A WebSocket carries no package requests, so once its opening request
		// passes the check it is relayed. Any other upgrade offer is dropped,
		// as handlePlain does, so the requests that follow are still HTTP/1.1
		// and still checked: libcurl offers h2c on every plain-HTTP request.
		websocket := httpguts.HeaderValuesContainsToken(req.Header["Upgrade"], "websocket")
		if !websocket {
			req.Header.Del("Upgrade")
		}

		if ecosystem, reason, checkFailed, ok := p.admit(ctx, req); !ok {
			_, _ = io.WriteString(conn, blockResponse(ecosystem, reason, checkFailed))
			drainAndClose(req.Body)
			return
		}
		req.Header.Set(firewallHeader, "allowed")
		var inbound *inboundBody
		if req.Body != nil && req.Body != http.NoBody {
			inbound = &inboundBody{ReadCloser: req.Body}
			req.Body = inbound
		}

		resp, err := upstream.RoundTrip(req)
		if err != nil {
			dbg.Debugf("dependency firewall proxy: upstream request to %s failed: %v", authority, err)
			// A package manager that aborts its own upload is not a registry failure.
			if inbound == nil || !inbound.readFailed.Load() {
				p.warnUpstreamFailureOnce(authority, err)
			}
			// On a dropped connection twine retries with an upload body it has
			// already spent, and the check then waits for bytes that never come.
			_, _ = io.WriteString(conn, badGatewayResponse)
			return
		}

		if resp.StatusCode == http.StatusSwitchingProtocols {
			// net/http hands back the switched connection as the body, so
			// reading it to the end would never return.
			if websocket {
				p.relayUpgraded(ctx, conn, br, resp)
			}
			resp.Body.Close()
			return
		}

		if isStreamable(resp) {
			err := resp.Write(conn)
			resp.Body.Close()
			if err != nil {
				return
			}
			continue
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			dbg.Debugf("dependency firewall proxy: reading the response from %s failed: %v", authority, err)
			p.warnUpstreamFailureOnce(authority, err)
			_, _ = io.WriteString(conn, badGatewayResponse)
			return
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		if resp.Uncompressed {
			resp.Header.Del("Content-Encoding")
		}
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		resp.TransferEncoding = nil
		if err := resp.Write(conn); err != nil {
			return
		}
	}
}

// admit matches req and checks it against policy, recording the verdict. It
// returns ok=false when req must not reach the upstream, with the ecosystem,
// the reason to show the package manager, and whether the policy check itself
// failed.
func (p *Proxy) admit(ctx context.Context, req *http.Request) (string, string, bool, bool) {
	// Match before the round trip: an upload carries its identity in the
	// body, which the matcher reads and restores before RoundTrip.
	m := p.matcher.Match(req)

	if m.Matched && !m.Pass {
		// The matcher recognized an in-scope request but did not clear it
		// for the policy check — e.g. an over-limit upload body it could
		// not inspect. Fail closed.
		p.recordBlock(verdict.Entry{
			Package: m.Coordinate.Name,
			Version: m.Coordinate.Version,
			Verdict: verdict.Blocked,
			Status:  http.StatusForbidden,
			Reason:  m.Reason,
		}, false)
		return m.Coordinate.Ecosystem, m.Reason, false, false
	}
	if !m.Matched {
		return "", "", false, true
	}
	res, coordinate := p.checkPolicy(ctx, m)
	if res.Blocked() {
		p.recordBlock(verdict.Entry{
			Package: coordinate.Name,
			Version: coordinate.Version,
			Verdict: verdict.Blocked,
			Status:  http.StatusForbidden,
			Reason:  res.Reason,
		}, res.CheckFailed)
		reason := res.Reason
		switch {
		case res.Internal:
			reason = policy.InternalErrorPhrase(coordinate)
		case res.CheckFailed:
			reason = checkFailedReason
		}
		return m.Coordinate.Ecosystem, reason, res.CheckFailed, false
	}
	if res.Verdict == verdict.Warning {
		// Status is left unset: a warning allows the request through, but
		// the upstream round trip has not happened yet, so the real response
		// status is unknown here. Recording StatusOK would be a guess that
		// could contradict a later non-200 upstream response.
		p.record(verdict.Entry{
			Package: coordinate.Name,
			Version: coordinate.Version,
			Verdict: verdict.Warning,
			Reason:  res.Reason,
		})
	}
	return "", "", false, true
}

// maxConcurrentChecks bounds how many of one request's candidate coordinates
// are checked at once, so enumeration doesn't flood the policy endpoint.
const maxConcurrentChecks = 4

// checkPolicy checks every candidate coordinate m carries and returns the
// strongest verdict, with the coordinate it belongs to; a block always wins.
// All candidates share one overall policy.CheckTimeout deadline so a slow
// backend bounds total latency instead of compounding per candidate. The
// primary coordinate goes first, so a block on it or a failing backend costs
// one call; the alternates then start in order, a few at a time, and the loop
// starts no more once it sees one blocked or failed. The verdicts are read in
// candidate order, so the result doesn't depend on which check returns first.
func (p *Proxy) checkPolicy(ctx context.Context, m Match) (policy.Result, policy.Coordinate) {
	ctx, cancel := context.WithTimeout(ctx, policy.CheckTimeout)
	defer cancel()

	candidates := append([]policy.Coordinate{m.Coordinate}, m.Alternates...)
	results := make([]policy.Result, len(candidates))
	errs := make([]error, len(candidates))
	var decided atomic.Bool
	check := func(i int) {
		// An alternate's goroutine is outside net/http's recover, so a panicking
		// checker would end glab. The value stays out of the block reason.
		defer func() {
			if r := recover(); r != nil {
				dbg.Debugf("dependency firewall policy check panicked for %s: %v\n%s", candidates[i].Key(), r, debug.Stack())
				errs[i] = policy.ErrCheckPanicked
			}
			if errs[i] != nil || results[i].Blocked() {
				decided.Store(true)
			}
		}()
		results[i], errs[i] = p.checker.Check(ctx, policy.Request{Coordinate: candidates[i], ProjectID: p.projectID, Operation: m.Operation})
	}
	check(0)
	if !decided.Load() {
		slots := make(chan struct{}, maxConcurrentChecks)
		var wg sync.WaitGroup
		for i := 1; i < len(candidates); i++ {
			slots <- struct{}{}
			// Candidates start in order, so a decided one is earlier than i
			// and the read below returns before reaching i.
			if decided.Load() {
				break
			}
			wg.Go(func() {
				defer func() { <-slots }()
				check(i)
			})
		}
		wg.Wait()
	}

	strongest := policy.Result{}
	strongestCoordinate := m.Coordinate

	for i, coordinate := range candidates {
		res, err := results[i], errs[i]
		if errors.Is(err, policy.ErrCheckPanicked) {
			return policy.InternalErrorResult(m.Coordinate), m.Coordinate
		}
		if err != nil {
			// Fail closed, naming the request's own coordinate rather than the
			// invented candidate that errored.
			dbg.Debugf("dependency firewall policy check failed for %s: %v", coordinate.Key(), err)
			return policy.Result{
				Verdict:     verdict.Blocked,
				Reason:      fmt.Sprintf("policy check failed: %v", err),
				CheckFailed: true,
			}, m.Coordinate
		}
		if res.Blocked() {
			// A failed check says nothing about the candidate, so name the request.
			if res.Internal {
				return policy.InternalErrorResult(m.Coordinate), m.Coordinate
			}
			if res.CheckFailed {
				return res, m.Coordinate
			}
			return res, coordinate
		}
		if res.Verdict == verdict.Warning && strongest.Verdict == verdict.Allowed {
			strongest, strongestCoordinate = res, coordinate
		}
	}
	return strongest, strongestCoordinate
}

// blockDrainLimit bounds how much of a blocked upload's request body the proxy
// reads and discards before closing the connection. On a blocked upload the
// client may still be streaming its (potentially large) body; a bare Close
// leaves those bytes unread, so some clients see a connection reset and never
// read the synthesized 403. Draining a bounded amount lets the client's write
// drain and its read of the 403 succeed, while the cap keeps a hostile or huge
// upload from tying up the tunnel goroutine.
const blockDrainLimit = 1 << 20 // 1 MiB

// drainAndClose reads and discards up to blockDrainLimit bytes from body, then
// closes it. body may be nil. It is used after a synthesized 403 so the client
// reliably reads the block response instead of hitting a connection reset from
// unread request bytes.
func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, blockDrainLimit))
	_ = body.Close()
}

// binaryArtifactExts are the download suffixes that identify a package
// artifact payload across ecosystems. A response for one of these is streamed
// straight to the client rather than buffered for inspection, regardless of
// its Content-Type: some registries serve them with a text or otherwise
// unhelpful type (for example files.pythonhosted.org serves wheels as
// binary/octet-stream and crates.io serves .crate files as application/gzip).
//
// The Maven entries are the binary members of mavenPrimaryExts; ".pom" is
// omitted because it is small XML metadata, not an artifact payload.
var binaryArtifactExts = []string{
	".whl", ".crate", ".tgz", ".tar.gz", ".tar.bz2", ".zip", ".gem",
	".jar", ".war", ".aar", ".ear", ".exe", ".klib", ".nar", ".hpi", ".jpi", ".nupkg",
}

// binaryContentTypes are the Content-Type prefixes that identify a binary
// artifact payload. These cover the octet-stream and archive types registries
// return for package downloads, including the application/java-archive that
// repo1.maven.org returns for .jar/.war. Metadata/index responses
// (application/json, text/html) are deliberately excluded so they still take
// the buffer-and-rewrite path that fixes up Content-Length after the
// transport's automatic decompression.
var binaryContentTypes = []string{
	"application/octet-stream",
	"binary/octet-stream",
	"application/gzip",
	"application/x-gzip",
	"application/zip",
	"application/java-archive",
}

// isStreamable reports whether resp is a binary package payload that can be
// streamed straight to the client rather than buffered for the
// Content-Length/Content-Encoding fixup. Buffering large artifacts would stall
// the tunnel and can trip a client read-timeout on multi-megabyte downloads,
// so genuine artifacts are streamed; but the streaming path writes the
// response verbatim, so it is only safe when the response is self-delimiting
// and needs no rewrite:
//
//   - Known Content-Length. The proxy strips the client's Accept-Encoding and
//     the transport may transparently decompress the body, leaving
//     ContentLength == -1. Writing an unknown-length body over the keep-alive
//     HTTP/1.1 tunnel gives the client no framing to detect end-of-body, so it
//     stalls until its read timeout. Those responses must take the buffered
//     path, which sets Content-Length.
//   - Not transport-decompressed (resp.Uncompressed == false). When the
//     transport gunzipped the body it also dropped Content-Length and left a
//     now-inaccurate Content-Encoding, both of which only the buffered path
//     repairs.
//
// Real artifacts (wheels, crates, tarballs, gems, jars) are served
// pre-compressed with an accurate Content-Length and are not
// transport-decompressed, so they stream; metadata/index responses and the
// PEP 658 ".whl.metadata" sidecar (served without a length and often gzipped)
// fall through to buffering.
func isStreamable(resp *http.Response) bool {
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	if resp.ContentLength < 0 || resp.Uncompressed {
		return false
	}
	if !isBinaryArtifact(resp) {
		return false
	}
	return true
}

// isBinaryArtifact reports whether resp looks like a binary package payload,
// by request path suffix or Content-Type. Metadata/index responses
// (application/json, text/html) are deliberately excluded.
func isBinaryArtifact(resp *http.Response) bool {
	path := resp.Request.URL.Path
	for _, ext := range binaryArtifactExts {
		if strings.HasSuffix(path, ext) {
			return true
		}
	}
	contentType := resp.Header.Get("Content-Type")
	for _, ct := range binaryContentTypes {
		if strings.HasPrefix(contentType, ct) {
			return true
		}
	}
	return false
}
