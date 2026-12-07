//go:build !integration

package policysnapshot

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

const snapshotPath = "/api/v4/projects/group%2Fsub%2Fproject/security/policy_store/ai_tool_call_snapshot"

func newSnapshotClient(t *testing.T, handler http.HandlerFunc) *gitlab.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := gitlab.NewClient("token", gitlab.WithBaseURL(server.URL+"/api/v4"), gitlab.WithCustomRetryMax(0))
	require.NoError(t, err)
	return client
}

func serve(t *testing.T, status int, body string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, snapshotPath, r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func TestFetch_ReturnsTheSnapshot(t *testing.T) {
	t.Parallel()
	client := newSnapshotClient(t, serve(t, http.StatusOK, encodedSnapshot))

	snapshot, err := Fetch(t.Context(), client, "group/sub/project")

	require.NoError(t, err)
	assert.Equal(t, "group/project", snapshot.Project.FullPath)
	require.Len(t, snapshot.Policies, 1)
	assert.Equal(t, "No publishing", snapshot.Policies[0].Name)
}

func TestFetch_ReturnsASnapshotWithoutPolicies(t *testing.T) {
	t.Parallel()
	body := `{"schema_version":2,"generated_at":"2026-11-11T05:01:06Z","project":{"id":2,"full_path":"group/project"},"policies":[],"skipped_rules":[]}`
	client := newSnapshotClient(t, serve(t, http.StatusOK, body))

	snapshot, err := Fetch(t.Context(), client, "group/sub/project")

	require.NoError(t, err)
	assert.Empty(t, snapshot.Policies)
	assert.Empty(t, snapshot.SkippedRules)
}

func TestFetch_ReturnsErrNoSnapshotOnNotFound(t *testing.T) {
	t.Parallel()
	client := newSnapshotClient(t, serve(t, http.StatusNotFound, `{"message":"404 Not Found"}`))

	snapshot, err := Fetch(t.Context(), client, "group/sub/project")

	require.ErrorIs(t, err, ErrNoSnapshot)
	assert.Nil(t, snapshot)
}

func TestFetch_Fails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{name: "forbidden", status: http.StatusForbidden, body: `{"message":"403 Forbidden"}`, wantErr: "403"},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{"message":"401 Unauthorized"}`, wantErr: "401"},
		{name: "server error", status: http.StatusInternalServerError, body: `{"message":"500 Internal Server Error"}`, wantErr: "500"},
		{name: "another schema version", status: http.StatusOK, body: `{"schema_version":3}`, wantErr: "unsupported schema version 3"},
		{name: "invalid JSON", status: http.StatusOK, body: `{"schema_version":`, wantErr: "could not parse the policy snapshot"},
		{name: "no policies key", status: http.StatusOK, body: `{"schema_version":2,"project":{"id":2,"full_path":"group/project"}}`, wantErr: errIncomplete.Error()},
		{name: "null policies", status: http.StatusOK, body: `{"schema_version":2,"project":{"id":2,"full_path":"group/project"},"policies":null}`, wantErr: errIncomplete.Error()},
		{name: "no project", status: http.StatusOK, body: `{"schema_version":2,"policies":[]}`, wantErr: errIncomplete.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := newSnapshotClient(t, serve(t, tt.status, tt.body))

			snapshot, err := Fetch(t.Context(), client, "group/sub/project")

			require.ErrorContains(t, err, tt.wantErr)
			require.NotErrorIs(t, err, ErrNoSnapshot)
			assert.Nil(t, snapshot)
		})
	}
}

func TestFetch_FailsWithACancelledContext(t *testing.T) {
	t.Parallel()
	client := newSnapshotClient(t, serve(t, http.StatusOK, encodedSnapshot))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	snapshot, err := Fetch(ctx, client, "group/sub/project")

	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrNoSnapshot)
	assert.Nil(t, snapshot)
}

func TestFetch_AcceptsASnapshotOfExactlyTheCap(t *testing.T) {
	t.Parallel()
	prefix := `{"schema_version":2,"project":{"id":2,"full_path":"group/project"},"policies":[],"generated_at":"`
	suffix := `"}`
	body := prefix + strings.Repeat("a", maxSnapshotSize-len(prefix)-len(suffix)) + suffix
	require.Len(t, body, maxSnapshotSize)
	client := newSnapshotClient(t, serve(t, http.StatusOK, body))

	snapshot, err := Fetch(t.Context(), client, "group/sub/project")

	require.NoError(t, err)
	assert.Equal(t, SchemaVersion, snapshot.SchemaVersion)
}

func TestFetch_StopsReadingAnEndlessBody(t *testing.T) {
	t.Parallel()
	client := newSnapshotClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		chunk := []byte(strings.Repeat("a", 64<<10))
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	start := time.Now()

	snapshot, err := Fetch(ctx, client, "group/sub/project")

	require.ErrorIs(t, err, errTooLarge)
	require.NotErrorIs(t, err, ErrNoSnapshot)
	assert.Nil(t, snapshot)
	assert.Less(t, time.Since(start), 10*time.Second, "Fetch stops once the body passes the cap")
}
