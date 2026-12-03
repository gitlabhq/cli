// Package goauth implements `glab artifact-registry go-auth`, a GOAUTH
// command that hands the go command a fresh Artifact Registry token.
package goauth

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactregistry"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

// basicAuthUser is the user name in the Basic credential. The registry reads
// only the password.
const basicAuthUser = "glab"

type options struct {
	io        *iostreams.IOStreams
	apiClient func(repoHost string) (*api.Client, error)

	registry string
	hostname string

	// registryURL is registry parsed by validate.
	registryURL *url.URL
	// requestURL is the URL the go command passes after a 4xx, or empty on
	// its first call.
	requestURL string
}

// NewCmd returns the `glab artifact-registry go-auth` command.
func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:        f.IO(),
		apiClient: f.ApiClient,
	}

	cmd := &cobra.Command{
		Use:   "go-auth [<url>] --registry <url>",
		Short: "Authenticate the go command against the GitLab Artifact Registry through GOAUTH. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			A %[1]sGOAUTH%[1]s command for Go 1.24 and later. The go command runs it before its first HTTPS request, and again with the request URL and the response on stdin when the server answers with a 4xx status. The command exchanges a new token on the first run and after a %[1]s401%[1]s, so a token that expires during a long build is replaced. After any other status it prints nothing, and the go command keeps its credential. The command writes nothing to disk.

			The command prints %[1]shttps://<host>%[1]s for the host and port of %[1]s--registry%[1]s, without its path, followed by an %[1]sAuthorization%[1]s header. Go 1.24 applies a %[1]sGOAUTH%[1]s credential only to a URL that is the host alone. When the go command passes a URL on another host, the command prints nothing and exchanges no token.

			Setting %[1]sGOAUTH%[1]s replaces its default, %[1]snetrc%[1]s. To keep reading %[1]s.netrc%[1]s as well, use %[1]sGOAUTH='netrc;glab ...'%[1]s. You still need to set %[1]sGOPROXY%[1]s to the registry, %[1]sGONOPROXY=none%[1]s, and %[1]sGONOSUMDB%[1]s to your private module path prefixes.

			Prerequisites:

			- A GitLab Enterprise Edition (EE) instance on GitLab 19.4 or later.
			- %[1]sglab%[1]s on the %[1]sPATH%[1]s of the go command.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Let the go command fetch modules from a Go repository
			export GOPROXY=https://ar.example.com/acme/go/modules,direct
			export GONOPROXY=none
			export GOAUTH='glab artifact-registry go-auth --registry https://ar.example.com/acme/go/modules'
		`),
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		// Excluded like get-token: every run mints a live credential and prints it.
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.complete(args)
			if err := opts.validate(); err != nil {
				return err
			}
			return opts.run(cmd.Context())
		},
	}

	fl := cmd.Flags()
	fl.StringVar(&opts.registry, "registry", "", "Go repository URL. Must use https.")
	cobra.CheckErr(cmd.MarkFlagRequired("registry"))
	fl.StringVar(&opts.hostname, "hostname", "", "GitLab hostname to request the token from. Defaults to the configured GitLab instance.")

	return cmd
}

func (o *options) complete(args []string) {
	if len(args) == 1 {
		o.requestURL = args[0]
	}
}

func (o *options) validate() error {
	if o.hostname != "" {
		if err := glinstance.HostnameValidator(o.hostname); err != nil {
			return &cmdutils.FlagError{Err: fmt.Errorf("error parsing --hostname: %w", err)}
		}
	}
	u, err := url.Parse(o.registry)
	if err != nil || u.Host == "" {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must be a URL with a scheme and host, for example https://registry.example.com (got %q)", o.registry)}
	}
	if u.Scheme != "https" {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must be an https URL (got %q); the go command sends credentials only over HTTPS", o.registry)}
	}
	o.registryURL = u
	return nil
}

func (o *options) run(ctx context.Context) error {
	if o.requestURL != "" {
		u, err := url.Parse(o.requestURL)
		if err != nil {
			return fmt.Errorf("invalid URL argument %q: %w", o.requestURL, err)
		}
		// The go command calls every GOAUTH command after any 4xx, including a
		// 404 from proxy.golang.org; a token for this registry cannot help there.
		if u.Host != o.registryURL.Host {
			return nil
		}
		// The go command writes the 4xx response to stdin. Only a 401 means a
		// missing or expired token; the registry masks permission errors as
		// 404, and with GOPROXY=<registry>,direct every public module is a 404.
		// Printing nothing keeps the go command's cached credential.
		res, err := http.ReadResponse(bufio.NewReader(o.io.In), nil)
		if err != nil {
			return fmt.Errorf("invalid response on stdin: %w", err)
		}
		_ = res.Body.Close() // Only the status line is used.
		if res.StatusCode != http.StatusUnauthorized {
			return nil
		}
	}

	apiClient, err := o.apiClient(o.hostname)
	if err != nil {
		return err
	}
	result, err := artifactregistry.NewClient(apiClient.Lab()).ExchangeToken(ctx, artifactregistry.DefaultDuration)
	if err != nil {
		return fmt.Errorf("failed to get artifact registry token: %w", err)
	}

	credential := base64.StdEncoding.EncodeToString([]byte(basicAuthUser + ":" + result.Token))
	// The write error propagates: a lost write would leave go without a
	// credential and this command exiting 0.
	_, err = fmt.Fprintf(o.io.StdOut, "https://%s\n\nAuthorization: Basic %s\n\n", o.registryURL.Host, credential) //nolint:forbidigo // GOAUTH output format
	return err
}
