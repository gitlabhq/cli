//go:build !integration

package proxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/policy"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/verdict"
)

const h2cPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

// serveTCP accepts connections on a loopback port and hands each to handle.
func serveTCP(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				handle(conn)
			}()
		}
	}()
	return ln.Addr().String()
}

func echo(conn net.Conn) { _, _ = io.Copy(conn, conn) }

// connectVia opens a CONNECT tunnel to authority through the proxy at addr.
func connectVia(t *testing.T, addr, authority string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	_, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", authority, authority)
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Zero(t, br.Buffered())
	return conn
}

// startTunnelProxy waits long enough for a test client's first bytes even on
// a busy runner. Tests of what happens after the wait use
// startTunnelProxyWaiting with a short one.
func startTunnelProxy(t *testing.T, checker policy.Checker, opts ...Option) *Proxy {
	t.Helper()
	return startTunnelProxyWaiting(t, 2*time.Second, checker, opts...)
}

func startTunnelProxyWaiting(t *testing.T, wait time.Duration, checker policy.Checker, opts ...Option) *Proxy {
	t.Helper()
	p, err := New(stubMatcher{}, checker, "group/proj", opts...)
	require.NoError(t, err)
	p.clientFirstWait = wait
	require.NoError(t, p.Start())
	t.Cleanup(p.Stop)
	return p
}

func assertEchoed(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	_, err := io.WriteString(conn, payload)
	require.NoError(t, err)
	got := make([]byte, len(payload))
	_, err = io.ReadFull(conn, got)
	require.NoError(t, err)
	assert.Equal(t, payload, string(got))
}

func TestTunnelRelaysH2CUnchanged(t *testing.T) {
	t.Parallel()
	target := serveTCP(t, echo)
	p := startTunnelProxy(t, stubChecker{})

	assertEchoed(t, connectVia(t, p.Addr(), target), h2cPreface+"frames")
}

func TestTunnelRelaysOtherProtocolsUnchanged(t *testing.T) {
	t.Parallel()
	target := serveTCP(t, echo)
	p := startTunnelProxy(t, stubChecker{})

	assertEchoed(t, connectVia(t, p.Addr(), target), "\x00\x01binary")
}

func TestTunnelRelaysWhenTheServerSpeaksFirst(t *testing.T) {
	t.Parallel()
	target := serveTCP(t, func(conn net.Conn) { _, _ = io.WriteString(conn, "220 ready\r\n") })
	p := startTunnelProxyWaiting(t, 200*time.Millisecond, stubChecker{})

	line, err := bufio.NewReader(connectVia(t, p.Addr(), target)).ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "220 ready\r\n", line)
}

// getBlocked sends a request for a tarball through conn, in the given parts,
// and returns the response status.
func getBlocked(t *testing.T, conn net.Conn, authority string, gap time.Duration, parts ...string) int {
	t.Helper()
	for i, part := range parts {
		if i > 0 {
			time.Sleep(gap)
		}
		_, err := io.WriteString(conn, part)
		require.NoError(t, err)
	}
	_, err := fmt.Fprintf(conn, "Host: %s\r\n\r\n", authority)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	return resp.StatusCode
}

func TestTunnelChecksAClientThatSpeaksLate(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "TARBALL")
	}))
	t.Cleanup(upstream.Close)
	authority := upstream.Listener.Addr().String()
	p := startTunnelProxyWaiting(t, 200*time.Millisecond, stubChecker{result: policy.Result{Verdict: verdict.Blocked, Reason: "nope"}})

	conn := connectVia(t, p.Addr(), authority)
	time.Sleep(2 * p.clientFirstWait)

	assert.Equal(t, http.StatusForbidden, getBlocked(t, conn, authority, 0, "GET /left-pad-1.3.0.tgz HTTP/1.1\r\n"))
	verdicts := p.Verdicts()
	require.Len(t, verdicts, 1)
	assert.Equal(t, verdict.Blocked, verdicts[0].Verdict)
}

func TestTunnelChecksAClientThatSpeaksLateAfterTheTargetHangsUp(t *testing.T) {
	t.Parallel()
	authority := serveTCP(t, func(net.Conn) {})
	p := startTunnelProxyWaiting(t, 200*time.Millisecond, stubChecker{result: policy.Result{Verdict: verdict.Blocked, Reason: "nope"}})

	conn := connectVia(t, p.Addr(), authority)
	time.Sleep(2 * p.clientFirstWait)

	assert.Equal(t, http.StatusForbidden, getBlocked(t, conn, authority, 0, "GET /left-pad-1.3.0.tgz HTTP/1.1\r\n"))
	require.Len(t, p.Verdicts(), 1)
}

func TestTunnelChecksARequestLineSplitAcrossWrites(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "TARBALL")
	}))
	t.Cleanup(upstream.Close)
	authority := upstream.Listener.Addr().String()
	p := startTunnelProxy(t, stubChecker{result: policy.Result{Verdict: verdict.Blocked, Reason: "nope"}})

	conn := connectVia(t, p.Addr(), authority)

	assert.Equal(t, http.StatusForbidden, getBlocked(t, conn, authority, 50*time.Millisecond, "GE", "T /left-pad-1.3.0.tgz HTTP/1.1\r\n"))
	require.Len(t, p.Verdicts(), 1)
}

func TestTunnelChecksARequestLineWhoseMethodEndsAfterTheWait(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "TARBALL")
	}))
	t.Cleanup(upstream.Close)
	authority := upstream.Listener.Addr().String()
	p := startTunnelProxyWaiting(t, 200*time.Millisecond, stubChecker{result: policy.Result{Verdict: verdict.Blocked, Reason: "nope"}})

	conn := connectVia(t, p.Addr(), authority)

	assert.Equal(t, http.StatusForbidden, getBlocked(t, conn, authority, 2*p.clientFirstWait, "GE", "T /left-pad-1.3.0.tgz HTTP/1.1\r\n"))
	require.Len(t, p.Verdicts(), 1)
}

// startTLSTarget serves TLS for localhost with a certificate from its own CA,
// offering only protos, and writes "ok" after the handshake.
func startTLSTarget(t *testing.T, protos ...string) (string, *x509.CertPool) {
	t.Helper()
	ca, err := newCertAuthority()
	require.NoError(t, err)
	leaf, err := ca.leafFor("localhost")
	require.NoError(t, err)
	cfg := &tls.Config{Certificates: []tls.Certificate{*leaf}, NextProtos: protos, MinVersion: tls.VersionTLS12}
	addr := serveTCP(t, func(conn net.Conn) {
		tlsConn := tls.Server(conn, cfg)
		if tlsConn.Handshake() == nil {
			_, _ = io.WriteString(tlsConn, "ok")
		}
	})
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	return addr, roots
}

func TestTunnelRelaysTLSThatCannotCarryHTTP1(t *testing.T) {
	t.Parallel()
	target, roots := startTLSTarget(t, "h2")
	p := startTunnelProxy(t, stubChecker{})

	conn := tls.Client(connectVia(t, p.Addr(), target), &tls.Config{
		ServerName: "localhost", RootCAs: roots, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12,
	})
	require.NoError(t, conn.Handshake(), "the target's own certificate reaches the client")
	assert.Equal(t, "h2", conn.ConnectionState().NegotiatedProtocol)
	got, err := io.ReadAll(conn)
	require.NoError(t, err)
	assert.Equal(t, "ok", string(got))
}

func TestTunnelInterceptsTLSThatCanCarryHTTP1(t *testing.T) {
	t.Parallel()
	target, _ := startTLSTarget(t, "h2", "http/1.1")
	p := startTunnelProxy(t, stubChecker{})

	conn := tls.Client(connectVia(t, p.Addr(), target), &tls.Config{
		ServerName: "localhost", NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12,
		InsecureSkipVerify: true, //nolint:gosec // the test checks who issued the certificate
	})
	require.NoError(t, conn.Handshake())
	assert.Equal(t, p.CACertificate().Subject, conn.ConnectionState().PeerCertificates[0].Issuer)
}

func TestTunnelChecksPlainHTTP(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "INDEX")
	}))
	t.Cleanup(upstream.Close)
	authority := upstream.Listener.Addr().String()
	p := startTunnelProxy(t, stubChecker{result: policy.Result{Verdict: verdict.Blocked, Reason: "nope"}})

	conn := connectVia(t, p.Addr(), authority)
	br := bufio.NewReader(conn)
	get := func(path string) (int, string) {
		t.Helper()
		_, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, authority)
		require.NoError(t, err)
		resp, err := http.ReadResponse(br, nil)
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	status, body := get("/left-pad")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "INDEX", body)
	status, _ = get("/left-pad/-/left-pad-1.3.0.tgz")
	assert.Equal(t, http.StatusForbidden, status)
	verdicts := p.Verdicts()
	require.Len(t, verdicts, 1)
	assert.Equal(t, verdict.Blocked, verdicts[0].Verdict)
}

// serveUpgrade answers a request that offers an upgrade with a 101 and then
// echoes the switched connection, and any other request with the Upgrade
// header it got.
func serveUpgrade(t *testing.T) string {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			_, _ = io.WriteString(w, "no upgrade")
			return
		}
		conn, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: %s\r\nConnection: Upgrade\r\n\r\n", r.Header.Get("Upgrade"))
		_ = brw.Flush()
		_, _ = io.Copy(conn, brw)
	}))
	t.Cleanup(upstream.Close)
	return upstream.Listener.Addr().String()
}

func TestTunnelRelaysAWebSocketAfterItsRequestIsChecked(t *testing.T) {
	t.Parallel()
	authority := serveUpgrade(t)
	p := startTunnelProxy(t, stubChecker{})

	conn := connectVia(t, p.Addr(), authority)
	_, err := fmt.Fprintf(conn, "GET /cable HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", authority)
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	assert.Equal(t, "websocket", resp.Header.Get("Upgrade"))
	require.Zero(t, br.Buffered())

	assertEchoed(t, conn, "frame")
}

func TestTunnelBlocksAWebSocketWhoseRequestIsBlocked(t *testing.T) {
	t.Parallel()
	authority := serveUpgrade(t)
	p := startTunnelProxy(t, stubChecker{result: policy.Result{Verdict: verdict.Blocked, Reason: "nope"}})

	conn := connectVia(t, p.Addr(), authority)
	_, err := fmt.Fprintf(conn, "GET /left-pad-1.3.0.tgz HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", authority)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	verdicts := p.Verdicts()
	require.Len(t, verdicts, 1)
	assert.Equal(t, verdict.Blocked, verdicts[0].Verdict)
}

func TestTunnelDropsOtherUpgradeOffers(t *testing.T) {
	t.Parallel()
	authority := serveUpgrade(t)
	p := startTunnelProxy(t, stubChecker{})

	conn := connectVia(t, p.Addr(), authority)
	_, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAoAAAAAIAAAAA\r\n\r\n", authority)
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, resp.StatusCode, "the connection must stay HTTP/1.1, so later requests are still checked")
	assert.Equal(t, "no upgrade", string(body))
}

func TestTunnelRelayUsesTheOutboundProxy(t *testing.T) {
	t.Parallel()
	target := serveTCP(t, echo)
	corporate := startCorporateProxy(t, "corp", "secret")
	p := startTunnelProxy(t, stubChecker{}, WithUpstreamProxy(http.ProxyURL(corporate.URL(t, "corp", "secret"))))

	assertEchoed(t, connectVia(t, p.Addr(), target), h2cPreface)
	assert.Equal(t, []string{target}, corporate.Tunnels())
}

func TestTunnelRelayUsesATLSOutboundProxy(t *testing.T) {
	t.Parallel()
	target := serveTCP(t, echo)
	corporate, corporateCA := startTLSCorporateProxy(t, "relay", "tunnel", nil)
	roots := x509.NewCertPool()
	roots.AddCert(corporateCA)
	p := startTunnelProxy(t, stubChecker{},
		WithUpstreamRootCAs(roots), WithUpstreamProxy(http.ProxyURL(corporate.URL(t, "relay", "tunnel"))))

	assertEchoed(t, connectVia(t, p.Addr(), target), h2cPreface)
	assert.Equal(t, []string{target}, corporate.Tunnels())
}

func TestTunnelRelayFailsWhenTheOutboundProxyRefuses(t *testing.T) {
	t.Parallel()
	target := serveTCP(t, echo)
	corporate := startCorporateProxy(t, "corp", "secret")
	p := startTunnelProxy(t, stubChecker{}, WithUpstreamProxy(http.ProxyURL(corporate.URL(t, "corp", "wrong"))))

	conn := connectVia(t, p.Addr(), target)
	_, err := io.WriteString(conn, h2cPreface)
	require.NoError(t, err)
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the tunnel closes rather than going direct")
	assert.Empty(t, corporate.Tunnels())
}

func TestTunnelRelayUsesASOCKS5OutboundProxy(t *testing.T) {
	t.Parallel()
	target := serveTCP(t, echo)
	targets := make(chan string, 1)
	socks := serveTCP(t, func(conn net.Conn) { serveSOCKS5(conn, targets) })
	p := startTunnelProxy(t, stubChecker{}, WithUpstreamProxy(http.ProxyURL(&url.URL{Scheme: "socks5", Host: socks})))

	assertEchoed(t, connectVia(t, p.Addr(), target), h2cPreface)
	assert.Equal(t, target, <-targets)
}

// replyAfterEOF reads until the client half-closes, then replies.
func replyAfterEOF(conn net.Conn) {
	got, err := io.ReadAll(conn)
	if err == nil {
		_, _ = io.WriteString(conn, "got "+string(got))
	}
}

func TestTunnelRelayPassesOnAHalfClose(t *testing.T) {
	t.Parallel()
	direct := func(*testing.T) []Option { return nil }
	socks5 := func(t *testing.T) []Option {
		t.Helper()
		socks := serveTCP(t, func(conn net.Conn) { serveSOCKS5(conn, make(chan string, 1)) })
		return []Option{WithUpstreamProxy(http.ProxyURL(&url.URL{Scheme: "socks5", Host: socks}))}
	}
	for name, opts := range map[string]func(*testing.T) []Option{"direct": direct, "socks5": socks5} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target := serveTCP(t, replyAfterEOF)
			p := startTunnelProxy(t, stubChecker{}, opts(t)...)

			conn := connectVia(t, p.Addr(), target)
			_, err := io.WriteString(conn, "\x00\x01binary")
			require.NoError(t, err)
			tcp, ok := conn.(*net.TCPConn)
			require.True(t, ok)
			require.NoError(t, tcp.CloseWrite())
			got, err := io.ReadAll(conn)
			require.NoError(t, err)
			assert.Equal(t, "got \x00\x01binary", string(got))
		})
	}
}

// serveSOCKS5 serves one SOCKS5 CONNECT to an IPv4 address without
// authentication, and sends the target it reached to targets.
func serveSOCKS5(conn net.Conn, targets chan<- string) {
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(conn, greeting); err != nil {
		return
	}
	if _, err := io.ReadFull(conn, make([]byte, greeting[1])); err != nil {
		return
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return
	}
	req := make([]byte, 10) // version, command, reserved, IPv4 type, address, port
	if _, err := io.ReadFull(conn, req); err != nil || req[3] != 1 {
		return
	}
	addr := net.JoinHostPort(net.IP(req[4:8]).String(), fmt.Sprint(binary.BigEndian.Uint16(req[8:10])))
	target, err := net.Dial("tcp", addr)
	if err != nil {
		return
	}
	defer target.Close()
	targets <- addr
	if _, err := conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(target, conn)
		if tcp, ok := target.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()
	_, _ = io.Copy(conn, target)
}
