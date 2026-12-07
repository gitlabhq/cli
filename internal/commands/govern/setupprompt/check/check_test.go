//go:build !integration

package check

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/setupoffer"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

const (
	testHost      = "gitlab.example.com"
	testRepo      = "/work/project"
	governanceOn  = `{"id":1,"ai_governance_enabled":true}`
	governanceOff = `{"id":1,"ai_governance_enabled":false}`
)

// checkEnv runs glab minder setup-prompt-check for testRepo, whose origin
// remote is remote, against a GitLab that answers requests for group/project
// with status and body.
type checkEnv struct {
	remote   string
	gitErr   error
	hosts    string
	status   int
	body     string
	baseURL  string
	requests atomic.Int32
}

func newCheckEnv() *checkEnv {
	return &checkEnv{
		remote: "git@" + testHost + ":group/project.git",
		hosts:  "hosts:\n  " + testHost + ":\n    token: test-token\n",
		status: http.StatusOK,
		body:   governanceOn,
	}
}

func (c *checkEnv) run(t *testing.T) (string, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.requests.Add(1)
		assert.Equal(t, "/api/v4/projects/group%2Fproject", r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(c.status)
		_, _ = io.WriteString(w, c.body)
	}))
	t.Cleanup(server.Close)
	baseURL := c.baseURL
	if baseURL == "" {
		baseURL = server.URL
	}
	lab, err := gitlab.NewClient("test-token", gitlab.WithBaseURL(baseURL+"/api/v4"))
	require.NoError(t, err)

	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	mExec.EXPECT().
		ExecWithIO(gomock.Any(), "git", gomock.Any(), nil, nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, args, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			if c.gitErr != nil {
				return c.gitErr
			}
			if args[2] == "config" || c.remote == "" {
				return exitStatus(1)
			}
			_, err := io.WriteString(stdout, "origin\t"+c.remote+" (fetch)\norigin\t"+c.remote+" (push)\n")
			return err
		}).
		AnyTimes()

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false,
		cmdtest.WithConfig(config.NewFromString(c.hosts)),
		cmdtest.WithExecutor(mExec),
		cmdtest.WithApiClient(cmdtest.NewTestApiClient(t, nil, "test-token", testHost, api.WithGitLabClient(lab))),
	)
	out, err := exec(testRepo)
	require.NoError(t, err)
	return out.String(), out.Stderr()
}

func TestCheck_SavesTheAnswer(t *testing.T) {
	tests := []struct {
		name         string
		arrange      func(c *checkEnv)
		want         setupoffer.RepoState
		wantRequests int32
	}{
		{
			name:         "AI Governance on",
			want:         setupoffer.RepoState{Governed: true, Project: "group/project"},
			wantRequests: 1,
		},
		{
			name:         "AI Governance off",
			arrange:      func(c *checkEnv) { c.body = governanceOff },
			want:         setupoffer.RepoState{Project: "group/project"},
			wantRequests: 1,
		},
		{
			name:         "setting not returned",
			arrange:      func(c *checkEnv) { c.body = `{"id":1}` },
			want:         setupoffer.RepoState{Project: "group/project"},
			wantRequests: 1,
		},
		{
			name:         "project not found",
			arrange:      func(c *checkEnv) { c.status, c.body = http.StatusNotFound, `{}` },
			want:         setupoffer.RepoState{Project: "group/project"},
			wantRequests: 1,
		},
		{
			name:         "server error",
			arrange:      func(c *checkEnv) { c.status, c.body = http.StatusInternalServerError, `{}` },
			want:         setupoffer.RepoState{Project: "group/project", Unanswered: true},
			wantRequests: 1,
		},
		{
			name:    "GitLab unreachable",
			arrange: func(c *checkEnv) { c.baseURL = "http://127.0.0.1:1" },
			want:    setupoffer.RepoState{Project: "group/project", Unanswered: true},
		},
		{
			name:    "no origin remote",
			arrange: func(c *checkEnv) { c.remote = "" },
			want:    setupoffer.RepoState{Unanswered: true},
		},
		{
			name:    "git fails",
			arrange: func(c *checkEnv) { c.gitErr = errors.New("fatal: detected dubious ownership in repository") },
			want:    setupoffer.RepoState{Unanswered: true},
		},
		{
			name: "a gitlab.com clone without credentials",
			arrange: func(c *checkEnv) {
				c.remote = "git@gitlab.com:group/project.git"
				c.hosts = ""
			},
			want: setupoffer.RepoState{Unanswered: true},
		},
		{
			name:    "a host glab is not logged in to",
			arrange: func(c *checkEnv) { c.hosts = "hosts:\n  gitlab.com:\n    token: test-token\n" },
			want:    setupoffer.RepoState{Unanswered: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GLAB_CONFIG_DIR", filepath.Join(t.TempDir(), "glab"))
			t.Setenv("GITLAB_TOKEN", "")
			c := newCheckEnv()
			if tt.arrange != nil {
				tt.arrange(c)
			}
			before := time.Now()

			stdout, stderr := c.run(t)

			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Equal(t, tt.wantRequests, c.requests.Load())
			got := setupoffer.ReadCache()[testRepo]
			assert.WithinRange(t, got.CheckedAt, before, time.Now())
			got.CheckedAt = time.Time{}
			assert.Equal(t, tt.want, got)
		})
	}
}

// Git gets the timeout of the whole check, and a check it cuts short is
// tried again within the hour.
func TestCheck_TimeoutWhileGitRuns(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(t.TempDir(), "glab"))
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	mExec.EXPECT().
		ExecWithIO(gomock.Any(), "git", gomock.Any(), nil, nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, _ string, _, _ []string, _ io.Reader, _, _ io.Writer) error {
			<-ctx.Done()
			return ctx.Err()
		}).
		AnyTimes()
	opts := &options{
		executor: mExec,
		config: func() config.Config {
			return config.NewFromString("hosts:\n  " + testHost + ":\n    token: test-token\n")
		},
		apiClient: func(string) (*api.Client, error) { return nil, errors.New("no request is expected") },
		dir:       testRepo,
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.NoError(t, opts.run(ctx))

	got := setupoffer.ReadCache()[testRepo]
	assert.True(t, got.Unanswered)
	assert.False(t, got.Governed)
}

// The glab that started the check recorded it as pending, and may have told
// an agent about the repository before.
func TestCheck_KeepsWhatGlabRecordedBefore(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", filepath.Join(t.TempDir(), "glab"))
	now := time.Now()
	told := now.Add(-time.Hour)
	other := setupoffer.RepoState{CheckedAt: now, Governed: true, Project: "group/other"}
	require.NoError(t, setupoffer.Cache{
		testRepo:      setupoffer.RepoState{AgentToldAt: told}.Pending(now),
		"/work/other": other,
	}.Write(now))

	newCheckEnv().run(t)

	c := setupoffer.ReadCache()
	assert.WithinDuration(t, told, c[testRepo].AgentToldAt, 0)
	assert.True(t, c[testRepo].Governed)
	assert.False(t, c[testRepo].Unanswered)
	assert.Equal(t, other.Project, c["/work/other"].Project)
}

// exitStatus stands in for the *exec.ExitError of a git that exits non-zero.
type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(s)) }

func (s exitStatus) ExitCode() int { return int(s) }
