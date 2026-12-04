package cmdutils

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"charm.land/fang/v2"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

// errorHandlerHarness returns IOStreams with a capturable stdout, the stdout
// buffer itself, and fangOut — the writer fang hands the error handler
// directly for the human-readable box, standing in for fang's own
// colorprofile-wrapped stderr in the real binary.
func errorHandlerHarness(t *testing.T) (*iostreams.IOStreams, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	stdout := &bytes.Buffer{}
	fangOut := &bytes.Buffer{}
	ios := &iostreams.IOStreams{StdOut: stdout, JQ: &iostreams.JQFilter{}}
	return ios, stdout, fangOut
}

// jsonErrorOf decodes the machine-readable error object written to stdout.
func jsonErrorOf(t *testing.T, stdout *bytes.Buffer) string {
	t.Helper()
	var got struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &got))
	return got.Error.Message
}

func TestNewGitLabErrorHandler_TextOutput_StdoutStaysEmpty(t *testing.T) {
	ios, stdout, fangOut := errorHandlerHarness(t)

	NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, errors.New("404 Not Found"))

	assert.Empty(t, stdout.String(), "text output must not put anything on stdout")
	assert.Contains(t, fangOut.String(), "404 Not Found")
}

func TestNewGitLabErrorHandler_JSONOutput_WritesObjectToStdout(t *testing.T) {
	ios, stdout, fangOut := errorHandlerHarness(t)
	ios.SetOutputFormat("json")

	NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, errors.New("404 Not Found"))

	assert.Equal(t, "404 Not Found", jsonErrorOf(t, stdout))
	assert.Contains(t, fangOut.String(), "404 Not Found", "human-readable error still goes to stderr")
}

// ExitError.Error() returns only the wrapped error's message; the "log"
// string passed to WrapError is not part of it. This pins that the JSON
// envelope follows the same contract rather than trying to surface the log
// text too.
func TestNewGitLabErrorHandler_JSONOutput_ExitErrorOmitsLogDetail(t *testing.T) {
	ios, stdout, fangOut := errorHandlerHarness(t)
	ios.SetOutputFormat("json")

	NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, WrapError(errors.New("403 Forbidden"), "cannot read variable"))

	assert.Equal(t, "403 Forbidden", jsonErrorOf(t, stdout))
	assert.Contains(t, fangOut.String(), "cannot read variable.\n403 Forbidden.", "stderr still shows the details")
}

func TestNewGitLabErrorHandler_TextOutput_ExitErrorShowsDetails(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		want    string
		notWant string
	}{
		{
			name: "details go on their own line above the cause",
			err:  WrapError(errors.New("403 Forbidden"), "failed to read variable."),
			want: "failed to read variable.\n403 Forbidden.",
		},
		{
			name: "details without final punctuation get a period",
			err:  WrapError(errors.New("not installed"), "skill \"x\" is not installed. Run 'glab skills install x' first"),
			want: "skill \"x\" is not installed. Run 'glab skills install x' first.\nnot installed.",
		},
		{
			name: "details ending in an exclamation mark are kept",
			err:  WrapError(errors.New("401 Unauthorized"), "Could not sign in!"),
			want: "Could not sign in!\n401 Unauthorized.",
		},
		{
			name:    "empty details leave the cause alone",
			err:     WrapErrorWithCode(errors.New("403 Forbidden"), 1, ""),
			want:    "403 Forbidden.",
			notWant: ".\n403 Forbidden",
		},
		{
			name:    "details equal to the cause are not repeated",
			err:     WrapError(errors.New("could not prompt"), "could not prompt"),
			want:    "could not prompt.",
			notWant: "could not prompt.\ncould not prompt",
		},
		{
			name:    "cancelled prompt drops the details",
			err:     WrapError(iostreams.ErrUserCancelled, "could not prompt"),
			want:    "user cancelled.",
			notWant: "could not prompt",
		},
		{
			name:    "details equal to a cause with a final period are not repeated",
			err:     WrapError(errors.New("boom."), "boom"),
			want:    "boom.",
			notWant: "boom.\nboom",
		},
		{
			name: "wrapped exit error",
			err:  fmt.Errorf("listing: %w", WrapError(errors.New("boom"), "failed to list")),
			want: "failed to list.\nlisting: boom.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ios, stdout, fangOut := errorHandlerHarness(t)

			NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, tc.err)

			assert.Empty(t, stdout.String())
			assert.Contains(t, fangOut.String(), tc.want)
			if tc.notWant != "" {
				assert.NotContains(t, fangOut.String(), tc.notWant)
			}
		})
	}
}

func TestNewGitLabErrorHandler_JSONOutput_ContextCanceled(t *testing.T) {
	ios, stdout, fangOut := errorHandlerHarness(t)
	ios.SetOutputFormat("json")

	NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, fmt.Errorf("aborted: %w", context.Canceled))

	assert.Equal(t, errCommandInterrupted.Error(), jsonErrorOf(t, stdout))
	assert.Contains(t, fangOut.String(), errCommandInterrupted.Error())
}

func TestNewGitLabErrorHandler_TextOutput_ContextCanceled(t *testing.T) {
	ios, stdout, fangOut := errorHandlerHarness(t)

	NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, fmt.Errorf("aborted: %w", context.Canceled))

	assert.Empty(t, stdout.String())
	assert.Contains(t, fangOut.String(), errCommandInterrupted.Error())
}

func TestNewGitLabErrorHandler_SilentError_WritesNothing(t *testing.T) {
	ios, stdout, fangOut := errorHandlerHarness(t)

	NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, SilentError)
	assert.Empty(t, stdout.String())
	assert.Empty(t, fangOut.String())

	ios.SetOutputFormat("json")
	NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, SilentError)
	assert.Empty(t, stdout.String(), "SilentError must stay silent in JSON output too")
	assert.Empty(t, fangOut.String())
}

func TestNewGitLabErrorHandler_JSONOutput_IgnoresJQFilter(t *testing.T) {
	// --jq is written against the command's success output, so applying it to
	// the error object would hide the failure behind a filter error.
	ios, stdout, fangOut := errorHandlerHarness(t)
	ios.SetOutputFormat("json")
	require.NoError(t, ios.JQ.Set(".[].id"))

	NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, errors.New("404 Not Found"))

	assert.Equal(t, "404 Not Found", jsonErrorOf(t, stdout))
}

// TestGitLabErrorHandler_EndToEnd drives the whole path the issue describes: a
// command registers --output through EnableJSONOutput, fails before printing
// anything, and fang hands the resulting error to our handler.
func TestGitLabErrorHandler_EndToEnd(t *testing.T) {
	tests := []struct {
		name           string
		args           []string
		wantJSONStdout bool
		wantMessage    string
	}{
		{
			name:           "failure inside RunE with --output=json",
			args:           []string{"KEY", "--output", "json"},
			wantJSONStdout: true,
			wantMessage:    "404 Not Found",
		},
		{
			name:           "failure during argument validation with -F json",
			args:           []string{"-F", "json"},
			wantJSONStdout: true,
			wantMessage:    "accepts 1 arg(s), received 0",
		},
		{
			name:           "failure inside RunE without an output flag",
			args:           []string{"KEY"},
			wantJSONStdout: false,
			wantMessage:    "404 Not Found",
		},
		{
			name:           "failure inside RunE with an explicit text output flag",
			args:           []string{"KEY", "-F", "text"},
			wantJSONStdout: false,
			wantMessage:    "404 Not Found",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ios, stdout, fangOut := errorHandlerHarness(t)
			cmd := &cobra.Command{
				Use:           "test <key>",
				Args:          cobra.ExactArgs(1),
				SilenceUsage:  true,
				SilenceErrors: true,
				RunE:          func(*cobra.Command, []string) error { return errors.New("404 Not Found") },
			}
			var outputFormat string
			EnableJSONOutput(cmd, ios, &outputFormat)
			cmd.SetArgs(tc.args)

			err := cmd.Execute()
			require.Error(t, err)

			NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, err)

			assert.Contains(t, fangOut.String(), tc.wantMessage)
			if !tc.wantJSONStdout {
				assert.Empty(t, stdout.String())
				return
			}
			assert.Equal(t, tc.wantMessage, jsonErrorOf(t, stdout))
		})
	}
}

func TestNewGitLabErrorHandler_KeepsErrorTextAsWritten(t *testing.T) {
	tests := []struct {
		name     string
		errMsg   string
		wantText string
	}{
		{
			name:     "long flag",
			errMsg:   "--title required for snippets",
			wantText: "--title required for snippets.",
		},
		{
			name:     "hyphenated long flag",
			errMsg:   "--source-branch is required",
			wantText: "--source-branch is required.",
		},
		{
			name:     "short flag",
			errMsg:   "-t is required",
			wantText: "-t is required.",
		},
		{
			name:     "single-quoted flag list",
			errMsg:   "'--stdin', '--token', '--job-token', '--web', or '--device' required when not running interactively",
			wantText: "'--stdin', '--token', '--job-token', '--web', or '--device' required when not running interactively.",
		},
		{
			name:     "backtick-quoted flag",
			errMsg:   "`--token` parameter can be omitted only if `CI_JOB_TOKEN` environment variable is set",
			wantText: "`--token` parameter can be omitted only if `CI_JOB_TOKEN` environment variable is set.",
		},
		{
			name:     "uppercase acronym",
			errMsg:   "JSON marshal: boom",
			wantText: "JSON marshal: boom.",
		},
		{
			name:     "prose error keeps lowercase first word",
			errMsg:   "flag needs an argument: -t",
			wantText: "flag needs an argument: -t.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, fangOut := errorHandlerHarness(t)
			cmd := &cobra.Command{
				Use:  "test",
				RunE: func(*cobra.Command, []string) error { return errors.New(tc.errMsg) },
			}
			cmd.SetErr(fangOut)
			cmd.SetArgs([]string{})

			err := fang.Execute(
				t.Context(),
				cmd,
				fang.WithoutCompletions(),
				fang.WithoutManpage(),
				fang.WithoutVersion(),
				fang.WithErrorHandler(NewGitLabErrorHandler(ios)),
			)
			require.EqualError(t, err, tc.errMsg)
			assert.Contains(t, fangOut.String(), tc.wantText)
		})
	}
}

func rateLimitError(t *testing.T, status int, header http.Header) error {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://gitlab.com/api/v4/search", http.NoBody)
	require.NoError(t, err)
	return &gitlab.ErrorResponse{
		Response:   &http.Response{StatusCode: status, Header: header, Request: req},
		StatusCode: status,
		Message:    "429 Too Many Requests",
	}
}

func TestNewGitLabErrorHandler_RateLimitHint(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantHint bool
	}{
		{
			name:     "429 with Retry-After",
			err:      rateLimitError(t, http.StatusTooManyRequests, http.Header{"Retry-After": {"60"}, "Ratelimit-Name": {"search_rate_limit"}}),
			wantHint: true,
		},
		{
			name:     "wrapped 429",
			err:      fmt.Errorf("searching: %w", rateLimitError(t, http.StatusTooManyRequests, http.Header{"Retry-After": {"60"}, "Ratelimit-Name": {"search_rate_limit"}})),
			wantHint: true,
		},
		{
			name: "429 without a wait",
			err:  rateLimitError(t, http.StatusTooManyRequests, http.Header{}),
		},
		{
			name: "other status",
			err:  rateLimitError(t, http.StatusServiceUnavailable, http.Header{"Retry-After": {"60"}}),
		},
	}

	const hint = "(rate limited by search_rate_limit, retry after 1m0s)"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ios, stdout, fangOut := errorHandlerHarness(t)
			ios.SetOutputFormat("json")

			NewGitLabErrorHandler(ios)(fangOut, fang.Styles{}, tt.err)

			if tt.wantHint {
				assert.Contains(t, fangOut.String(), hint)
				assert.Contains(t, jsonErrorOf(t, stdout), hint)
			} else {
				assert.NotContains(t, fangOut.String(), "retry after")
			}
		})
	}
}
