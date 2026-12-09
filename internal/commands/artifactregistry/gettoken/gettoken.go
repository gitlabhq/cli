// Package gettoken implements `glab artifact-registry get-token`, which exchanges the
// caller's GitLab credential for a short-lived GitLab Artifact Registry
// access token.
package gettoken

import (
	"context"
	"fmt"
	"time"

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

type options struct {
	io              *iostreams.IOStreams
	apiClient       func(repoHost string) (*api.Client, error)
	bareClient      func(repoHost string) (*api.Client, error)
	defaultHostname string

	hostname           string
	duration           time.Duration
	durationChanged    bool
	requireAttribution bool
	outputFormat       string
}

// NewCmd returns the `glab artifact-registry get-token` command.
func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:        f.IO(),
		apiClient: f.ApiClient,
		bareClient: func(repoHost string) (*api.Client, error) {
			return artifactregistry.NewBareClient(repoHost, f.Config(), f.BuildInfo().UserAgent(), api.WithHTTPDebugWriter(f.HTTPDebugWriter()))
		},
		defaultHostname: f.DefaultHostname(),
	}

	cmd := &cobra.Command{
		Use:   "get-token",
		Short: "Get a short-lived access token for the GitLab Artifact Registry. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			Exchange a GitLab credential for a short-lived access token scoped to the
			GitLab Artifact Registry. The command prints the bare token to stdout,
			so a shell can capture it directly, for example to feed %[1]sdocker login%[1]s.

			Prerequisites:

			- A GitLab Enterprise Edition (EE) instance on GitLab 19.4 or later.

			In a CI/CD job, the command picks the first of these that applies:

			1. The token in %[1]sARTIFACT_CENTRAL_TOKEN%[1]s, which the GitLab Artifact Registry CI/CD template exports. The command prints it as is and sends no request, so %[1]s--duration%[1]s has no effect.
			2. A token exchanged for the job's CI/CD ID token in %[1]sARTIFACT_CENTRAL_ID_TOKEN%[1]s. The token is recorded as built by the job (build attribution). The ID token is a credential: treat it like %[1]sCI_JOB_TOKEN%[1]s and never print or log it. It is presented only to the instance in %[1]sCI_SERVER_URL%[1]s, which is also the default host. The exchange refuses an ID token older than 15 minutes, so run the command early in the job.
			3. A token exchanged for %[1]sCI_JOB_TOKEN%[1]s, when the ID token exchange fails. The command prints a warning on stderr, and the token has no build attribution.

			Without %[1]s--duration%[1]s, a token exchanged for %[1]sARTIFACT_CENTRAL_ID_TOKEN%[1]s, or for %[1]sCI_JOB_TOKEN%[1]s when that exchange fails, is valid for the job's timeout, at most 12 hours. Otherwise the default is 15 minutes.

			In JSON output, %[1]sexpires_at%[1]s is omitted when the token's expiry is unknown, such as an %[1]sARTIFACT_CENTRAL_TOKEN%[1]s that isn't a JWT.

			To fail instead of falling back or using a token without build attribution, pass %[1]s--require-build-attribution%[1]s or set %[1]sARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION%[1]s to %[1]strue%[1]s. The command then prints nothing on stdout and exits with an error. The variable accepts only %[1]strue%[1]s or %[1]sfalse%[1]s, and any other value is an error.

			When build attribution is required, the command skips an %[1]sARTIFACT_CENTRAL_TOKEN%[1]s that carries none and exchanges the ID token instead. Without an ID token, it fails.

			If the job's user belongs to more than one Artifact Central organization, the exchange fails with a conflict. CI/CD jobs don't support that yet, and the command doesn't fall back.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Get a token using the default duration
			glab artifact-registry get-token

			# Get a token valid for one hour
			glab artifact-registry get-token --duration 1h

			# Get a token as JSON, including its expiry and whether it carries build attribution
			glab artifact-registry get-token --output json

			# Get a token in a CI/CD job that declares an ID token, and fail if it can't carry build attribution
			glab artifact-registry get-token --require-build-attribution

			# Declare the ID token in a job's .gitlab-ci.yml
			#   id_tokens:
			#     ARTIFACT_CENTRAL_ID_TOKEN:
			#       aud: $CI_SERVER_URL/api/v4/token_exchange
			#       target_audience: gitlab-artifact-registry
		`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		// mcpannotations.Exclude, not Safe or Destructive: every run mints a
		// live bearer credential and prints it, so an MCP agent invoking this
		// would receive a usable secret. token/create and
		// cluster/agent/get-token, which also print a fresh secret, are
		// excluded for the same reason.
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
			"help:environment": heredoc.Doc(`
				ARTIFACT_CENTRAL_TOKEN: the token the GitLab Artifact Registry CI/CD template exports. When it is valid, get-token prints it as is and sends no request.
				ARTIFACT_CENTRAL_ID_TOKEN: the job's CI/CD ID token, presented to the CI_SERVER_URL instance to exchange for a token with build attribution.
				ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION: when set to "true", has the same effect as --require-build-attribution. Any value other than "true" or "false" is an error.
				CI_SERVER_URL: the job's GitLab instance. The only instance that receives the ID token, and the default host when ARTIFACT_CENTRAL_ID_TOKEN or ARTIFACT_CENTRAL_TOKEN is set.
				CI_SERVER_TLS_CA_FILE: a CA bundle trusted for the ID token exchange, in addition to the system certificates, when the host has no ca_cert configured.
				CI_JOB_TOKEN: exchanged for a token when the ID token exchange fails and build attribution isn't required.
				CI_JOB_TIMEOUT: the lifetime in seconds of a token exchanged for ARTIFACT_CENTRAL_ID_TOKEN, or for CI_JOB_TOKEN when that exchange fails, when --duration isn't set. At most 12 hours.
			`),
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.complete(cmd)

			if err := opts.validate(); err != nil {
				return err
			}
			return opts.run(cmd.Context())
		},
	}

	fl := cmd.Flags()
	fl.StringVar(&opts.hostname, "hostname", "", "GitLab hostname to request the token from. Defaults to the configured GitLab instance, or to the host of CI_SERVER_URL in a CI/CD job with ARTIFACT_CENTRAL_ID_TOKEN or ARTIFACT_CENTRAL_TOKEN set.")
	fl.DurationVar(&opts.duration, "duration", artifactregistry.DefaultDuration, fmt.Sprintf("How long the token should remain valid. Must be between %s and %s. In a CI/CD job with an ID token, defaults to the job's timeout, at most 12h. Has no effect on ARTIFACT_CENTRAL_TOKEN.", artifactregistry.MinDuration, artifactregistry.MaxDuration))
	fl.BoolVar(&opts.requireAttribution, "require-build-attribution", false, "Fail instead of using a token without build attribution. Also enabled by ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION=true.")
	cmdutils.EnableJSONOutput(cmd, opts.io, &opts.outputFormat)

	return cmd
}

func (o *options) complete(cmd *cobra.Command) {
	o.durationChanged = cmd.Flags().Changed("duration")
}

// validate rejects a --hostname that is not a bare hostname, since the value
// decides which host receives the caller's credential, and a --duration
// outside the bounds artifactregistry accepts. An empty hostname means the
// configured instance. The hostname check matches `glab api --hostname`.
func (o *options) validate() error {
	if o.hostname != "" {
		if err := glinstance.HostnameValidator(o.hostname); err != nil {
			return &cmdutils.FlagError{Err: fmt.Errorf("error parsing --hostname: %w", err)}
		}
	}
	if err := artifactregistry.ValidateDuration(o.duration); err != nil {
		return &cmdutils.FlagError{Err: fmt.Errorf("error parsing --duration: %w", err)}
	}
	return nil
}

func (o *options) run(ctx context.Context) error {
	host := o.hostname
	if host == "" {
		host = artifactregistry.DefaultHostname(o.defaultHostname)
	}

	out, err := artifactregistry.Obtain(ctx, artifactregistry.Options{
		BareClient:         func() (*api.Client, error) { return o.bareClient(host) },
		Legacy:             func() (*api.Client, error) { return o.apiClient(host) },
		LegacyDuration:     o.duration,
		Duration:           o.duration,
		DurationSet:        o.durationChanged,
		RequireAttribution: o.requireAttribution,
		Warn: func(msg string) {
			o.io.LogErrorf("%s %s\n", o.io.Color().WarnIcon(), msg)
		},
	})
	if err != nil {
		return fmt.Errorf("failed to get artifact registry token: %w", err)
	}

	switch o.outputFormat {
	case "json":
		return o.printJSON(out.Result)
	default:
		return o.printToken(out.Result)
	}
}

func (o *options) printJSON(result *artifactregistry.ExchangeResult) error {
	return o.io.PrintJSON(struct {
		Token            string    `json:"token"`
		ExpiresAt        time.Time `json:"expires_at,omitzero"`
		BuildAttribution bool      `json:"build_attribution"`
	}{
		Token:            result.Token,
		ExpiresAt:        result.ExpiresAt,
		BuildAttribution: result.BuildAttribution,
	})
}

// printToken writes the bare token so a shell can capture it, e.g.
// TOKEN=$(glab artifact-registry get-token). It uses fmt.Fprintln directly
// rather than o.io.LogInfo, which discards its write error: a dropped error
// here would leave the caller with an empty $TOKEN and exit code 0.
func (o *options) printToken(result *artifactregistry.ExchangeResult) error {
	if _, err := fmt.Fprintln(o.io.StdOut, result.Token); err != nil { //nolint:forbidigo // write error must propagate to the caller
		return err
	}
	return nil
}
