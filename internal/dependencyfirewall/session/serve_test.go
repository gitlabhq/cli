//go:build !integration

package session

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"software.sslmate.com/src/go-pkcs12"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/cilog"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// Not parallel: it clears GITLAB_CI.
func TestServeAppliesUnreachableFallbackWhenGitLabReturns502(t *testing.T) {
	t.Setenv("GITLAB_CI", "")
	expiresAt := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)

	status, baseDir := serveAndDownload(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/dependency_firewall/enablement") {
			_, _ = fmt.Fprintf(w, `{"unreachable_fallback":"warn","expires_at":%q}`, expiresAt)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	})

	assert.Equal(t, http.StatusOK, status, "a warn fallback lets the package through")
	log, err := cilog.Load(baseDir)
	require.NoError(t, err)
	require.Len(t, log.Entries, 1)
	assert.Contains(t, log.Entries[0].Reason, "unreachable fallback applied")
	assert.Empty(t, log.Warnings, "the package's entry carries the fallback, so ci-summary gets no per-package warning line")
}

// Not parallel: it clears GITLAB_CI.
func TestServeWritesRateLimitPausesToTheCILog(t *testing.T) {
	t.Setenv("GITLAB_CI", "")
	var evaluations atomic.Int32

	status, baseDir := serveAndDownload(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/dependency_firewall/enablement") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if evaluations.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.Header().Set("RateLimit-Name", "dependency_firewall_evaluation")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"outcome":"allowed"}`)
	})

	assert.Equal(t, http.StatusOK, status)
	log, err := cilog.Load(baseDir)
	require.NoError(t, err)
	require.Len(t, log.Pauses, 1)
	assert.Equal(t, 1, log.Pauses[0].Seconds)
	assert.Equal(t, "dependency_firewall_evaluation", log.Pauses[0].Limit)
}

// serveAndDownload runs Serve with gitLab answering its API calls, downloads
// an npm tarball through the proxy, stops Serve, and returns the download's
// status and Serve's base directory.
func serveAndDownload(t *testing.T, gitLab http.HandlerFunc) (int, string) {
	t.Helper()
	gl := httptest.NewServer(gitLab)
	t.Cleanup(gl.Close)
	client, err := gitlab.NewClient("token", gitlab.WithBaseURL(gl.URL+"/api/v4"), gitlab.WithCustomRetryMax(0))
	require.NoError(t, err)

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "tarball")
	}))
	t.Cleanup(upstream.Close)
	upstreamCA := filepath.Join(t.TempDir(), "upstream-ca.pem")
	require.NoError(t, os.WriteFile(upstreamCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}), 0o600))

	baseDir, stateDir := t.TempDir(), t.TempDir()
	// The proxy and Serve log from separate goroutines, and the test buffer isn't safe for that.
	ios, _, _, _ := cmdtest.TestIOStreams(iostreams.WithStderr(io.Discard, false))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeConfig{
			Client:     client,
			ProjectID:  "group/proj",
			BaseDir:    baseDir,
			StateDir:   stateDir,
			CACertPath: upstreamCA,
			IO:         ios,
		})
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(stateDir, AddrFile))
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "the job-level proxy never reported ready")

	addr, err := os.ReadFile(filepath.Join(stateDir, AddrFile))
	require.NoError(t, err)
	// The proxy's leaf for an IP authority carries a DNS SAN only, so this
	// client skips hostname verification on its own hop to the proxy.
	httpClient := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(&url.URL{Scheme: "http", Host: string(addr)}),
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, //nolint:gosec // client -> inspection proxy hop only
	}}
	resp, err := httpClient.Get(upstream.URL + "/left-pad/-/left-pad-1.3.0.tgz")
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	httpClient.CloseIdleConnections()

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("Serve did not stop after its context was cancelled")
	}
	return resp.StatusCode, baseDir
}

func TestServeTrustsTheJVMTrustStoreMavenAndGradleWouldLoad(t *testing.T) {
	registryCert, registryCA := selfSignedServer(t)
	registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	registry.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{registryCert}}
	registry.StartTLS()
	t.Cleanup(registry.Close)
	_, otherCA := selfSignedServer(t)

	dir := t.TempDir()
	store := writeTrustStore(t, filepath.Join(dir, "registry.p12"), "s3cret", registryCA)
	other := writeTrustStore(t, filepath.Join(dir, "other.p12"), "s3cret", otherCA)
	jks := filepath.Join(dir, "store.jks")
	require.NoError(t, os.WriteFile(jks, []byte{0xfe, 0xed, 0xfe, 0xed, 0, 0, 0, 2}, 0o600))
	javaHome := filepath.Join(dir, "jdk")
	writeTrustStore(t, filepath.Join(javaHome, "lib", "security", "cacerts"), "changeit", registryCA)
	opts := func(path string) string {
		return "-Djavax.net.ssl.trustStore=" + path + " -Djavax.net.ssl.trustStorePassword=s3cret"
	}
	mvnConfig := func(file, content string) func(*testing.T, string) {
		return func(t *testing.T, project string) {
			t.Helper()
			writeTrustStore(t, filepath.Join(project, "registry.p12"), "s3cret", registryCA)
			require.NoError(t, os.MkdirAll(filepath.Join(project, ".mvn"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(project, ".mvn", file), []byte(content), 0o600))
		}
	}

	cases := []struct {
		name    string
		env     map[string]string
		project func(t *testing.T, dir string)
		wantOK  bool
		wantLog string
	}{
		{name: "MAVEN_OPTS", env: map[string]string{"MAVEN_OPTS": opts(store)}, wantOK: true},
		{name: "GRADLE_OPTS", env: map[string]string{"GRADLE_OPTS": opts(store)}, wantOK: true},
		{name: "Maven and Gradle name different stores", env: map[string]string{"MAVEN_OPTS": opts(other), "GRADLE_OPTS": opts(store)}, wantOK: true},
		{name: "the JDK default cacerts", env: map[string]string{"JAVA_HOME": javaHome}, wantOK: true},
		{name: ".mvn/jvm.config in the project directory", project: mvnConfig("jvm.config", "-Djavax.net.ssl.trustStore=registry.p12 -Djavax.net.ssl.trustStorePassword=s3cret\n"), wantOK: true},
		{name: ".mvn/maven.config in the project directory", project: mvnConfig("maven.config", "-Djavax.net.ssl.trustStore=registry.p12\n-Djavax.net.ssl.trustStorePassword=s3cret\n"), wantOK: true},
		{name: "no JVM truststore"},
		{name: "a store glab cannot read", env: map[string]string{"MAVEN_OPTS": opts(jks)}, wantLog: "warning: registry connections do not trust JVM truststore"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isolateServeEnv(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}

			project := t.TempDir()
			if c.project != nil {
				c.project(t, project)
			}
			p := startServe(t, project)
			resp, err := p.client.Get(registry.URL + "/ping")
			require.NoError(t, err)
			_ = resp.Body.Close()
			log := p.stop()

			if c.wantOK {
				assert.Equal(t, http.StatusOK, resp.StatusCode)
			} else {
				assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode, "an untrusted registry must not be fetched")
				assert.Contains(t, log, "x509: certificate signed by unknown authority")
			}
			if c.wantLog != "" {
				assert.Contains(t, log, c.wantLog)
			}
		})
	}
}

// Not parallel: it sets the proxy variables Serve reads from its environment.
func TestServeRoutesAManagersOwnProxyThroughItsListener(t *testing.T) {
	for _, v := range []string{
		"GITLAB_CI", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "PIP_CONFIG_FILE",
	} {
		t.Setenv(v, "")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
	corporate := &recordingProxy{}
	server := httptest.NewServer(corporate)
	t.Cleanup(server.Close)
	t.Setenv("PIP_PROXY", server.URL)

	p := startServe(t, t.TempDir())

	require.Contains(t, p.listeners, "pip", "the pip listener must be in the state file before AddrFile")
	assert.Contains(t, p.notices, "dependency firewall: pip traffic uses the proxy settings in PIP_PROXY")
	listenerURL, err := url.Parse(p.listeners["pip"])
	require.NoError(t, err)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(listenerURL),
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, //nolint:gosec // client -> inspection proxy hop only
	}}
	// The corporate proxy refuses the tunnel, so the request fails; only its
	// destination matters.
	if resp, err := client.Get("https://pypi.org/simple/six/"); err == nil {
		resp.Body.Close()
	}
	client.CloseIdleConnections()
	p.stop()

	assert.Equal(t, []string{"pypi.org:443"}, corporate.Targets())
}

// Not parallel: it sets the variables Serve reads from its environment.
func TestServeRoutesMavenThroughItsListener(t *testing.T) {
	for _, v := range []string{
		"GITLAB_CI", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "PIP_CONFIG_FILE", "MAVEN_ARGS",
	} {
		t.Setenv(v, "")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PATH", t.TempDir())
	t.Setenv("MAVEN_OPTS", "-Duser.home="+home)
	t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
	corporate := &recordingProxy{}
	server := httptest.NewServer(corporate)
	t.Cleanup(server.Close)
	corporateURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".m2"), 0o700))
	settings := "<settings><proxies><proxy><id>corp</id><host>" + corporateURL.Hostname() + "</host><port>" + corporateURL.Port() + "</port></proxy></proxies></settings>"
	require.NoError(t, os.WriteFile(filepath.Join(home, ".m2", "settings.xml"), []byte(settings), 0o600))

	p := startServe(t, t.TempDir())

	require.Contains(t, p.listeners, "maven")
	assert.Contains(t, strings.Join(p.notices, "\n"), filepath.Join(".m2", "settings.xml")+" (proxy corp)")
	listenerURL, err := url.Parse(p.listeners["maven"])
	require.NoError(t, err)
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(listenerURL),
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, //nolint:gosec // client -> inspection proxy hop only
	}}
	// The corporate proxy refuses the tunnel, so the request never leaves the
	// machine; only its destination matters.
	if resp, err := client.Get("https://repo.maven.apache.org/maven2/org/junit/junit-bom/5.11.4/junit-bom-5.11.4.pom"); err == nil {
		resp.Body.Close()
	}
	client.CloseIdleConnections()
	p.stop()

	assert.Equal(t, []string{"repo.maven.apache.org:443"}, corporate.Targets())
}

// recordingProxy records the target of each request it receives and refuses
// it.
type recordingProxy struct {
	mu      sync.Mutex
	targets []string
}

func (rp *recordingProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rp.mu.Lock()
	rp.targets = append(rp.targets, r.Host)
	rp.mu.Unlock()
	w.WriteHeader(http.StatusForbidden)
}

func (rp *recordingProxy) Targets() []string {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	return append([]string(nil), rp.targets...)
}

// Not parallel: Serve reads the process environment.
func TestServeTrustsTheCAFilesTheJobsToolsAreGiven(t *testing.T) {
	registryCert, registryCA := selfSignedServer(t)
	registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	registry.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{registryCert}}
	registry.StartTLS()
	t.Cleanup(registry.Close)
	caFile := filepath.Join(t.TempDir(), "company-ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: registryCA.Raw}), 0o600))

	for _, c := range []struct {
		name, variable string
		wantOK         bool
	}{
		{name: "CURL_CA_BUNDLE", variable: "CURL_CA_BUNDLE", wantOK: true},
		{name: "GIT_SSL_CAINFO", variable: "GIT_SSL_CAINFO", wantOK: true},
		{name: "no CA variable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, v := range []string{
				"GITLAB_CI", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
				"JAVA_HOME", "MAVEN_OPTS", "MAVEN_DEBUG_OPTS", "MAVEN_ARGS", "MAVEN_BASEDIR",
				"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS", "GRADLE_OPTS", "JAVA_OPTS",
				"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "PIP_CERT", "TWINE_CERT", "NODE_EXTRA_CA_CERTS", "npm_config_cafile", "NPM_CONFIG_CAFILE",
				"YARN_CAFILE", "YARN_HTTPS_CA_FILE_PATH", "YARN_CA_FILE_PATH", "BUNDLE_SSL_CA_CERT", "CARGO_HTTP_CAINFO", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO",
			} {
				t.Setenv(v, "")
			}
			t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
			if c.variable != "" {
				t.Setenv(c.variable, caFile)
			}

			p := startServe(t, t.TempDir())
			resp, err := p.client.Get(registry.URL + "/ping")
			require.NoError(t, err)
			_ = resp.Body.Close()
			log := p.stop()

			if c.wantOK {
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				return
			}
			assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode, "an untrusted registry must not be fetched")
			assert.Contains(t, log, "x509: certificate signed by unknown authority")
		})
	}
}

// Not parallel: Serve reads the process environment.
func TestServeTrustsTheCAFilesNpmAndYarnAreConfiguredWith(t *testing.T) {
	registryCert, registryCA := selfSignedServer(t)
	registry := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	registry.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{registryCert}}
	registry.StartTLS()
	t.Cleanup(registry.Close)
	caFile := filepath.Join(t.TempDir(), "corp.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: registryCA.Raw}), 0o644))

	cases := []struct {
		name   string
		files  map[string]string
		wantOK bool
	}{
		{name: "cafile in ~/.npmrc", files: map[string]string{".npmrc": "cafile=" + caFile + "\n"}, wantOK: true},
		{name: "httpsCaFilePath in ~/.yarnrc.yml", files: map[string]string{".yarnrc.yml": "httpsCaFilePath: " + caFile + "\n"}, wantOK: true},
		{name: "cafile in ~/.yarnrc", files: map[string]string{".yarnrc": "cafile \"" + caFile + "\"\n"}, wantOK: true},
		{name: "no npm or Yarn CA setting"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, v := range []string{
				"GITLAB_CI", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
				"npm_config_cafile", "NPM_CONFIG_CAFILE", "NPM_CONFIG_USERCONFIG", "NPM_CONFIG_GLOBALCONFIG", "PREFIX",
				"YARN_CAFILE", "YARN_HTTPS_CA_FILE_PATH", "YARN_CA_FILE_PATH", "YARN_USERCONFIG",
			} {
				t.Setenv(v, "")
			}
			t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
			home := t.TempDir()
			t.Setenv("HOME", home)
			for name, content := range c.files {
				require.NoError(t, os.WriteFile(filepath.Join(home, name), []byte(content), 0o600))
			}

			p := startServe(t, t.TempDir())
			resp, err := p.client.Get(registry.URL + "/ping")
			require.NoError(t, err)
			_ = resp.Body.Close()
			log := p.stop()

			if c.wantOK {
				assert.Equal(t, http.StatusOK, resp.StatusCode, log)
			} else {
				assert.Equal(t, http.StatusGatewayTimeout, resp.StatusCode, "an untrusted registry must not be fetched")
				assert.Contains(t, log, "x509: certificate signed by unknown authority")
			}
		})
	}
}

// isolateServeEnv clears the proxy and JVM settings Serve reads from the
// process environment and allows every package.
func isolateServeEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{
		"GITLAB_CI", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
		"JAVA_HOME", "MAVEN_OPTS", "MAVEN_DEBUG_OPTS", "MAVEN_ARGS", "MAVEN_BASEDIR",
		"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS", "GRADLE_OPTS", "JAVA_OPTS",
	} {
		t.Setenv(v, "")
	}
	t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
}

type servedProxy struct {
	client *http.Client
	// listeners and notices are the daemon's state files, read as soon as
	// AddrFile appears, which is when `job-proxy start` reads them.
	listeners map[string]string
	notices   []string
	stop      func() string
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startServe(t *testing.T, baseDir string) servedProxy {
	t.Helper()
	stateDir := t.TempDir()
	stderr := &lockedBuffer{}
	ios, _, _, _ := cmdtest.TestIOStreams(iostreams.WithStderr(stderr, false))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeConfig{ProjectID: "group/proj", BaseDir: baseDir, StateDir: stateDir, IO: ios})
	}()

	deadline := time.Now().Add(10 * time.Second)
	var addr []byte
	for len(addr) == 0 {
		addr, _ = os.ReadFile(filepath.Join(stateDir, AddrFile))
		if len(addr) > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("Serve returned before it was ready: %v\n%s", err, stderr.String())
		case <-time.After(5 * time.Millisecond):
		}
		require.True(t, time.Now().Before(deadline), "Serve did not become ready")
	}
	addrInfo, err := os.Stat(filepath.Join(stateDir, AddrFile))
	require.NoError(t, err)
	for _, name := range []string{ListenersFile, NoticesFile} {
		info, err := os.Stat(filepath.Join(stateDir, name))
		require.NoError(t, err, "%s must be written before %s", name, AddrFile)
		assert.False(t, info.ModTime().After(addrInfo.ModTime()), "%s must be written before %s", name, AddrFile)
	}
	listeners, err := ReadListenerURLs(stateDir)
	require.NoError(t, err)
	notices, err := ReadNotices(stateDir)
	require.NoError(t, err)
	proxyURL, err := url.Parse("http://" + strings.TrimSpace(string(addr)))
	require.NoError(t, err)
	transport := &http.Transport{
		Proxy:           http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, //nolint:gosec // client -> inspection proxy hop only; glab verifies the registry
	}

	return servedProxy{
		client:    &http.Client{Transport: transport, Timeout: 10 * time.Second},
		listeners: listeners,
		notices:   notices,
		stop: func() string {
			transport.CloseIdleConnections()
			cancel()
			require.NoError(t, <-done)
			return stderr.String()
		},
	}
}

func selfSignedServer(t *testing.T) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "test registry"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}, cert
}

func writeTrustStore(t *testing.T, path, password string, certs ...*x509.Certificate) string {
	t.Helper()
	der, err := pkcs12.Modern.EncodeTrustStore(certs, password)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, der, 0o600))
	return path
}
