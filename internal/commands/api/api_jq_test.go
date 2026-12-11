//go:build !integration

package api

import (
	"bytes"
	"cmp"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/test"
)

// reply describes one HTTP response served by runAPIWithJQ. An empty
// contentType means application/json.
type reply struct {
	status      int
	contentType string
	body        string
	link        string
}

// runAPIWithJQ drives glab api through cobra, so AddJQFlag's PreRunE runs,
// serves the replies in order, and captures stdout and stderr, which
// runAPIArgv discards.
func runAPIWithJQ(t *testing.T, cli string, replies []reply, opts ...cmdtest.FactoryOption) (*test.CmdOut, []*http.Request, error) {
	t.Helper()

	var requests []*http.Request
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Less(t, len(requests), len(replies), "unexpected request %s", req.URL)
		r := replies[len(requests)]
		requests = append(requests, req)

		header := http.Header{"Content-Type": []string{cmp.Or(r.contentType, "application/json")}}
		if r.link != "" {
			header.Set("Link", r.link)
		}
		return &http.Response{
			Proto:      "HTTP/1.1",
			Status:     http.StatusText(r.status),
			StatusCode: r.status,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(r.body)),
			Request:    req,
		}, nil
	})
	client := cmdtest.NewTestApiClient(t, &http.Client{Transport: tr}, "OTOKEN", "gitlab.com")

	exec := cmdtest.SetupCmdForTest(t, func(f cmdutils.Factory) *cobra.Command {
		return NewCmdApi(f, nil)
	}, false, append([]cmdtest.FactoryOption{cmdtest.WithApiClient(client)}, opts...)...)

	out, err := exec(cli)
	return out, requests, err
}

func Test_apiJQ_preservesLargeInteger(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "user --jq .", []reply{
		{status: http.StatusOK, body: "18446744073709551615"},
	})

	require.NoError(t, err)
	assert.Equal(t, "18446744073709551615\n", out.String())
}

func Test_apiJQ_selectsStringField(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "user --jq .username", []reply{
		{status: http.StatusOK, body: `{"id":1,"username":"alice"}`},
	})

	require.NoError(t, err)
	assert.Equal(t, "alice\n", out.String())
	assert.Empty(t, out.Stderr())
}

func Test_apiJQ_multipleResults(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "projects --jq .[].id", []reply{
		{status: http.StatusOK, body: `[{"id":1},{"id":2}]`},
	})

	require.NoError(t, err)
	assert.Equal(t, "1\n2\n", out.String())
}

func Test_apiJQ_noResults(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "projects --jq .[]", []reply{
		{status: http.StatusOK, body: `[]`},
	})

	require.NoError(t, err)
	assert.Empty(t, out.String())
}

func Test_apiJQ_createdResponseIsFiltered(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "projects -X POST -f name=demo --jq .id", []reply{
		{status: http.StatusCreated, body: `{"id":42,"name":"demo"}`},
	})

	require.NoError(t, err)
	assert.Equal(t, "42\n", out.String())
}

func Test_apiJQ_nonJSONResponseIsNotFiltered(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "projects/1/repository/files/README.md/raw --jq .username", []reply{
		{status: http.StatusOK, contentType: "text/plain", body: "# README\n"},
	})

	require.NoError(t, err)
	assert.Equal(t, "# README\n", out.String())
}

func Test_apiJQ_errorResponseIsNotFiltered(t *testing.T) {
	body := `{"message":"404 Project Not Found"}`
	out, _, err := runAPIWithJQ(t, "projects/999 --jq .id", []reply{
		{status: http.StatusNotFound, body: body},
	})

	require.ErrorIs(t, err, cmdutils.SilentError)
	assert.JSONEq(t, body, out.String())
	assert.Contains(t, out.Stderr(), "glab: 404 Project Not Found (HTTP 404)")
}

func Test_apiJQ_errorStatusWithoutMessageIsNotFiltered(t *testing.T) {
	body := `{"error":"insufficient_scope"}`
	out, _, err := runAPIWithJQ(t, "user --jq .error", []reply{
		{status: http.StatusForbidden, body: body},
	})

	require.ErrorIs(t, err, cmdutils.SilentError)
	assert.JSONEq(t, body, out.String())
	assert.Contains(t, out.Stderr(), "glab: HTTP 403")
}

func Test_apiJQ_graphQLErrorIsNotFiltered(t *testing.T) {
	body := `{"errors":[{"message":"Field 'nope' doesn't exist"}]}`
	out, _, err := runAPIWithJQ(t, "graphql -f query={nope} --jq .data", []reply{
		{status: http.StatusOK, body: body},
	})

	require.ErrorIs(t, err, cmdutils.SilentError)
	assert.JSONEq(t, body, out.String())
	assert.Contains(t, out.Stderr(), "Field 'nope' doesn't exist")
}

func Test_apiJQ_emptyBodyPrintsNothing(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "projects/1 -X HEAD --jq .", []reply{
		{status: http.StatusOK},
	})

	require.NoError(t, err)
	assert.Empty(t, out.String())
}

func Test_apiJQ_whitespaceBodyPrintsNothing(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "projects/1 --jq .", []reply{
		{status: http.StatusOK, body: " \r\n\t"},
	})

	require.NoError(t, err)
	assert.Empty(t, out.String())
}

func Test_apiJQ_invalidJSONBodyIsAnError(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "user --jq .", []reply{
		{status: http.StatusOK, body: `{"id":`},
	})

	require.ErrorContains(t, err, "--jq input is not valid JSON")
	assert.Empty(t, out.String())
}

func Test_apiJQ_rejectsNDJSONOutput(t *testing.T) {
	_, requests, err := runAPIWithJQ(t, "user --output ndjson --jq .", nil)

	require.ErrorContains(t, err, `using --jq requires --output=json (got "ndjson")`)
	assert.Empty(t, requests)
}

func Test_apiJQ_rejectsInvalidExpression(t *testing.T) {
	_, requests, err := runAPIWithJQ(t, "user --jq .[", nil)

	require.ErrorContains(t, err, "invalid --jq expression")
	assert.Empty(t, requests)
}

func Test_apiJQ_runtimeError(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "projects --jq .foo", []reply{
		{status: http.StatusOK, body: `[{"id":1}]`},
	})

	require.ErrorContains(t, err, "--jq error")
	assert.Empty(t, out.String())
}

func Test_apiJQ_paginateRESTFiltersEachPage(t *testing.T) {
	out, requests, err := runAPIWithJQ(t, "issues --paginate --jq length", []reply{
		{status: http.StatusOK, body: `[{"id":1},{"id":2}]`, link: `<https://gitlab.com/api/v4/issues?page=2>; rel="next"`},
		{status: http.StatusOK, body: `[{"id":3}]`},
	})

	require.NoError(t, err)
	assert.Equal(t, "2\n1\n", out.String())
	require.Len(t, requests, 2)
	assert.Equal(t, "https://gitlab.com/api/v4/issues?page=2", requests[1].URL.String())
}

func Test_apiJQ_paginateGraphQLFollowsEndCursor(t *testing.T) {
	out, requests, err := runAPIWithJQ(t, `graphql --paginate -f query=q --jq .data.nodes[]`, []reply{
		{status: http.StatusOK, body: `{"data":{"nodes":["one"],"pageInfo":{"endCursor":"END1","hasNextPage":true}}}`},
		{status: http.StatusOK, body: `{"data":{"nodes":["two"],"pageInfo":{"endCursor":"END2","hasNextPage":false}}}`},
	})

	require.NoError(t, err)
	assert.Equal(t, "one\ntwo\n", out.String())
	require.Len(t, requests, 2)
	secondBody, readErr := io.ReadAll(requests[1].Body)
	require.NoError(t, readErr)
	assert.Contains(t, string(secondBody), `"endCursor":"END1"`)
}

func Test_apiJQ_silentPrintsNothing(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "user --silent --jq .username", []reply{
		{status: http.StatusOK, body: `{"username":"alice"}`},
	})

	require.NoError(t, err)
	assert.Empty(t, out.String())
}

func Test_apiJQ_silentRuntimeErrorFails(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "projects --silent --jq .foo", []reply{
		{status: http.StatusOK, body: `[{"id":1}]`},
	})

	require.ErrorContains(t, err, "--jq error")
	assert.Empty(t, out.String())
}

func Test_apiJQ_includeHeadersAreNotFiltered(t *testing.T) {
	out, _, err := runAPIWithJQ(t, "user -i --jq .username", []reply{
		{status: http.StatusOK, body: `{"username":"alice"}`},
	})

	require.NoError(t, err)
	assert.Contains(t, out.String(), "HTTP/1.1 OK")
	assert.Contains(t, out.String(), "Content-Type: application/json")
	assert.True(t, strings.HasSuffix(out.String(), "\r\n\r\nalice\n"), "got %q", out.String())
}

func Test_apiJQ_colorEnabledOutputIsCompact(t *testing.T) {
	body := `{"id": 1, "username": "alice"}`
	colorIOS := func() cmdtest.FactoryOption {
		ios, _, _, _ := cmdtest.TestIOStreams(iostreams.WithColorEnabled(true))
		return cmdtest.WithIOStreamsOverride(ios)
	}

	plain, _, err := runAPIWithJQ(t, "user", []reply{{status: http.StatusOK, body: body}}, colorIOS())
	require.NoError(t, err)
	require.Contains(t, plain.String(), "\x1b[", "without --jq the response is colorized")

	out, _, err := runAPIWithJQ(t, "user --jq .", []reply{{status: http.StatusOK, body: body}}, colorIOS())
	require.NoError(t, err)
	assert.JSONEq(t, body, out.String())
	assert.NotContains(t, out.String(), "\x1b[")
	assert.NotContains(t, out.String(), " ")
	assert.Equal(t, 1, strings.Count(out.String(), "\n"))
}

func Test_apiJQ_pagerStartsOnlyWhenThereIsOutput(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantPaged bool
	}{
		{name: "results are paged", body: `[1]`, wantPaged: true},
		{name: "no results never page", body: `[]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "paged")
			ios := iostreams.New(
				iostreams.WithStdout(&bytes.Buffer{}, true),
				iostreams.WithPagerCommand("sh -c 'cat > "+marker+"'"),
			)

			_, _, err := runAPIWithJQ(t, "projects --jq .[]", []reply{
				{status: http.StatusOK, body: tt.body},
			}, cmdtest.WithIOStreamsOverride(ios))
			require.NoError(t, err)

			got, readErr := os.ReadFile(marker)
			if !tt.wantPaged {
				assert.True(t, os.IsNotExist(readErr), "pager must not start, got %q", got)
				return
			}
			require.NoError(t, readErr)
			assert.Equal(t, "1", strings.TrimSpace(string(got)))
		})
	}
}
