//go:build !integration

package gaig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestProjectForRemote(t *testing.T) {
	t.Parallel()

	cfg := config.NewFromString("hosts:\n  gitlab.example.com:\n    token: x\n")
	hosts := []string{"gitlab.example.com"}

	for _, remote := range []string{
		"git@gitlab.example.com:group/sub/project.git",
		"https://gitlab.example.com/group/sub/project.git",
		"ssh://git@gitlab.example.com:2222/group/sub/project.git",
	} {
		host, path, err := ProjectForRemote(remote, hosts, cfg)
		require.NoError(t, err, remote)
		assert.Equal(t, "gitlab.example.com", host, remote)
		assert.Equal(t, "group/sub/project", path, remote)
	}

	_, _, err := ProjectForRemote("git@github.com:someone/repo.git", hosts, cfg)
	require.ErrorIs(t, err, ErrNotGitLab)

	_, _, err = ProjectForRemote("", hosts, cfg)
	require.Error(t, err)
}

func TestTopLevel(t *testing.T) {
	t.Parallel()

	executor := cmdtest.NewMockExecutor(gomock.NewController(t))
	executor.EXPECT().
		ExecWithIO(gomock.Any(), "git", []string{"-C", "/work/project/internal", "rev-parse", "--show-toplevel"}, nil, nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, _, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			_, err := io.WriteString(stdout, "/work/project\n")
			return err
		})
	executor.EXPECT().
		ExecWithIO(gomock.Any(), "git", []string{"-C", "/tmp", "rev-parse", "--show-toplevel"}, nil, nil, gomock.Any(), gomock.Any()).
		Return(errors.New("exit status 128"))

	top, err := TopLevel(t.Context(), executor, "/work/project/internal")
	require.NoError(t, err)
	assert.Equal(t, "/work/project", top)

	_, err = TopLevel(t.Context(), executor, "/tmp")
	require.ErrorContains(t, err, "could not find the repository of /tmp")
}

// TestBaseProjectForDir_ResolvesAsTheFactory checks, with git, that the
// project of a folder is the one the factory's BaseRepo gives the sync for
// the working directory.
func TestBaseProjectForDir_ResolvesAsTheFactory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	tests := []struct {
		name     string
		remotes  [][2]string
		config   [][2]string
		wantHost string
		wantPath string
	}{
		{
			name:     "a fork, whose upstream glab prefers to its origin",
			remotes:  [][2]string{{"origin", "git@gitlab.example.com:jean/cli.git"}, {"upstream", "git@gitlab.example.com:gitlab-org/cli.git"}},
			wantHost: "gitlab.example.com",
			wantPath: "gitlab-org/cli",
		},
		{
			name:     "a remote chosen with glab repo set-default",
			remotes:  [][2]string{{"origin", "git@gitlab.example.com:jean/cli.git"}, {"upstream", "git@gitlab.example.com:gitlab-org/cli.git"}},
			config:   [][2]string{{"remote.origin.glab-resolved-base", "base"}},
			wantHost: "gitlab.example.com",
			wantPath: "jean/cli",
		},
		{
			name:     "an SSH host alias",
			remotes:  [][2]string{{"origin", "git@work-gitlab:group/project.git"}},
			wantHost: "gitlab.example.com",
			wantPath: "group/project",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("XDG_CONFIG_HOME", home)
			isolateHostEnv(t)
			require.NoError(t, os.MkdirAll(filepath.Join(home, ".ssh"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Host work-gitlab\n  HostName gitlab.example.com\n"), 0o600))
			dir := t.TempDir()
			gitIn := func(args ...string) {
				t.Helper()
				out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
				require.NoError(t, err, string(out))
			}
			gitIn("init", "-q")
			for _, r := range tt.remotes {
				gitIn("remote", "add", r[0], r[1])
			}
			for _, c := range tt.config {
				gitIn("config", c[0], c[1])
			}
			cfg := config.NewFromString("hosts:\n  gitlab.example.com:\n    token: x\n")
			t.Chdir(dir)
			ios, _, _, _ := cmdtest.TestIOStreams()
			factory := cmdutils.NewFactory(ios, true, cfg, api.BuildInfo{})

			host, path, err := BaseProjectForDir(t.Context(), factory.Executor(), cfg, dir)
			require.NoError(t, err)
			base, err := factory.BaseRepo()
			require.NoError(t, err)

			assert.Equal(t, tt.wantHost, host)
			assert.Equal(t, tt.wantPath, path)
			assert.Equal(t, base.RepoHost(), host, "the hook and the sync agree on the host")
			assert.Equal(t, base.FullName(), path, "the hook and the sync agree on the project")
		})
	}
}

func TestBaseProjectForDir_LeavesALegacyResolutionUnchanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", home)
	isolateHostEnv(t)
	dir := t.TempDir()
	gitIn := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	gitIn("init", "-q")
	gitIn("remote", "add", "origin", "git@gitlab.example.com:owner/repo.git")
	gitIn("config", "remote.origin.glab-resolved", "owner/other")
	// Outside dir, so that the factory, which rewrites a legacy resolution in
	// the working directory, cannot touch it.
	t.Chdir(home)
	cfg := config.NewFromString("hosts:\n  gitlab.example.com:\n    token: x\n")
	ios, _, _, _ := cmdtest.TestIOStreams()
	executor := cmdutils.NewFactory(ios, false, cfg, api.BuildInfo{}).Executor()

	host, path, err := BaseProjectForDir(t.Context(), executor, cfg, dir)

	require.NoError(t, err)
	assert.Equal(t, "gitlab.example.com", host)
	assert.Equal(t, "owner/other", path)
	assert.Equal(t, "remote.origin.glab-resolved owner/other\n", gitIn("config", "--get-regexp", `^remote\.origin\.glab-resolved`),
		"the legacy resolution is not rewritten")
}

func TestBaseProjectForDir_WithoutAProject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		answer  func(args []string, stdout io.Writer) error
		wantErr error
	}{
		{
			name:    "outside a Git repository",
			answer:  func([]string, io.Writer) error { return exitStatus(128) },
			wantErr: ErrNoRemote,
		},
		{
			name:    "without remotes",
			answer:  func(args []string, _ io.Writer) error { return configWithoutMatch(args) },
			wantErr: ErrNoRemote,
		},
		{
			name: "with remotes on hosts glab does not know",
			answer: func(args []string, stdout io.Writer) error {
				if args[2] == "remote" {
					_, err := io.WriteString(stdout, "origin\tgit@github.com:someone/repo.git (fetch)\norigin\tgit@github.com:someone/repo.git (push)\n")
					return err
				}
				return configWithoutMatch(args)
			},
			wantErr: ErrNotGitLab,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.NewFromString("hosts:\n  gitlab.example.com:\n    token: x\n")
			executor := cmdtest.NewMockExecutor(gomock.NewController(t))
			executor.EXPECT().
				ExecWithIO(gomock.Any(), "git", gomock.Any(), nil, nil, gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, _ string, args, _ []string, _ io.Reader, stdout, _ io.Writer) error {
					return tt.answer(args, stdout)
				}).
				AnyTimes()

			_, _, err := BaseProjectForDir(t.Context(), executor, cfg, "/work/repo")

			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func configWithoutMatch(args []string) error {
	if args[2] == "config" {
		return exitStatus(1)
	}
	return nil
}

// gitWithRemotes answers git remote -v with remotes, and the query for remote
// resolutions with resolution.
func gitWithRemotes(t *testing.T, remotes, resolution string) cmdutils.Executor {
	t.Helper()
	executor := cmdtest.NewMockExecutor(gomock.NewController(t))
	executor.EXPECT().
		ExecWithIO(gomock.Any(), "git", gomock.Any(), nil, nil, gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, args, _ []string, _ io.Reader, stdout, _ io.Writer) error {
			out := remotes
			if args[2] == "config" {
				if resolution == "" {
					return exitStatus(1)
				}
				out = resolution
			}
			_, err := io.WriteString(stdout, out)
			return err
		}).
		AnyTimes()
	return executor
}

func TestBaseProjectForDir_Resolves(t *testing.T) {
	isolateHostEnv(t)
	tests := []struct {
		name     string
		cfg      config.Config
		remotes  string
		wantHost string
		wantPath string
	}{
		{
			name:     "lines that end in CRLF",
			cfg:      config.NewFromString("hosts:\n  gitlab.example.com:\n    token: x\n"),
			remotes:  "origin\tgit@gitlab.example.com:group/project.git (fetch)\r\norigin\tgit@gitlab.example.com:group/project.git (push)\r\n",
			wantHost: "gitlab.example.com",
			wantPath: "group/project",
		},
		{
			name:     "a gitlab.com remote without configured hosts, as with only a token in the environment",
			cfg:      config.NewBlankConfig(),
			remotes:  "origin\tgit@gitlab.com:group/project.git (fetch)\norigin\tgit@gitlab.com:group/project.git (push)\n",
			wantHost: "gitlab.com",
			wantPath: "group/project",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, path, err := BaseProjectForDir(t.Context(), gitWithRemotes(t, tt.remotes, ""), tt.cfg, "/work/repo")

			require.NoError(t, err)
			assert.Equal(t, tt.wantHost, host)
			assert.Equal(t, tt.wantPath, path)
		})
	}
}

func TestBaseProjectForDir_ReportsWhatItCannotResolve(t *testing.T) {
	isolateHostEnv(t)
	cfg := config.NewFromString("hosts:\n  gitlab.example.com:\n    token: x\n")
	remotes := "origin\tgit@gitlab.example.com:group/project.git (fetch)\norigin\tgit@gitlab.example.com:group/project.git (push)\n"

	t.Run("a malformed remote resolution", func(t *testing.T) {
		_, _, err := BaseProjectForDir(t.Context(), gitWithRemotes(t, remotes, "remote.origin.glab-resolved-base base:project\n"), cfg, "/work/repo")

		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNotGitLab)
		assert.NotErrorIs(t, err, ErrNoRemote)
	})

	t.Run("GITLAB_HOST names a host no remote is on", func(t *testing.T) {
		t.Setenv("GITLAB_HOST", "gitlab.other.example")
		_, _, err := BaseProjectForDir(t.Context(), gitWithRemotes(t, remotes, ""), cfg, "/work/repo")

		require.ErrorContains(t, err, "GITLAB_HOST")
		require.ErrorIs(t, err, cmdutils.ErrNoHostOverrideRemote)
		require.NotErrorIs(t, err, ErrNotGitLab)
		assert.NotErrorIs(t, err, ErrNoRemote)
	})
}

func isolateHostEnv(t *testing.T) {
	t.Helper()
	for _, key := range config.EnvKeyEquivalence("host") {
		t.Setenv(key, "")
	}
}

// exitStatus stands in for the *exec.ExitError of a git that exits non-zero.
type exitStatus int

func (s exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(s)) }

func (s exitStatus) ExitCode() int { return int(s) }
