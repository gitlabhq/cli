//go:build !integration

package query

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	analyticsapi "gitlab.com/gitlab-org/cli/internal/commands/analytics/api"
	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// GroupOverride reads a package-level viper in cmdutils, so these tests don't
// call t.Parallel.

const issuesPage = `{"data": {"count": 3, "nodes": [
	{"title": "Add charts", "author": {"username": "alice"}, "confidential": false, "weight": 3}
], "pageInfo": {"hasNextPage": true, "endCursor": "MA"}}, "fields": [
	{"key": "title", "label": "Title"},
	{"key": "author", "label": "Author"},
	{"key": "confidential", "label": "Confidential"},
	{"key": "weight", "label": "Weight"}
], "error": null}`

const lastPage = `{"data": {"count": 3, "nodes": [
	{"title": "Fix tables"},
	{"title": "Add docs"}
], "pageInfo": {"hasNextPage": false}}, "fields": [
	{"key": "title", "label": "Title"}
], "error": null}`

type stubResponse struct {
	status int
	body   string
}

type glqlRequest struct {
	GLQLYAML string `json:"glql_yaml"`
	After    string `json:"after"`
}

type recorder struct {
	mu       sync.Mutex
	requests []glqlRequest
}

func (r *recorder) all() []glqlRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]glqlRequest(nil), r.requests...)
}

// newClient serves the responses to POST /api/v4/glql in order.
func newClient(t *testing.T, responses ...stubResponse) (*gitlab.Client, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v4/glql" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req glqlRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding the request body: %v", err)
		}

		rec.mu.Lock()
		n := len(rec.requests)
		rec.requests = append(rec.requests, req)
		rec.mu.Unlock()

		if n >= len(responses) {
			t.Errorf("unexpected request %d", n+1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		resp := responses[n]
		w.Header().Set("Content-Type", "application/json")
		if resp.status != 0 {
			w.WriteHeader(resp.status)
		}
		_, _ = w.Write([]byte(resp.body))
	}))
	t.Cleanup(srv.Close)

	client, err := gitlab.NewClient("token", gitlab.WithBaseURL(srv.URL+"/api/v4"))
	require.NoError(t, err)
	return client, rec
}

func setupCmd(t *testing.T, client *gitlab.Client, isTTY bool, opts ...cmdtest.FactoryOption) cmdtest.CmdExecFunc {
	t.Helper()
	opts = append([]cmdtest.FactoryOption{
		cmdtest.WithGitLabClient(client),
		cmdtest.WithBaseRepo("OWNER", "REPO", glinstance.DefaultHostname),
	}, opts...)
	return cmdtest.SetupCmdForTest(t, NewCmd, isTTY, opts...)
}

// sent decodes the GLQL block of the only request, so tests compare options
// rather than YAML formatting.
func sent(t *testing.T, rec *recorder) map[string]any {
	t.Helper()
	requests := rec.all()
	require.Len(t, requests, 1)
	var block map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(requests[0].GLQLYAML), &block))
	return block
}

func TestBareQueryRunsInTheCurrentProject(t *testing.T) {
	client, rec := newClient(t, stubResponse{body: lastPage})

	out, err := setupCmd(t, client, false)(`'type = Issue AND state = opened'`)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"project": "OWNER/REPO", "query": "type = Issue AND state = opened"}, sent(t, rec))
	assert.Equal(t, "Title\nFix tables\nAdd docs\n", out.String())
}

func TestBareQueryRunsInTheGroupFromTheFlag(t *testing.T) {
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false)(`'type = MergeRequest' --group gitlab-org`)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"group": "gitlab-org", "query": "type = MergeRequest"}, sent(t, rec))
}

// The API gives a project or group named in the query precedence over the
// option, so the option is always sent.
func TestQueryThatNamesItsScopeStillSendsTheCurrentProject(t *testing.T) {
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false)(`'type = Issue AND project = "gitlab-org/cli"'`)
	require.NoError(t, err)

	assert.Equal(t, "OWNER/REPO", sent(t, rec)["project"])
}

func TestBareQueryRunsInTheProjectFromTheRepoFlag(t *testing.T) {
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false)(`'type = Issue' -R gitlab-org/cli`)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"project": "gitlab-org/cli", "query": "type = Issue"}, sent(t, rec))
}

func TestBareQueryRunsInTheGroupFromTheEnvironment(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "gitlab-org")
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false)(`'type = Issue'`)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"group": "gitlab-org", "query": "type = Issue"}, sent(t, rec))
}

func TestGroupAndRepoTogetherAreRejected(t *testing.T) {
	client, _ := newClient(t)

	_, err := setupCmd(t, client, false)(`'type = Issue' --group gitlab-org -R gitlab-org/cli`)

	require.ErrorContains(t, err, "none of the others can be")
}

func TestQueryOutsideARepositoryHasNoScope(t *testing.T) {
	tests := map[string]error{
		"not a git repository": fmt.Errorf("%w: exit status 128", git.ErrNotAGitRepository),
		"no git remotes":       cmdutils.ErrNoGitRemotes,
	}
	for name, repoErr := range tests {
		t.Run(name, func(t *testing.T) {
			client, rec := newClient(t, stubResponse{body: lastPage})

			_, err := setupCmd(t, client, false, cmdtest.WithBaseRepoError(repoErr))(`'type = Issue'`)
			require.NoError(t, err)

			assert.Equal(t, map[string]any{"query": "type = Issue"}, sent(t, rec))
		})
	}
}

func TestFailedQueryOutsideARepositorySuggestsAScope(t *testing.T) {
	scopeErr := stubResponse{status: http.StatusBadRequest, body: `{"error": "Error: ` + "`project or group`" + ` is required for merge requests."}`}

	t.Run("outside a repository", func(t *testing.T) {
		client, _ := newClient(t, scopeErr)

		_, err := setupCmd(t, client, false, cmdtest.WithBaseRepoError(git.ErrNotAGitRepository))(`'type = MergeRequest'`)

		require.EqualError(t, err, "GLQL query failed: Error: `project or group` is required for merge requests. No project or group was found: use --repo or --group to choose one")
	})

	t.Run("outside a repository, for a source that needs a project", func(t *testing.T) {
		client, _ := newClient(t, stubResponse{status: http.StatusBadRequest, body: `{"error": "Error: ` + "`project`" + ` is required for pipelines."}`})

		_, err := setupCmd(t, client, false, cmdtest.WithBaseRepoError(git.ErrNotAGitRepository))(`'type = Pipeline'`)

		require.EqualError(t, err, "GLQL query failed: Error: `project` is required for pipelines. No project was found: use --repo to choose one")
	})

	t.Run("outside a repository, for a source that needs a group", func(t *testing.T) {
		client, _ := newClient(t, stubResponse{status: http.StatusBadRequest, body: `{"error": "Error: ` + "`namespace`" + ` is required for projects."}`})

		_, err := setupCmd(t, client, false, cmdtest.WithBaseRepoError(git.ErrNotAGitRepository))(`'type = Project'`)

		require.EqualError(t, err, "GLQL query failed: Error: `namespace` is required for projects. This query needs a group: use --group to choose one")
	})

	t.Run("for a block that names a project, for a source that needs a group", func(t *testing.T) {
		client, _ := newClient(t, stubResponse{status: http.StatusBadRequest, body: `{"error": "Error: ` + "`namespace`" + ` is required for projects."}`})

		_, err := setupCmd(t, client, false, cmdtest.WithStdin("project: gitlab-org/cli\nquery: type = Project"))(`- --group gitlab-org`)

		require.EqualError(t, err, "GLQL query failed: Error: `namespace` is required for projects. This query needs a group: set group in the GLQL block")
	})

	t.Run("in a repository, for a source that needs a group", func(t *testing.T) {
		client, _ := newClient(t, stubResponse{status: http.StatusBadRequest, body: `{"error": "Error: ` + "`namespace`" + ` is required for projects."}`})

		_, err := setupCmd(t, client, false)(`'type = Project'`)

		require.EqualError(t, err, "GLQL query failed: Error: `namespace` is required for projects. This query needs a group: use --group to choose one")
	})

	t.Run("in a repository", func(t *testing.T) {
		client, _ := newClient(t, scopeErr)

		_, err := setupCmd(t, client, false)(`'type = MergeRequest'`)

		require.EqualError(t, err, "GLQL query failed: Error: `project or group` is required for merge requests")
	})

	t.Run("outside a repository, when the query fails for another reason", func(t *testing.T) {
		client, _ := newClient(t, stubResponse{status: http.StatusServiceUnavailable, body: `{"error": "Query timed out"}`})

		_, err := setupCmd(t, client, false, cmdtest.WithBaseRepoError(git.ErrNotAGitRepository))(`'type = MergeRequest'`)

		require.EqualError(t, err, "GLQL query failed: Query timed out")
	})

	t.Run("outside a repository, when the request fails", func(t *testing.T) {
		client, _ := newClient(t, stubResponse{status: http.StatusUnauthorized, body: `{"message": "401 Unauthorized"}`})

		_, err := setupCmd(t, client, false, cmdtest.WithBaseRepoError(git.ErrNotAGitRepository))(`'type = MergeRequest'`)

		require.Error(t, err)
		assert.NotContains(t, err.Error(), "--repo")
	})
}

func TestOtherRepositoryErrorsAreReturned(t *testing.T) {
	client, rec := newClient(t)

	_, err := setupCmd(t, client, false, cmdtest.WithBaseRepoError(errors.New("remote host does not match")))(`'type = Issue'`)

	require.EqualError(t, err, "remote host does not match")
	assert.Empty(t, rec.all())
}

func TestYAMLBlockGetsTheScope(t *testing.T) {
	block := "mode: analytics\ndimensions: ref\nmetrics: totalCount\nquery: type = Pipeline AND finished >= -30d"
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false, cmdtest.WithStdin(block))(`- --group gitlab-org`)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{
		"mode":       "analytics",
		"dimensions": "ref",
		"metrics":    "totalCount",
		"query":      "type = Pipeline AND finished >= -30d",
		"group":      "gitlab-org",
	}, sent(t, rec))
}

func TestBlockThatSetsItsScopeKeepsIt(t *testing.T) {
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false, cmdtest.WithStdin("project: gitlab-org/cli\nquery: type = Issue"))(`- --group gitlab-org`)
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"project": "gitlab-org/cli", "query": "type = Issue"}, sent(t, rec))
}

func TestFrontMatterBlockGetsTheScope(t *testing.T) {
	tests := map[string]string{
		"LF":   "---\nfields: title\nlimit: 5\n---\ntype = Issue AND state = opened\n",
		"CRLF": "---\r\nfields: title\r\nlimit: 5\r\n---\r\ntype = Issue AND state = opened\r\n",
	}
	for name, block := range tests {
		t.Run(name, func(t *testing.T) {
			client, rec := newClient(t, stubResponse{body: lastPage})

			_, err := setupCmd(t, client, false, cmdtest.WithStdin(block))("-")
			require.NoError(t, err)

			assert.Equal(t, map[string]any{
				"fields":  "title",
				"limit":   5,
				"query":   "type = Issue AND state = opened",
				"project": "OWNER/REPO",
			}, sent(t, rec))
		})
	}
}

func TestYAMLDocumentMarkerIsNotFrontMatter(t *testing.T) {
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false, cmdtest.WithStdin("---\nfields: title\nquery: type = Issue"))("-")
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"fields": "title", "query": "type = Issue", "project": "OWNER/REPO"}, sent(t, rec))
}

func TestEmptyFrontMatterIsAccepted(t *testing.T) {
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false, cmdtest.WithStdin("---\n---\ntype = Issue"))("-")
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"query": "type = Issue", "project": "OWNER/REPO"}, sent(t, rec))
}

func TestNullFrontMatterIsAccepted(t *testing.T) {
	tests := map[string]string{
		"null": "---\nnull\n---\ntype = Issue",
		"~":    "---\n~\n---\ntype = Issue",
	}
	for name, block := range tests {
		t.Run(name, func(t *testing.T) {
			client, rec := newClient(t, stubResponse{body: lastPage})

			_, err := setupCmd(t, client, false, cmdtest.WithStdin(block))("-")
			require.NoError(t, err)

			assert.Equal(t, map[string]any{"query": "type = Issue", "project": "OWNER/REPO"}, sent(t, rec))
		})
	}
}

func TestYAMLBlockBetweenFrontMatterDelimitersKeepsItsQuery(t *testing.T) {
	client, rec := newClient(t, stubResponse{body: lastPage})

	_, err := setupCmd(t, client, false, cmdtest.WithStdin("---\nfields: title\nquery: type = Issue\n---"))("-")
	require.NoError(t, err)

	assert.Equal(t, map[string]any{"fields": "title", "query": "type = Issue", "project": "OWNER/REPO"}, sent(t, rec))
}

func TestFrontMatterWithoutAQueryIsRejected(t *testing.T) {
	client, rec := newClient(t)

	_, err := setupCmd(t, client, false, cmdtest.WithStdin("---\nfields: title\n---"))("-")

	require.ErrorContains(t, err, "the GLQL block has no query")
	assert.Empty(t, rec.all())
}

func TestInvalidFrontMatterIsRejected(t *testing.T) {
	client, _ := newClient(t)

	_, err := setupCmd(t, client, false, cmdtest.WithStdin("---\nfields: [title\n---\ntype = Issue"))("-")

	require.ErrorContains(t, err, "invalid GLQL front matter")
}

func TestTableFormatsNestedAndScalarValues(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: issuesPage})

	out, err := setupCmd(t, client, false)(`'type = Issue'`)
	require.NoError(t, err)

	assert.Equal(t, "Title\tAuthor\tConfidential\tWeight\nAdd charts\t{\"username\":\"alice\"}\tfalse\t3\n", out.String())
}

const formattedPage = `{"data": {"count": 1, "nodes": [{
	"author": {"username": "alice", "avatarUrl": "/a.png"},
	"labels": {"nodes": [{"title": "frontend"}, {"title": "analytics"}]},
	"assignees": {"nodes": []},
	"milestone": {"title": "19.8", "id": "gid://gitlab/Milestone/1"},
	"workItem": {"reference": "#8782", "title": "Format cells"},
	"extra": {"foo": "bar"},
	"successRate": 0.7679,
	"p50": 872.5,
	"p95": 7500,
	"timeToMerge": 273600,
	"queuedDuration": 90,
	"timeToMergeSum": 1e12
}], "pageInfo": {}}, "fields": [
	{"key": "author", "label": "Author", "field": "author"},
	{"key": "labels", "label": "Labels", "field": "labels"},
	{"key": "assignees", "label": "Assignees", "field": "assignees"},
	{"key": "milestone", "label": "Milestone", "field": "milestone"},
	{"key": "workItem", "label": "Work item", "field": "workItem"},
	{"key": "extra", "label": "Extra", "field": "extra"},
	{"key": "successRate", "label": "Success rate"},
	{"key": "p50", "label": "p50", "field": "durationQuantile"},
	{"key": "p95", "label": "p95", "field": "durationQuantile"},
	{"key": "timeToMerge", "label": "Time to merge"},
	{"key": "queuedDuration", "label": "Queued duration"},
	{"key": "timeToMergeSum", "label": "Time to merge sum"}
]}`

func TestTTYTableFormatsRatesDurationsAndNestedValues(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: formattedPage})

	out, err := setupCmd(t, client, true)(`'type = MergeRequest'`)
	require.NoError(t, err)

	got := out.String()
	assert.Contains(t, got, "@alice")
	assert.Contains(t, got, "frontend, analytics")
	assert.Contains(t, got, "19.8")
	assert.Contains(t, got, "#8782")
	assert.Contains(t, got, "76.8%")
	assert.Contains(t, got, "14m 33s")
	assert.Contains(t, got, "2h 05m")
	assert.Contains(t, got, "3d 4h", "a time to merge of days shows days and hours")
	assert.Contains(t, got, "01m 30s", "a field ending in Duration is a duration")
	assert.Contains(t, got, "1000000000000", "a sum too large for a duration stays in seconds")
	assert.Contains(t, got, `{"foo":"bar"}`, "an object with no known label falls back to JSON")
	assert.NotContains(t, got, "avatarUrl")
	assert.NotContains(t, got, `{"nodes":[]}`, "an empty connection is an empty cell")
}

func TestPipedTableKeepsRawValues(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: formattedPage})

	out, err := setupCmd(t, client, false)(`'type = MergeRequest'`)
	require.NoError(t, err)

	got := out.String()
	assert.Contains(t, got, `{"avatarUrl":"/a.png","username":"alice"}`)
	assert.Contains(t, got, "0.7679")
	assert.Contains(t, got, "872.5")
	assert.NotContains(t, got, "76.8%")
	assert.NotContains(t, got, "@alice")
}

func TestNullValuesPrintAsEmptyCells(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: `{"data": {"count": 1, "nodes": [{"title": "Draft", "milestone": null}], "pageInfo": {}}, "fields": [
		{"key": "title", "label": "Title"}, {"key": "milestone", "label": "Milestone"}
	]}`})

	out, err := setupCmd(t, client, false)(`'type = Issue'`)
	require.NoError(t, err)

	assert.Equal(t, "Title\tMilestone\nDraft\t\n", out.String())
}

func TestEmptyResultSaysSo(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: `{"data": {"count": 0, "nodes": [], "pageInfo": {}}, "fields": [{"key": "title", "label": "Title"}]}`})

	out, err := setupCmd(t, client, false)(`'type = Issue'`)
	require.NoError(t, err)

	assert.Equal(t, "No results.\n", out.String())
}

func TestTTYSaysHowManyRowsAreShown(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: issuesPage})

	out, err := setupCmd(t, client, true)(`'type = Issue'`)
	require.NoError(t, err)

	assert.Contains(t, out.Stderr(), "Showing 1 of 3 rows.")
}

func TestPipedOutputHasNoRowCountHint(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: issuesPage})

	out, err := setupCmd(t, client, false)(`'type = Issue'`)
	require.NoError(t, err)

	assert.Empty(t, out.Stderr())
}

func TestJSONPrintsTheAPIResponseUnchanged(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: issuesPage})

	out, err := setupCmd(t, client, false)(`'type = Issue' --output json`)
	require.NoError(t, err)

	assert.JSONEq(t, issuesPage, out.String())
}

func TestJQFiltersTheJSONOutput(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: lastPage})

	out, err := setupCmd(t, client, false)(`'type = Issue' --output json --jq '.data.nodes[].title'`)
	require.NoError(t, err)

	assert.Equal(t, "Fix tables\nAdd docs\n", out.String())
}

func TestNotFoundExplainsTheVersionRequirement(t *testing.T) {
	client, _ := newClient(t, stubResponse{status: http.StatusNotFound, body: `{"message": "404 Not Found"}`})

	_, err := setupCmd(t, client, false)(`'type = Issue'`)

	require.ErrorIs(t, err, analyticsapi.ErrUnavailable)
}

func TestTimeoutsAndRateLimitsAreNotRetried(t *testing.T) {
	tests := map[string]stubResponse{
		"timeout":      {status: http.StatusServiceUnavailable, body: `{"error": "Query timed out"}`},
		"rate limited": {status: http.StatusTooManyRequests, body: `{"error": "Query temporarily blocked due to repeated timeouts."}`},
	}
	for name, resp := range tests {
		t.Run(name, func(t *testing.T) {
			client, rec := newClient(t, resp)

			_, err := setupCmd(t, client, false)(`'type = Issue'`)

			require.ErrorContains(t, err, "GLQL query failed: Q")
			assert.Len(t, rec.all(), 1)
		})
	}
}

func TestErrorWithoutAMessageKeepsTheStatus(t *testing.T) {
	client, _ := newClient(t, stubResponse{status: http.StatusInternalServerError, body: `<html>Internal Server Error</html>`})

	_, err := setupCmd(t, client, false)(`'type = Issue'`)

	require.ErrorContains(t, err, "GLQL query failed")
	require.ErrorContains(t, err, "500")
}

func TestQueryErrorIsReportedWithoutItsClosingPeriod(t *testing.T) {
	client, _ := newClient(t, stubResponse{body: `{"error": "Unknown field: foo."}`})

	_, err := setupCmd(t, client, false)(`'type = Issue'`)

	require.EqualError(t, err, "GLQL query failed: Unknown field: foo")
}

func TestQueryIsRequired(t *testing.T) {
	client, _ := newClient(t)

	_, err := setupCmd(t, client, false, cmdtest.WithStdin("  \n"))("-")

	require.ErrorContains(t, err, "a GLQL query is required")
}

func TestInvalidOutputFormatIsRejected(t *testing.T) {
	client, _ := newClient(t)

	_, err := setupCmd(t, client, false)(`'type = Issue' --output yaml`)

	require.ErrorContains(t, err, "yaml")
}

func TestFlagsFillInABareQuery(t *testing.T) {
	tests := []struct {
		flags string
		want  map[string]any
	}{
		{`--mode standard`, map[string]any{"mode": "standard"}},
		{`--fields title,author`, map[string]any{"fields": "title,author"}},
		{`--sort 'created desc'`, map[string]any{"sort": "created desc"}},
		{`--limit 10`, map[string]any{"limit": 10}},
		{`--mode analytics --dimensions ref`, map[string]any{"mode": "analytics", "dimensions": "ref"}},
		{`--mode analytics --metrics totalCount`, map[string]any{"mode": "analytics", "metrics": "totalCount"}},
	}
	for _, tc := range tests {
		t.Run(tc.flags, func(t *testing.T) {
			client, rec := newClient(t, stubResponse{body: lastPage})

			_, err := setupCmd(t, client, false)(`'type = Issue' ` + tc.flags)
			require.NoError(t, err)

			tc.want["query"] = "type = Issue"
			tc.want["project"] = "OWNER/REPO"
			assert.Equal(t, tc.want, sent(t, rec))
		})
	}
}

func TestFlagsOverrideTheBlockAndKeepItsOtherOptions(t *testing.T) {
	blocks := map[string]string{
		"yaml":         "query: type = Issue\nfields: title\nsort: created asc\nlimit: 50\nproject: gitlab-org/cli",
		"front matter": "---\nfields: title\nsort: created asc\nlimit: 50\nproject: gitlab-org/cli\n---\ntype = Issue",
	}
	for name, block := range blocks {
		t.Run(name, func(t *testing.T) {
			client, rec := newClient(t, stubResponse{body: lastPage})

			_, err := setupCmd(t, client, false, cmdtest.WithStdin(block))(`- --fields title,author --limit 5`)
			require.NoError(t, err)

			assert.Equal(t, map[string]any{
				"query":   "type = Issue",
				"fields":  "title,author",
				"sort":    "created asc",
				"limit":   5,
				"project": "gitlab-org/cli",
			}, sent(t, rec))
		})
	}
}

func TestDimensionsOrMetricsSelectAnalyticsMode(t *testing.T) {
	for _, flag := range []string{"--dimensions ref", "--metrics totalCount"} {
		t.Run(flag, func(t *testing.T) {
			client, rec := newClient(t, stubResponse{body: lastPage})

			_, err := setupCmd(t, client, false)(`'type = Pipeline' ` + flag)
			require.NoError(t, err)

			assert.Equal(t, "analytics", sent(t, rec)["mode"])
		})
	}
}

func TestAnalyticsModeIsNotForcedOverAnExplicitMode(t *testing.T) {
	tests := map[string]struct {
		stdin string
		args  string
		want  string
	}{
		"mode flag":     {args: `'type = Pipeline' --mode standard --dimensions ref`, want: "standard"},
		"mode in block": {stdin: "query: type = Pipeline\nmode: standard", args: `- --dimensions ref`, want: "standard"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			client, rec := newClient(t, stubResponse{body: lastPage})

			_, err := setupCmd(t, client, false, cmdtest.WithStdin(tc.stdin))(tc.args)
			require.NoError(t, err)

			block := sent(t, rec)
			assert.Equal(t, tc.want, block["mode"])
			assert.Equal(t, "ref", block["dimensions"])
		})
	}
}

func TestLimitOutOfRangeIsRejectedBeforeAnyRequest(t *testing.T) {
	for _, limit := range []string{"0", "101"} {
		t.Run(limit, func(t *testing.T) {
			client, rec := newClient(t)

			_, err := setupCmd(t, client, false)(`'type = Issue' --limit ` + limit)

			var flagErr cmdutils.FlagError
			require.ErrorAs(t, err, &flagErr)
			require.EqualError(t, err, "invalid --limit "+limit+": use a number from 1 to 100")
			assert.Empty(t, rec.all())
		})
	}
}

func TestLimitIsCheckedBeforeTheBlock(t *testing.T) {
	client, rec := newClient(t)

	_, err := setupCmd(t, client, false, cmdtest.WithStdin("---\n[not yaml\n---\ntype = Issue"))(`- --limit 0`)

	require.EqualError(t, err, "invalid --limit 0: use a number from 1 to 100")
	assert.Empty(t, rec.all())
}

func TestInvalidModeIsRejected(t *testing.T) {
	client, rec := newClient(t)

	_, err := setupCmd(t, client, false)(`'type = Issue' --mode chart`)

	require.ErrorContains(t, err, "chart")
	assert.Empty(t, rec.all())
}
