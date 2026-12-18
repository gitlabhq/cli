// Package attributionheaders implements `glab minder session
// attribution-headers`, the Claude Code headers helper that tells GitLab's
// MCP server which glab audit session a connection belongs to.
package attributionheaders

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/agentsession"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

const (
	// headerName carries the session. GitLab checks that the session is the
	// caller's own and ignores the header otherwise; it is never a
	// credential.
	headerName = "X-Gitlab-Agent-Session-Id"
	// serverURLEnv is set by Claude Code for a headers helper.
	serverURLEnv = "CLAUDE_CODE_MCP_SERVER_URL"
)

type options struct {
	io       *iostreams.IOStreams
	config   func() config.Config
	budget   time.Duration
	stateDir string
	// sessionKey finds the key of the Claude Code session.
	sessionKey func(context.Context, agentsession.KeyOptions) (agentsession.Key, error)
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	return newCmd(f, agentsession.SessionKey, agentsession.DefaultBudget)
}

func newCmd(f cmdutils.Factory, sessionKey func(context.Context, agentsession.KeyOptions) (agentsession.Key, error), budget time.Duration) *cobra.Command {
	opts := &options{
		io:         f.IO(),
		config:     f.Config,
		budget:     budget,
		stateDir:   gaig.StateDir(),
		sessionKey: sessionKey,
	}

	cmd := &cobra.Command{
		Use:   "attribution-headers",
		Short: "Print the MCP header that links tool calls to the session's audit record. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			Print a JSON object with an %[1]s%[2]s%[1]s header: the Claude Code session ID that %[1]sglab minder session start%[1]s recorded. GitLab links an MCP tool call to the audit record that glab minder audit sync gives the session in the call's project, only if that record is the caller's own; otherwise it ignores the header.

			Claude Code runs this command as the %[1]sheadersHelper%[1]s of a GitLab MCP server. It never prints an %[1]sAuthorization%[1]s header, so Claude Code still signs in to the server with its own OAuth connection. It sends no request and uses no glab credentials.

			On any failure, including taking longer than %[3]s, it prints %[1]s{}%[1]s and the reason to standard error. It also prints %[1]s{}%[1]s when the SessionStart hook recorded no session, and when the MCP server URL is not on a host glab is configured for or that host's API host, over HTTPS unless glab uses HTTP for that host. It is not supported on Windows.
		`, "`", headerName, budget) + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Print the header for the MCP server of GitLab.com, as Claude Code runs the helper
			$ CLAUDE_CODE_MCP_SERVER_URL=https://gitlab.com/api/v4/mcp glab minder session attribution-headers
		`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Hidden:            true,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
			"help:environment":     serverURLEnv + ": the URL of the MCP server, which Claude Code sets for a headers helper. The header is printed only when it is on a host glab is configured for.\n",
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return opts.run(cmd.Context())
		},
	}

	return cmd
}

// run always prints exactly one JSON object and succeeds, so that a failure
// costs the connection its attribution, never the connection itself.
func (o *options) run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, o.budget)
	defer cancel()
	// Bounded returns at the deadline even if a step ignores ctx, such as
	// reading glab's configuration.
	value, err := agentsession.Bounded(ctx, func() (string, error) { return o.sessionValue(ctx) })
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("gave up after %s", o.budget)
	}
	if err != nil {
		o.io.LogErrorf("glab minder session: no %s header: %s\n", headerName, err)
		return WriteEmpty(o.io.StdOut)
	}
	return o.io.PrintJSON(map[string]string{headerName: value})
}

// WriteEmpty prints the empty headers object. It is for when glab fails
// before the helper runs.
func WriteEmpty(w io.Writer) error {
	_, err := io.WriteString(w, "{}\n")
	return err
}

// sessionValue returns the session ID that the SessionStart hook recorded,
// as Claude Code gave it, which audit sync keys the session's GitLab
// sessions with. Errors never include the session ID.
func (o *options) sessionValue(ctx context.Context) (string, error) {
	// Checked first, so that the session is not looked up for another
	// server.
	serverURL := os.Getenv(serverURLEnv)
	if serverURL == "" {
		return "", fmt.Errorf("%s is not set; this command is run by Claude Code as an MCP headers helper", serverURLEnv)
	}
	if err := checkServerURL(o.config(), serverURL); err != nil {
		return "", err
	}

	key, err := o.sessionKey(ctx, agentsession.KeyOptions{
		StateDir: o.stateDir,
		Wait:     true,
	})
	if err != nil {
		return "", err
	}
	if key.Source != agentsession.SourceHook {
		// No GitLab session has a fallback key, so GitLab would ignore it.
		return "", fmt.Errorf("the SessionStart hook recorded no session: %s", key.Reason)
	}
	return key.SessionID, nil
}

// checkServerURL refuses an MCP server URL that is not on a host glab is
// configured for, or that host's API host, so that the session ID never
// goes to another server. It also refuses one that is not HTTPS while glab
// uses HTTPS for the host.
func checkServerURL(cfg config.Config, serverURL string) error {
	u, err := url.Parse(serverURL)
	if err != nil || u.Host == "" {
		return errors.New("the MCP server URL is not a URL")
	}
	// Only the scheme and host are named, as the rest may hold a token.
	server := u.Scheme + "://" + u.Host
	hosts, err := cfg.Hosts()
	if err != nil {
		return fmt.Errorf("could not read the hosts glab is configured for: %w", err)
	}
	matched := ""
	for _, host := range hosts {
		apiHost, _ := cfg.Get(host, "api_host")
		if !onHost(u, host) && (apiHost == "" || !onHost(u, apiHost)) {
			continue
		}
		protocol, _ := cfg.Get(host, "api_protocol")
		if u.Scheme == "https" || (u.Scheme == "http" && protocol == "http") {
			return nil
		}
		matched = host
	}
	if matched != "" {
		return fmt.Errorf("the MCP server URL %s does not use HTTPS, and glab does not use HTTP for %s", server, matched)
	}
	return fmt.Errorf("the MCP server URL %s is not on a host glab is configured for", server)
}

// onHost reports whether u is on host, which may include a port.
func onHost(u *url.URL, host string) bool {
	return strings.EqualFold(withoutDefaultPort(u.Host, u.Scheme), withoutDefaultPort(host, u.Scheme))
}

func withoutDefaultPort(host, scheme string) string {
	switch scheme {
	case "https":
		return strings.TrimSuffix(host, ":443")
	case "http":
		return strings.TrimSuffix(host, ":80")
	}
	return host
}
