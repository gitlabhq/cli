//go:build !integration

package fetch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/gaig"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/policysnapshot"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

const (
	testHost     = "gitlab.example.com"
	snapshotPath = "/api/v4/projects/my-group%2Fmy-project/security/policy_store/ai_tool_call_snapshot"
	savedJSON    = `{"schema_version":2,"generated_at":"2026-01-01T00:00:00Z","project":{"id":1,"full_path":"my-group/my-project"},"policies":[{"id":9,"name":"Saved","mode":"enforce","action":"block","rules":[]}],"skipped_rules":[]}`
	blockJSON    = `{"schema_version":2,"generated_at":"2026-12-07T00:00:00Z","project":{"id":1,"full_path":"my-group/my-project"},"policies":[{"id":1,"version":1,"name":"No pipeline deletes","mode":"enforce","action":"block","rules":[{"rule_index":0,"target":"command","blocked_patterns":["^glab ci delete"]}]}],"skipped_rules":[{"policy_id":1,"rule_index":1,"type":"rego"}]}`
	emptyJSON    = `{"schema_version":2,"generated_at":"2026-12-07T00:00:00Z","project":{"id":1,"full_path":"my-group/my-project"},"policies":[],"skipped_rules":[]}`
)

type fetchEnv struct {
	// projectDir is the Claude Code session's folder, if any.
	projectDir string
	args       string
	remote     string
	hosts      string
	status     int
	body       string
	requests   atomic.Int32
}

func newFetchEnv() *fetchEnv {
	return &fetchEnv{
		remote: "git@" + testHost + ":my-group/my-project.git",
		hosts:  "hosts:\n  " + testHost + ":\n    token: test-token\n",
		status: http.StatusOK,
	}
}

// run runs the command in a new folder, after saving saved as the project's
// snapshot unless it is empty. It returns standard output, standard error,
// the snapshot saved afterwards, and the error of the command.
func (e *fetchEnv) run(t *testing.T, saved string) (string, string, string, error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.requests.Add(1)
		assert.Equal(t, snapshotPath, r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(e.status)
		_, _ = io.WriteString(w, e.body)
	}))
	t.Cleanup(server.Close)
	lab, err := gitlab.NewClient("test-token", gitlab.WithBaseURL(server.URL+"/api/v4"), gitlab.WithCustomRetryMax(0))
	require.NoError(t, err)

	path, err := policysnapshot.PathFor(gaig.StateDir(), testHost, "my-group/my-project")
	require.NoError(t, err)
	// TestMain points the state folder at a temporary one, which this deletes.
	require.True(t, strings.HasPrefix(filepath.Base(filepath.Dir(config.ConfigDir())), "glab-test-config-"), config.ConfigDir())
	require.NoError(t, os.RemoveAll(policysnapshot.Dir(gaig.StateDir())))
	if saved != "" {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(saved), 0o600))
	}

	t.Chdir(t.TempDir())
	if e.projectDir != "" {
		t.Setenv(claudehooks.ProjectDirEnv, e.projectDir)
	}
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	mExec.EXPECT().
		ExecWithIO(gomock.Any(), "git", gomock.Any(), nil, nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, args, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			dir := e.projectDir
			if dir == "" {
				var err error
				dir, err = os.Getwd()
				require.NoError(t, err)
			}
			assert.Equal(t, dir, args[1])
			// The lookup asks git for the remotes, and for the remote that
			// glab repo set-default chose, which these tests never set.
			if args[2] != "remote" {
				return exitError{}
			}
			if e.remote == "" {
				return nil
			}
			_, err := io.WriteString(stdout, "origin\t"+e.remote+" (fetch)\norigin\t"+e.remote+" (push)\n")
			return err
		}).
		AnyTimes()

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false,
		cmdtest.WithConfig(config.NewFromString(e.hosts)),
		cmdtest.WithExecutor(mExec),
		cmdtest.WithApiClient(cmdtest.NewTestApiClient(t, nil, "test-token", testHost, api.WithGitLabClient(lab))),
	)
	out, err := exec(e.args)
	encoded, readErr := os.ReadFile(path)
	if !errors.Is(readErr, os.ErrNotExist) {
		require.NoError(t, readErr)
	}
	return out.String(), out.Stderr(), string(encoded), err
}

// exitError is how the executor reports a git that exits 1, as git config
// does for a key that is not set.
type exitError struct{}

func (exitError) Error() string { return "exit status 1" }
func (exitError) ExitCode() int { return 1 }

func TestFetch_SavesTheSnapshot(t *testing.T) {
	e := newFetchEnv()
	e.body = blockJSON

	stdout, stderr, after, err := e.run(t, savedJSON)

	require.NoError(t, err)
	assert.Contains(t, stdout, "Saved the policy snapshot of my-group/my-project: 1 policy.")
	assert.Equal(t, `! not enforcing policy 1 ("No pipeline deletes") rule 2: glab cannot check rego rules on your computer`+"\n", stderr)
	saved, err := policysnapshot.Parse([]byte(after))
	require.NoError(t, err)
	require.Len(t, saved.Policies, 1)
	assert.Equal(t, "No pipeline deletes", saved.Policies[0].Name)
}

func TestFetch_RepliesAsAHook(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantStdout string
	}{
		{
			name:       "rules the hook will not enforce",
			body:       `{"schema_version":2,"generated_at":"2026-12-07T00:00:00Z","project":{"id":1,"full_path":"my-group/my-project"},"policies":[{"id":1,"name":"Bad","mode":"enforce","action":"block","rules":[{"rule_index":0,"target":"command","blocked_patterns":["("]}]}],"skipped_rules":[{"policy_id":1,"rule_index":1,"type":"rego"}]}`,
			wantStdout: `{"systemMessage":"glab: not enforcing policy 1 (\"Bad\") rule 2: glab cannot check rego rules on your computer\nglab: not enforcing policy 1 (\"Bad\") rule 1: error parsing regexp: missing closing ): ` + "`(`" + `"}` + "\n",
		},
		{
			name: "every rule enforced",
			body: `{"schema_version":2,"generated_at":"2026-12-07T00:00:00Z","project":{"id":1,"full_path":"my-group/my-project"},"policies":[{"id":1,"name":"No pipeline deletes","mode":"enforce","action":"block","rules":[{"rule_index":0,"target":"command","blocked_patterns":["^glab ci delete"]}]}],"skipped_rules":[]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newFetchEnv()
			e.args = "--hook"
			e.body = tc.body

			stdout, stderr, _, err := e.run(t, "")

			require.NoError(t, err)
			assert.Equal(t, tc.wantStdout, stdout, "Claude Code adds any other output to the session's context")
			assert.Contains(t, stderr, "Saved the policy snapshot of my-group/my-project")
		})
	}
}

func TestFetch_PrintsNothingAsAHookWithoutWarnings(t *testing.T) {
	tests := []struct {
		name       string
		arrange    func(e *fetchEnv)
		wantStderr string
	}{
		{name: "no GitLab project", arrange: func(e *fetchEnv) { e.remote = "" }, wantStderr: "No GitLab project for "},
		{
			name: "GitLab serves no snapshot",
			arrange: func(e *fetchEnv) {
				e.status, e.body = http.StatusNotFound, `{"message":"404 Not Found"}`
			},
			wantStderr: "Kept the saved policy snapshot of my-group/my-project",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newFetchEnv()
			e.args = "--hook"
			tc.arrange(e)

			stdout, stderr, _, err := e.run(t, "")

			require.NoError(t, err)
			assert.Empty(t, stdout, "Claude Code adds any output to the session's context")
			assert.Contains(t, stderr, tc.wantStderr)
		})
	}
}

func TestFetch_UsesTheSessionFolder(t *testing.T) {
	e := newFetchEnv()
	e.projectDir = t.TempDir()
	e.body = blockJSON

	stdout, _, _, err := e.run(t, "")

	require.NoError(t, err)
	assert.Contains(t, stdout, "Saved the policy snapshot of my-group/my-project: 1 policy.")
}

func TestFetch_DoesNothingWhenTheSessionFolderHasNoProject(t *testing.T) {
	e := newFetchEnv()
	e.projectDir = t.TempDir()
	e.remote = ""

	stdout, _, after, err := e.run(t, "")

	require.NoError(t, err)
	assert.Contains(t, stdout, "No GitLab project for "+e.projectDir)
	assert.Empty(t, after)
	assert.Zero(t, e.requests.Load())
}

func TestFetch_EmptySnapshotReplacesTheSavedOne(t *testing.T) {
	e := newFetchEnv()
	e.body = emptyJSON

	stdout, stderr, after, err := e.run(t, savedJSON)

	require.NoError(t, err)
	assert.Contains(t, stdout, "Saved the policy snapshot of my-group/my-project: 0 policies.")
	assert.Empty(t, stderr)
	saved, err := policysnapshot.Parse([]byte(after))
	require.NoError(t, err)
	assert.Empty(t, saved.Policies, "deleting the last policy must stop enforcement")
}

func TestFetch_ReportsRulesGlabCannotCompile(t *testing.T) {
	e := newFetchEnv()
	e.body = `{"schema_version":2,"generated_at":"2026-12-07T00:00:00Z","project":{"id":1,"full_path":"my-group/my-project"},"policies":[{"id":1,"name":"Bad","mode":"enforce","action":"block","rules":[{"rule_index":0,"target":"command","blocked_patterns":["(\u001b[31m\nx"]}]}],"skipped_rules":[]}`

	_, stderr, _, err := e.run(t, "")

	require.NoError(t, err)
	assert.Contains(t, stderr, `! not enforcing policy 1 ("Bad") rule 1:`)
	assert.NotContains(t, stderr, "\x1b", "a pattern's terminal control codes are not printed")
	assert.Equal(t, 1, strings.Count(stderr, "\n"), "each rule fits on one line")
}

func TestFetch_TellsTheUserAsAHookThatTheRefreshFailed(t *testing.T) {
	e := newFetchEnv()
	e.args = "--hook"
	e.status, e.body = http.StatusUnauthorized, `{"message":"401 Unauthorized"}`

	stdout, stderr, after, err := e.run(t, savedJSON)

	require.NoError(t, err, "Claude Code shows a hook's error only in its debug output")
	assert.JSONEq(t, `{"systemMessage":"glab: could not refresh the AI tool-call policies, so any saved ones are still enforced. Run 'glab minder policy fetch' for details."}`, stdout)
	assert.Equal(t, 1, strings.Count(stdout, "\n"), "the reply is one line of JSON")
	assert.Contains(t, stderr, "401")
	assert.Contains(t, stderr, "kept the saved policy snapshot of my-group/my-project, if any")
	assert.JSONEq(t, savedJSON, after)
}

func TestFetch_KeepsTheSavedSnapshot(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantErr    string
		wantStdout string
	}{
		{
			name:       "GitLab serves no snapshot",
			status:     http.StatusNotFound,
			body:       `{"message":"404 Not Found"}`,
			wantStdout: "Kept the saved policy snapshot of my-group/my-project, if any: GitLab serves no policy snapshot for this project.",
		},
		{
			name:    "no policies key",
			status:  http.StatusOK,
			body:    `{"schema_version":2,"project":{"id":1,"full_path":"my-group/my-project"}}`,
			wantErr: "no policies list",
		},
		{
			name:    "unauthorized",
			status:  http.StatusUnauthorized,
			body:    `{"message":"401 Unauthorized"}`,
			wantErr: "kept the saved policy snapshot of my-group/my-project, if any",
		},
		{
			name:    "forbidden",
			status:  http.StatusForbidden,
			body:    `{"message":"403 Forbidden"}`,
			wantErr: "kept the saved policy snapshot of my-group/my-project, if any",
		},
		{
			name:    "server error",
			status:  http.StatusInternalServerError,
			body:    `{"message":"500 Internal Server Error"}`,
			wantErr: "kept the saved policy snapshot of my-group/my-project, if any",
		},
		{
			name:    "another schema version",
			status:  http.StatusOK,
			body:    `{"schema_version":3,"project":{"full_path":"my-group/my-project"},"policies":[]}`,
			wantErr: "unsupported schema version",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newFetchEnv()
			e.status, e.body = tc.status, tc.body

			stdout, _, after, err := e.run(t, savedJSON)

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Contains(t, stdout, tc.wantStdout)
			assert.JSONEq(t, savedJSON, after)
		})
	}
}

func TestFetch_NothingToFetch(t *testing.T) {
	tests := []struct {
		name    string
		arrange func(e *fetchEnv)
	}{
		{name: "no remote", arrange: func(e *fetchEnv) { e.remote = "" }},
		{name: "host glab is not logged in to", arrange: func(e *fetchEnv) { e.remote = "git@gitlab.other.com:my-group/my-project.git" }},
		{name: "a local path", arrange: func(e *fetchEnv) { e.remote = "/srv/git/project.git" }},
		{name: "GitLab.com without a login", arrange: func(e *fetchEnv) { e.remote = "git@gitlab.com:my-group/my-project.git" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newFetchEnv()
			tc.arrange(e)

			stdout, stderr, after, err := e.run(t, "")

			require.NoError(t, err)
			assert.Contains(t, stdout, "No GitLab project for ")
			assert.Empty(t, stderr)
			assert.Empty(t, after)
			assert.Zero(t, e.requests.Load())
		})
	}
}
