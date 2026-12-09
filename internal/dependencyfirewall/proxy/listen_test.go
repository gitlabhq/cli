//go:build !integration

package proxy

import (
	"crypto/x509"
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

func getBody(t *testing.T, c *http.Client, target string) string {
	t.Helper()
	resp, err := c.Get(target)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	return string(body)
}

func TestListenSendsItsTrafficThroughItsOwnOutboundProxy(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "TARBALL")
	}))
	t.Cleanup(upstream.Close)
	shared := startCorporateProxy(t, "shared", "secret")
	own := startCorporateProxy(t, "own", "secret")

	p := startProxyThrough(t, upstream, shared.URL(t, "shared", "secret"))
	addr, err := p.Listen(WithUpstreamProxyFor("https", http.ProxyURL(own.URL(t, "own", "secret"))))
	require.NoError(t, err)
	assert.NotEqual(t, p.Addr(), addr)

	target := upstream.URL + "/left-pad/-/left-pad-1.3.0.tgz"
	assert.Equal(t, "TARBALL", getBody(t, clientFor(t, p, addr), target))
	assert.Equal(t, []string{upstream.Listener.Addr().String()}, own.Tunnels())
	assert.Empty(t, shared.Tunnels())

	assert.Equal(t, "TARBALL", getBody(t, newClient(t, p), target))
	assert.Len(t, shared.Tunnels(), 1)
	assert.Len(t, own.Tunnels(), 1)
}

func TestListenKeepsTheProxysOtherSchemesAndTrust(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "TARBALL")
	}))
	t.Cleanup(upstream.Close)
	shared := startCorporateProxy(t, "shared", "secret")

	// Only plain HTTP is overridden, so HTTPS keeps the shared outbound proxy
	// and the registry CA passed to New.
	p := startProxyThrough(t, upstream, shared.URL(t, "shared", "secret"))
	addr, err := p.Listen(WithUpstreamProxyFor("http", func(*http.Request) (*url.URL, error) { return nil, nil }))
	require.NoError(t, err)

	assert.Equal(t, "TARBALL", getBody(t, clientFor(t, p, addr), upstream.URL+"/left-pad/-/left-pad-1.3.0.tgz"))
	assert.Equal(t, []string{upstream.Listener.Addr().String()}, shared.Tunnels())
}

func TestListenSharesPolicyAndVerdictsWithTheProxy(t *testing.T) {
	t.Parallel()
	upstreamHit := false
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		upstreamHit = true
	}))
	t.Cleanup(upstream.Close)
	p := startProxy(t, upstream, stubChecker{result: policy.Result{Verdict: verdict.Blocked, Reason: "nope"}})
	addr, err := p.Listen()
	require.NoError(t, err)

	resp, err := clientFor(t, p, addr).Get(upstream.URL + "/left-pad/-/left-pad-1.3.0.tgz")
	require.NoError(t, err)
	resp.Body.Close()

	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.False(t, upstreamHit)
	verdicts := p.Verdicts()
	require.Len(t, verdicts, 1)
	assert.Equal(t, verdict.Blocked, verdicts[0].Verdict)
}

func TestStopClosesListenersStartedByListen(t *testing.T) {
	t.Parallel()
	p, err := New(stubMatcher{}, stubChecker{}, "group/proj")
	require.NoError(t, err)
	require.NoError(t, p.Start())
	addr, err := p.Listen()
	require.NoError(t, err)

	p.Stop()

	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		conn.Close()
	}
	assert.Error(t, err)
}

func TestListenPresentsClientCertificateToItsOwnMTLSOutboundProxy(t *testing.T) {
	t.Parallel()
	registry := startCertRecordingRegistry(t)
	corporate, corporateCA, cert := startMTLSCorporateProxy(t)

	p := startProxyTrusting(t, []*x509.Certificate{registry.server.Certificate(), corporateCA},
		WithUpstreamProxyCertificate(cert))
	addr, err := p.Listen(WithUpstreamProxyFor("https", http.ProxyURL(corporate.URL(t, "corp", "secret"))))
	require.NoError(t, err)

	assert.Equal(t, "TARBALL", getBody(t, clientFor(t, p, addr), registry.server.URL+tarballPath))
	assert.Equal(t, []string{registry.server.Listener.Addr().String()}, corporate.Tunnels())
	assert.Zero(t, registry.peerCerts.Load(), "the registry must never receive the proxy client certificate")
}
