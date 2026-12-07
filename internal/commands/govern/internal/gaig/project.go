package gaig

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
)

var (
	// ErrNotGitLab is returned for a remote whose host glab is not logged in to.
	ErrNotGitLab = errors.New("repository is not on a GitLab host glab is logged in to")
	// ErrNoRemote is returned for a folder without a Git remote, such as one
	// outside a Git repository.
	ErrNoRemote = errors.New("repository has no Git remote")
	// ErrNoCredentials is returned for a repository on a host glab has no
	// credentials for.
	ErrNoCredentials = errors.New("glab has no credentials for the repository's GitLab host")
)

// ProjectForRemote returns the GitLab host and project path of a Git remote
// URL, if the host is one glab is logged in to.
func ProjectForRemote(remote string, hosts []string, cfg config.Config) (string, string, error) {
	if remote == "" {
		return "", "", ErrNoRemote
	}
	u, err := git.ParseURL(remote)
	if err != nil {
		return "", "", err
	}
	repo, err := glrepo.FromURL(u, glinstance.DefaultHostname, cfg)
	if err != nil {
		return "", "", err
	}
	if !slices.Contains(hosts, repo.RepoHost()) {
		return "", "", ErrNotGitLab
	}
	return repo.RepoHost(), repo.FullName(), nil
}

// TopLevel returns the top-level folder of the Git work tree that dir is in.
func TopLevel(ctx context.Context, executor cmdutils.Executor, dir string) (string, error) {
	var out bytes.Buffer
	err := executor.ExecWithIO(ctx, "git", []string{"-C", dir, "rev-parse", "--show-toplevel"}, nil, nil, &out, io.Discard)
	if err != nil {
		return "", fmt.Errorf("could not find the repository of %s: %w", dir, err)
	}
	return strings.TrimSpace(out.String()), nil
}

// BaseProjectForDir returns the GitLab host and project path that glab
// resolves for the repository at dir from all its remotes, as the factory's
// BaseRepo does for the working directory when it cannot prompt: a remote
// that glab repo set-default chose, then upstream before origin, with SSH
// host aliases translated. It runs only git, never the API, and writes no
// git config.
func BaseProjectForDir(ctx context.Context, executor cmdutils.Executor, cfg config.Config, dir string) (string, string, error) {
	_, err := cfg.Hosts()
	var noHosts *config.NotFoundError
	if err != nil && !errors.As(err, &noHosts) {
		return "", "", fmt.Errorf("could not read configured GitLab hosts: %w", err)
	}
	remoteLines, err := gitLines(ctx, executor, dir, "remote", "-v")
	if err != nil {
		if _, dirErr := gitLines(ctx, executor, dir, "rev-parse", "--git-dir"); exitedWithCode(dirErr) {
			return "", "", fmt.Errorf("%w: %s is not in a Git repository", ErrNoRemote, dir)
		}
		return "", "", fmt.Errorf("could not read the remotes of %s: %w", dir, err)
	}
	resolutions, err := gitLines(ctx, executor, dir, "config", "--get-regexp", git.RemoteResolutionPattern)
	if err != nil && !exitedWithCode(err) {
		return "", "", fmt.Errorf("could not read the remotes of %s: %w", dir, err)
	}
	remotes := git.RemotesFromOutput(remoteLines, resolutions)
	if len(remotes) == 0 {
		return "", "", ErrNoRemote
	}
	repo, err := cmdutils.LocalBaseRepo(cfg, func() (git.RemoteSet, error) { return remotes, nil })
	switch {
	case errors.Is(err, cmdutils.ErrNoKnownHostRemote):
		return "", "", fmt.Errorf("%w: %w", ErrNotGitLab, err)
	case err != nil:
		return "", "", fmt.Errorf("could not resolve the project of %s: %w", dir, err)
	}
	return repo.RepoHost(), repo.FullName(), nil
}

// gitLines runs git in dir and returns the lines of its standard output.
func gitLines(ctx context.Context, executor cmdutils.Executor, dir string, args ...string) ([]string, error) {
	var out bytes.Buffer
	err := executor.ExecWithIO(ctx, "git", append([]string{"-C", dir}, args...), nil, nil, &out, io.Discard)
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	lines := strings.Split(strings.ReplaceAll(out.String(), "\r\n", "\n"), "\n")
	return slices.DeleteFunc(lines, func(l string) bool { return strings.TrimSpace(l) == "" }), err
}

func exitedWithCode(err error) bool {
	var exitErr interface{ ExitCode() int }
	return errors.As(err, &exitErr) && exitErr.ExitCode() > 0
}

// AuthenticatedProjectForDir returns the project BaseProjectForDir resolves for
// dir, or ErrNoCredentials when glab has no credentials for its host.
// BaseProjectForDir counts gitlab.com without a login, and glab must neither
// upload to nor ask a host it cannot authenticate to.
func AuthenticatedProjectForDir(ctx context.Context, executor cmdutils.Executor, cfg config.Config, dir string) (string, string, error) {
	host, path, err := BaseProjectForDir(ctx, executor, cfg, dir)
	if err != nil {
		return "", "", err
	}
	if !canAuthenticate(cfg, host) {
		return "", "", fmt.Errorf("%w: %s", ErrNoCredentials, host)
	}
	return host, path, nil
}

// canAuthenticate reports whether glab has credentials for host: it is a
// configured host, or a host glab sends a credential from the environment to.
func canAuthenticate(cfg config.Config, host string) bool {
	hosts, err := cfg.Hosts()
	if err == nil && slices.ContainsFunc(hosts, func(h string) bool { return strings.EqualFold(h, host) }) {
		return true
	}
	return (config.GetFromEnv("token") != "" || config.GetFromEnv("job_token") != "") && config.IsTrustedHost(cfg, host)
}
