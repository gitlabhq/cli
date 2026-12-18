//go:build !integration

package attributionheaders

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/agentsession"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

const (
	sessionID = "0f4c2d6a-8a1e-4b7f-9c3d-1e2f3a4b5c6d"
	// devToken is glab's own credential, which the helper must never print.
	devToken = "glpat-DEVELOPER-SECRET"
)

// env is a test's world: the recorded session and glab's configuration.
type env struct {
	cfg        config.Config
	key        agentsession.Key
	keyErr     error
	asked      agentsession.KeyOptions
	looked     bool
	sessionKey func(context.Context, agentsession.KeyOptions) (agentsession.Key, error)
	budget     time.Duration
}

func newEnv(t *testing.T) *env {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(home, "glab"))
	t.Setenv(serverURLEnv, "http://gdk.test:3000/api/v4/mcp")

	e := &env{budget: 2 * time.Second}
	e.key = agentsession.Key{Value: sessionID, Source: agentsession.SourceHook, SessionID: sessionID}
	e.sessionKey = func(_ context.Context, o agentsession.KeyOptions) (agentsession.Key, error) {
		e.asked, e.looked = o, true
		return e.key, e.keyErr
	}
	e.cfg = config.NewFromString("hosts:\n  gdk.test:3000:\n    api_protocol: http\n    token: " + devToken + "\n")
	return e
}

// headerLine is the helper's output for the session ID id: one JSON line.
func headerLine(id string) string {
	return `{"X-Gitlab-Agent-Session-Id":"` + id + `"}` + "\n"
}

// run runs the helper and returns its standard output and standard error.
func (e *env) run(t *testing.T) (string, string) {
	t.Helper()
	exec := cmdtest.SetupCmdForTest(t, func(f cmdutils.Factory) *cobra.Command {
		return newCmd(f, e.sessionKey, e.budget)
	}, false, cmdtest.WithConfig(e.cfg))
	out, err := exec("")
	require.NoError(t, err, "the helper always succeeds, so that Claude Code still connects")
	stdout, stderr := out.OutBuf.String(), out.ErrBuf.String()
	for _, secret := range []string{"Authorization", "Bearer", devToken} {
		assert.NotContains(t, stdout, secret)
		assert.NotContains(t, stderr, secret)
	}
	return stdout, stderr
}

// assertEmpty checks that the helper printed the empty headers object, and
// gave a reason that does not name the session.
func assertEmpty(t *testing.T, stdout, stderr, reason string) {
	t.Helper()
	assert.Equal(t, "{}\n", stdout)
	assert.Contains(t, stderr, reason)
	assert.NotContains(t, stderr, sessionID, "the session ID stays out of logs")
}

func TestAttributionHeaders_PrintsTheSessionHeader(t *testing.T) {
	e := newEnv(t)

	stdout, stderr := e.run(t)
	assert.Equal(t, headerLine(sessionID), stdout, "one JSON line with only the session ID")
	assert.Empty(t, stderr)
	assert.True(t, e.asked.Wait, "the helper waits for the SessionStart hook, which can run after it")
	assert.Equal(t, gaig.StateDir(), e.asked.StateDir)
}

// The real lookup, with the session file written as the SessionStart hook
// does. The command runs in the test process, so it finds the same parent.
// Audit sync keys the GitLab session with the session ID as Claude Code gives
// it, so the header must not normalize the ID.
func TestAttributionHeaders_UsesTheRecordedSession(t *testing.T) {
	tests := []struct {
		name string
		id   string
	}{
		{"a canonical UUID", sessionID},
		{"an uppercase UUID", strings.ToUpper(sessionID)},
		{"a UUID without hyphens", strings.ReplaceAll(sessionID, "-", "")},
		{"not a UUID", "not-a-uuid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.sessionKey = agentsession.SessionKey
			if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
				t.Skip("the process table can't be read here")
			}
			require.NoError(t, agentsession.RecordSessionStart(gaig.StateDir(), agentsession.HookInput{SessionID: tt.id}, time.Now()))

			stdout, _ := e.run(t)
			assert.Equal(t, headerLine(tt.id), stdout)
		})
	}
}

func TestAttributionHeaders_FallbackKeyPrintsNothing(t *testing.T) {
	e := newEnv(t)
	e.key = agentsession.Key{Value: "7d0c1b2a-0000-4000-8000-000000000001", Source: agentsession.SourceFallback, Reason: "no session file from the SessionStart hook"}

	stdout, stderr := e.run(t)
	assertEmpty(t, stdout, stderr, "the SessionStart hook recorded no session: no session file from the SessionStart hook")
	assert.NotContains(t, stderr, e.key.Value)
}

func TestAttributionHeaders_FailuresPrintNothing(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(e *env)
		reason string
	}{
		{
			name:   "the session key cannot be found",
			setup:  func(e *env) { e.keyErr = errors.New("could not find the Claude Code process") },
			reason: "could not find the Claude Code process",
		},
		{
			name: "a panic finding the session",
			setup: func(e *env) {
				e.sessionKey = func(context.Context, agentsession.KeyOptions) (agentsession.Key, error) { panic("boom") }
			},
			reason: "unexpected error: boom",
		},
		{
			name:   "glab's hosts cannot be read",
			setup:  func(e *env) { e.cfg = config.NewFromString("") },
			reason: "could not read the hosts glab is configured for",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			tc.setup(e)

			stdout, stderr := e.run(t)
			assertEmpty(t, stdout, stderr, tc.reason)
		})
	}
}

func TestAttributionHeaders_ServerURL(t *testing.T) {
	tests := []struct {
		name      string
		serverURL string
		hosts     string
		want      string
	}{
		{name: "unset", serverURL: "", want: serverURLEnv + " is not set"},
		{name: "not a URL", serverURL: "gdk.test", want: "is not a URL"},
		{name: "a host glab is not configured for", serverURL: "https://mcp.example.com/api/v4/mcp", want: "is not on a host glab is configured for"},
		{name: "another port", serverURL: "http://gdk.test:3001/api/v4/mcp", want: "is not on a host glab is configured for"},
		{name: "no hosts", serverURL: "https://gitlab.com/api/v4/mcp", hosts: "hosts: {}\n", want: "could not read the hosts glab is configured for"},
		{name: "HTTP while glab uses HTTPS", serverURL: "http://gitlab.example.com/api/v4/mcp", hosts: "hosts:\n  gitlab.example.com: {}\n", want: "does not use HTTPS, and glab does not use HTTP for gitlab.example.com"},
		{name: "HTTP on another host's protocol", serverURL: "http://gitlab.example.com/api/v4/mcp", hosts: "hosts:\n  gdk.test:3000:\n    api_protocol: http\n  gitlab.example.com: {}\n", want: "does not use HTTPS"},
		{name: "a configured host", serverURL: "http://gdk.test:3000/api/v4/mcp"},
		{name: "a configured host's default port", serverURL: "https://gitlab.example.com:443/api/v4/mcp", hosts: "hosts:\n  gitlab.example.com: {}\n"},
		{name: "a configured host in another case", serverURL: "https://GitLab.Example.com/api/v4/mcp", hosts: "hosts:\n  gitlab.example.com: {}\n"},
		{name: "a configured host that is not the first", serverURL: "https://gitlab.example.com/api/v4/mcp", hosts: "hosts:\n  gitlab.com: {}\n  gitlab.example.com: {}\n"},
		{name: "a configured API host", serverURL: "http://api.gdk.test:3000/api/v4/mcp", hosts: "hosts:\n  gdk.test:3000:\n    api_host: api.gdk.test:3000\n    api_protocol: http\n"},
		{name: "a scheme that is not HTTP", serverURL: "ws://gitlab.example.com/api/v4/mcp", hosts: "hosts:\n  gitlab.example.com: {}\n", want: "does not use HTTPS, and glab does not use HTTP for gitlab.example.com"},
		{name: "HTTP on an API host while glab uses HTTPS", serverURL: "http://api.gitlab.example.com/api/v4/mcp", hosts: "hosts:\n  gitlab.example.com:\n    api_host: api.gitlab.example.com\n", want: "does not use HTTPS, and glab does not use HTTP for gitlab.example.com"},
		{name: "a configured host's default HTTP port", serverURL: "http://gdk.test:80/api/v4/mcp", hosts: "hosts:\n  gdk.test:\n    api_protocol: http\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv(serverURLEnv, tc.serverURL)
			if tc.hosts != "" {
				e.cfg = config.NewFromString(tc.hosts)
			}

			stdout, stderr := e.run(t)
			if tc.want == "" {
				assert.Equal(t, headerLine(sessionID), stdout)
				return
			}
			assertEmpty(t, stdout, stderr, tc.want)
			assert.False(t, e.looked, "the session is not looked up for a server the ID must not go to")
		})
	}
}

func TestAttributionHeaders_ServerURLErrorsNameOnlyTheHost(t *testing.T) {
	tests := map[string]struct {
		serverURL, hosts, want string
	}{
		"another host":     {serverURL: "https://user:secret@mcp.example.com/api/v4/mcp?token=secret", want: "the MCP server URL https://mcp.example.com is not on a host glab is configured for"},
		"not HTTPS":        {serverURL: "http://user:secret@gitlab.example.com/api/v4/mcp?token=secret", hosts: "hosts:\n  gitlab.example.com: {}\n", want: "the MCP server URL http://gitlab.example.com does not use HTTPS"},
		"not a URL at all": {serverURL: "secret", want: "the MCP server URL is not a URL"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv(serverURLEnv, tc.serverURL)
			if tc.hosts != "" {
				e.cfg = config.NewFromString(tc.hosts)
			}

			stdout, stderr := e.run(t)

			assertEmpty(t, stdout, stderr, tc.want)
			assert.NotContains(t, stderr, "secret", "a token in the URL stays out of Claude Code's logs")
		})
	}
}

// blockingHosts is a configuration whose hosts take until release to read,
// ignoring the context.
type blockingHosts struct {
	config.Config
	release <-chan struct{}
}

func (c blockingHosts) Hosts() ([]string, error) {
	<-c.release
	return nil, errors.New("released")
}

// Claude Code gives a headers helper 10 seconds. A step that hangs, even one
// that ignores the context, still gets the empty object printed in time.
func TestAttributionHeaders_BudgetPrintsNothing(t *testing.T) {
	tests := map[string]func(e *env, release <-chan struct{}){
		"finding the session": func(e *env, _ <-chan struct{}) {
			e.sessionKey = func(ctx context.Context, _ agentsession.KeyOptions) (agentsession.Key, error) {
				<-ctx.Done()
				return agentsession.Key{}, ctx.Err()
			}
		},
		"reading glab's hosts, which ignores the context": func(e *env, release <-chan struct{}) {
			e.cfg = blockingHosts{Config: e.cfg, release: release}
		},
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.budget = 200 * time.Millisecond
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			setup(e, release)

			start := time.Now()
			stdout, stderr := e.run(t)
			assert.Less(t, time.Since(start), e.budget+time.Second)
			assertEmpty(t, stdout, stderr, "gave up after 200ms")
		})
	}
}

func TestWriteEmpty(t *testing.T) {
	var b strings.Builder
	require.NoError(t, WriteEmpty(&b))
	assert.Equal(t, "{}\n", b.String())
}

func TestAttributionHeaders_HiddenAndExcluded(t *testing.T) {
	cmd := NewCmd(cmdtest.NewTestFactory(nil))
	assert.True(t, cmd.Hidden)
	assert.Equal(t, "true", cmd.Annotations[mcpannotations.Exclude], "the helper is for Claude Code, not a tool for an agent")
}
