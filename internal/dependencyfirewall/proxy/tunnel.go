package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"time"

	xproxy "golang.org/x/net/proxy"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// tunnelKind is how the proxy handles the traffic a client sends through a
// CONNECT tunnel, decided from its first bytes.
type tunnelKind int

const (
	// tunnelTLS is intercepted and each request checked, as for any HTTPS
	// download.
	tunnelTLS tunnelKind = iota
	// tunnelHTTP is plain HTTP/1.x, checked without TLS. Yarn 2 and later
	// send plain-HTTP requests through a tunnel.
	tunnelHTTP
	// tunnelRelay is passed to the target unchanged. No package manager
	// sends it: h2c, as gRPC uses, TLS that cannot carry HTTP/1.1, and other
	// protocols.
	tunnelRelay
	// tunnelSilent is a tunnel whose client sent nothing in time. It is
	// relayed only if the target speaks first.
	tunnelSilent
)

const (
	// defaultClientFirstWait is how long the proxy waits for a client's first
	// bytes in a tunnel before it lets the target speak first. Package
	// managers send a TLS handshake at once.
	defaultClientFirstWait = 5 * time.Second
	// maxClientHello is a TLS record header and the largest record payload.
	// A ClientHello that spans more than one record is intercepted unread.
	maxClientHello = 5 + 1<<14
	// relayDialTimeout bounds connecting a relayed tunnel to its target.
	relayDialTimeout = 30 * time.Second
)

// bufferedConn is a net.Conn whose reads come through r, so bytes the proxy
// peeked at are still delivered.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// CloseWrite half-closes the underlying connection when it supports that, and
// closes it otherwise.
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

// classifyTunnel peeks at the first bytes the client sends on conn, read
// through br, and reports how to handle the tunnel. It reports false when the
// client closed the tunnel before sending anything.
func classifyTunnel(conn net.Conn, br *bufio.Reader, wait time.Duration) (tunnelKind, bool) {
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	first, err := br.Peek(1)
	if err != nil {
		var netErr net.Error
		return tunnelSilent, errors.As(err, &netErr) && netErr.Timeout()
	}
	if first[0] == 0x16 { // TLS handshake record
		protos, ok := clientHelloProtocols(br)
		if ok && len(protos) > 0 && !slices.Contains(protos, "http/1.1") {
			return tunnelRelay, true
		}
		return tunnelTLS, true
	}
	if !startsWithMethod(br) {
		return tunnelRelay, true
	}
	return tunnelHTTP, true
}

// maxMethod is the longest request method startsWithMethod accepts.
const maxMethod = 16

// startsWithMethod reports whether br starts with an HTTP/1.x request method,
// such as "GET ", in the uppercase form clients send, other than the HTTP/2
// preface. It reads on until the method ends, so a request line split across
// writes is still recognized. A read that times out after the first byte also
// counts as a method, so a slow client is checked rather than relayed.
func startsWithMethod(br *bufio.Reader) bool {
	for n := 1; n <= maxMethod+1; n++ {
		head, err := br.Peek(n)
		if err != nil {
			var netErr net.Error
			return n > 1 && errors.As(err, &netErr) && netErr.Timeout()
		}
		switch c := head[n-1]; {
		case c == ' ':
			return n > 1 && string(head) != "PRI "
		case c < 'A' || c > 'Z':
			return false
		}
	}
	return false
}

// errClientHelloRead stops the probe handshake in clientHelloProtocols once
// crypto/tls has parsed the ClientHello.
var errClientHelloRead = errors.New("client hello read")

// clientHelloProtocols returns the ALPN protocols offered by the TLS
// ClientHello at the front of br, without consuming it. It reports false when
// the ClientHello is not in one record or cannot be parsed.
func clientHelloProtocols(br *bufio.Reader) ([]string, bool) {
	header, err := br.Peek(5)
	if err != nil {
		return nil, false
	}
	record, err := br.Peek(5 + int(binary.BigEndian.Uint16(header[3:5])))
	if err != nil {
		return nil, false
	}
	var protos []string
	probe := tls.Server(&replayConn{r: bytes.NewReader(record)}, &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			protos = hello.SupportedProtos
			return nil, errClientHelloRead
		},
	})
	err = probe.Handshake()
	return protos, errors.Is(err, errClientHelloRead)
}

// replayConn serves recorded bytes to a TLS handshake that only reads them.
// Its writes, such as the alert the aborted probe sends, are discarded.
type replayConn struct {
	r *bytes.Reader
}

func (c *replayConn) Read(b []byte) (int, error)       { return c.r.Read(b) }
func (c *replayConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c *replayConn) Close() error                     { return nil }
func (c *replayConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *replayConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *replayConn) SetDeadline(time.Time) error      { return nil }
func (c *replayConn) SetReadDeadline(time.Time) error  { return nil }
func (c *replayConn) SetWriteDeadline(time.Time) error { return nil }

// relay connects client, whose reads come through from, to authority through
// the outbound proxy upstream would use for it, and copies bytes both ways
// until both sides finish or ctx ends.
func (p *Proxy) relay(ctx context.Context, client net.Conn, from io.Reader, authority string, upstream *http.Transport) {
	target, ok := dialRelay(ctx, authority, upstream)
	if !ok {
		return
	}
	dbg.Debugf("dependency firewall proxy: relaying the tunnel to %s without checking it", authority)
	pipeTunnel(ctx, client, from, target, target)
}

// relayServerFirst handles a tunnel whose client sent nothing in time. It
// connects to authority and relays the tunnel if the target speaks first, as
// in a protocol whose server sends a banner. It reports false, having closed
// the target, when the client speaks first instead: that client is a slow
// package manager, and its tunnel must be classified again and checked, not
// relayed.
func (p *Proxy) relayServerFirst(ctx context.Context, client net.Conn, from *bufio.Reader, authority string, upstream *http.Transport) bool {
	target, ok := dialRelay(ctx, authority, upstream)
	if !ok {
		return true
	}
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
		_ = target.Close()
	})
	defer stop()

	fromTarget := bufio.NewReader(target)
	clientSpoke := make(chan bool, 1)
	targetSpoke := make(chan bool, 1)
	go func() { _, err := from.Peek(1); clientSpoke <- err == nil }()
	go func() { _, err := fromTarget.Peek(1); targetSpoke <- err == nil }()

	relay := func(from io.Reader) bool {
		dbg.Debugf("dependency firewall proxy: relaying the tunnel to %s without checking it, as its server spoke first", authority)
		pipeTunnel(ctx, client, from, target, fromTarget)
		return true
	}
	select {
	case spoke := <-targetSpoke:
		if spoke {
			return relay(&afterReader{ready: clientSpoke, r: from})
		}
		_ = target.Close()
		return !<-clientSpoke
	case spoke := <-clientSpoke:
		if spoke {
			select {
			case targetToo := <-targetSpoke:
				if targetToo {
					return relay(from)
				}
				_ = target.Close()
				return false
			default:
			}
		}
		_ = target.Close()
		<-targetSpoke
		return !spoke
	}
}

// afterReader reads from r once ready has delivered, so a read it waits for
// elsewhere finishes before r is read here.
type afterReader struct {
	ready <-chan bool
	r     io.Reader
}

func (a *afterReader) Read(b []byte) (int, error) {
	if a.ready != nil {
		<-a.ready
		a.ready = nil
	}
	return a.r.Read(b)
}

// dialRelay connects to authority for a relayed tunnel, through the outbound
// proxy upstream would use for it.
func dialRelay(ctx context.Context, authority string, upstream *http.Transport) (net.Conn, bool) {
	dialCtx, cancel := context.WithTimeout(ctx, relayDialTimeout)
	defer cancel()
	target, err := dialTunnel(dialCtx, upstream, authority)
	if err != nil {
		dbg.Debugf("dependency firewall proxy: relaying a tunnel to %s failed: %v", authority, err)
		return nil, false
	}
	return target, true
}

// pipeTunnel copies bytes both ways between client, whose reads come through
// from, and target, whose reads come through fromTarget, until both sides
// finish or ctx ends. It closes target.
func pipeTunnel(ctx context.Context, client net.Conn, from io.Reader, target net.Conn, fromTarget io.Reader) {
	defer target.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
		_ = target.Close()
	})
	defer stop()

	done := make(chan struct{}, 2)
	pipe := func(dst net.Conn, src io.Reader) {
		_, _ = io.Copy(dst, src)
		closeWrite(dst)
		done <- struct{}{}
	}
	go pipe(target, from)
	go pipe(client, fromTarget)
	<-done
	<-done
}

// relayUpgraded writes the head of resp, an upstream 101, to client and then
// copies bytes both ways between client, whose reads come through from, and
// the switched connection in resp.Body, until either side finishes or ctx
// ends.
func (p *Proxy) relayUpgraded(ctx context.Context, client net.Conn, from io.Reader, resp *http.Response) {
	target, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		return
	}
	head := *resp
	head.Body = nil
	if err := head.Write(client); err != nil {
		return
	}
	// The switched connection can't be half-closed, so the first side to
	// finish ends both.
	stop := context.AfterFunc(ctx, func() { _ = target.Close() })
	defer stop()
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(target, from); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, target); done <- struct{}{} }()
	<-done
	_ = target.Close()
	_ = client.Close()
	<-done
}

// closeWrite signals the end of the stream to the reader of conn's other end,
// or closes conn when it cannot be half-closed.
func closeWrite(conn net.Conn) {
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = c.CloseWrite()
		return
	}
	_ = conn.Close()
}

// dialTunnel connects to authority as upstream would for an HTTPS request:
// directly, or through the outbound proxy upstream picks for it.
func dialTunnel(ctx context.Context, upstream *http.Transport, authority string) (net.Conn, error) {
	dial := upstream.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	var proxyURL *url.URL
	if upstream.Proxy != nil {
		req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Scheme: "https", Host: authority}, Host: authority, Header: http.Header{}}
		u, err := upstream.Proxy(req.WithContext(ctx))
		if err != nil {
			return nil, err
		}
		proxyURL = u
	}
	if proxyURL == nil {
		return dial(ctx, "tcp", authority)
	}
	switch proxyURL.Scheme {
	case "socks5", "socks5h":
		return dialSOCKS5(ctx, dial, proxyURL, authority)
	case "http", "https":
		return dialCONNECT(ctx, upstream, dial, proxyURL, authority)
	default:
		return nil, fmt.Errorf("unsupported outbound proxy scheme %q", proxyURL.Scheme)
	}
}

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialFunc) Dial(network, addr string) (net.Conn, error) {
	return f(context.Background(), network, addr)
}

func (f dialFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

func dialSOCKS5(ctx context.Context, dial dialFunc, proxyURL *url.URL, authority string) (net.Conn, error) {
	var auth *xproxy.Auth
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		auth = &xproxy.Auth{User: proxyURL.User.Username(), Password: password}
	}
	// The dialer's connection type hides the TCP connection's CloseWrite,
	// which relay needs to pass on a half-close. After the handshake, the TCP
	// connection carries the tunnel unchanged, so relay uses it directly.
	var tcp net.Conn
	d, err := xproxy.SOCKS5("tcp", proxyAddr(proxyURL, "1080"), auth, dialFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		tcp = conn
		return conn, err
	}))
	if err != nil {
		return nil, err
	}
	cd, ok := d.(xproxy.ContextDialer)
	if !ok {
		return nil, errors.New("the SOCKS5 dialer does not take a context")
	}
	if _, err := cd.DialContext(ctx, "tcp", authority); err != nil {
		return nil, err
	}
	return tcp, nil
}

// dialCONNECT opens a tunnel to authority through the HTTP or HTTPS outbound
// proxy at proxyURL.
func dialCONNECT(ctx context.Context, upstream *http.Transport, dial dialFunc, proxyURL *url.URL, authority string) (net.Conn, error) {
	defaultPort := "80"
	if proxyURL.Scheme == "https" {
		defaultPort = "443"
	}
	conn, err := dial(ctx, "tcp", proxyAddr(proxyURL, defaultPort))
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if proxyURL.Scheme == "https" {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if upstream.TLSClientConfig != nil {
			cfg = upstream.TLSClientConfig.Clone()
		}
		cfg.ServerName = proxyURL.Hostname()
		cfg.NextProtos = nil
		tlsConn := tls.Client(conn, cfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, errors.Join(err, conn.Close())
		}
		conn = tlsConn
	}

	header := upstream.ProxyConnectHeader.Clone()
	if header == nil {
		header = http.Header{}
	}
	if proxyURL.User != nil {
		password, _ := proxyURL.User.Password()
		req := &http.Request{Header: http.Header{}}
		req.SetBasicAuth(proxyURL.User.Username(), password)
		header.Set("Proxy-Authorization", req.Header.Get("Authorization"))
	}
	connect := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: authority}, Host: authority, Header: header}
	if err := connect.Write(conn); err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, connect)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Join(fmt.Errorf("outbound proxy refused the tunnel: %s", resp.Status), conn.Close())
	}
	_ = conn.SetDeadline(time.Time{})
	return &bufferedConn{Conn: conn, r: br}, nil
}

// proxyAddr returns the host and port of proxyURL, with defaultPort when it
// names none.
func proxyAddr(proxyURL *url.URL, defaultPort string) string {
	port := proxyURL.Port()
	if port == "" {
		port = defaultPort
	}
	return net.JoinHostPort(proxyURL.Hostname(), port)
}
