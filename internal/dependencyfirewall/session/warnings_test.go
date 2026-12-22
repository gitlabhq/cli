//go:build !integration

package session

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/cilog"
)

func TestWarningLogKeepsStartupWarningsAndRecordsLaterOnesOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var logged []string
	w := newWarningLog(dir, func(format string, a ...any) { logged = append(logged, fmt.Sprintf(format, a...)) })

	w.Logf("warning: ignoring the npm proxy settings: %s\n", "bad .npmrc")
	startup := w.markReady()
	w.Logf("dependency firewall: could not write %d verdict(s) to the CI log\n", 1)
	w.Logf("dependency firewall: could not write %d verdict(s) to the CI log\n", 1)

	assert.Equal(t, []string{"warning: ignoring the npm proxy settings: bad .npmrc"}, startup)
	log, err := cilog.Load(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"dependency firewall: could not write 1 verdict(s) to the CI log",
	}, log.Warnings, "the CI-log flush retries a failed write every second, which must not flood the job log")
	assert.Len(t, logged, 3, "daemon.log keeps the full record")
}

// Not parallel: Serve reads the process environment.
func TestServeReportsStartupWarningsAsNoticesAndRecordsLaterOnes(t *testing.T) {
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(registry.Close)
	jks := filepath.Join(t.TempDir(), "store.jks")
	require.NoError(t, os.WriteFile(jks, []byte{0xfe, 0xed, 0xfe, 0xed, 0, 0, 0, 2}, 0o600))
	isolateServeEnv(t)
	t.Setenv("MAVEN_OPTS", "-Djavax.net.ssl.trustStore="+jks+" -Djavax.net.ssl.trustStorePassword=s3cret")
	t.Setenv("CI_JOB_TIMEOUT", "abc")
	baseDir := t.TempDir()

	p := startServe(t, baseDir)
	atReady, err := cilog.Load(baseDir)
	require.NoError(t, err)
	resp, err := p.client.Get(registry.URL + "/ping")
	require.NoError(t, err)
	_ = resp.Body.Close()
	daemonLog := p.stop()
	later, err := cilog.Load(baseDir)
	require.NoError(t, err)

	assert.Contains(t, strings.Join(p.notices, "\n"), "registry connections do not trust JVM truststore", "job-proxy start prints the notices")
	assert.Contains(t, strings.Join(p.notices, "\n"), `ignoring CI_JOB_TIMEOUT="abc"`)
	assert.NotContains(t, strings.Join(p.notices, "\n"), "s3cret")
	assert.Empty(t, atReady.Warnings, "ci-summary doesn't repeat what start printed")
	require.Len(t, later.Warnings, 1)
	assert.Contains(t, later.Warnings[0], "x509: certificate signed by unknown authority")
	assert.Contains(t, daemonLog, later.Warnings[0])
}
