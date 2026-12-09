package cmdutils

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/utils"
)

// Factory is a way to obtain core tools for the commands.
// Safe for concurrent use.
type Factory interface {
	RepoOverride(repo string) error
	// GitLabComClient returns an unauthenticated API client targeting gitlab.com.
	GitLabComClient() (*api.Client, error)
	ApiClient(repoHost string) (*api.Client, error)
	// GitLabClient returns an HTTP client that is initialize with the host from BaseRepo.
	// You must only use GitLabClient if your command is tied to a single repository,
	// otherwise use ApiClient
	GitLabClient() (*gitlab.Client, error)
	BaseRepo() (glrepo.Interface, error)
	Remotes() (glrepo.Remotes, error)
	Config() config.Config
	Branch() (string, error)
	IO() *iostreams.IOStreams
	HTTPDebugWriter() io.Writer
	DefaultHostname() string
	BuildInfo() api.BuildInfo
	Executor() Executor
	GitRunner() git.GitRunner
	// Wait returns the function commands wait out a duration with, so tests
	// can replace it and never sleep.
	Wait() WaitFunc
}

type DefaultFactory struct {
	io              *iostreams.IOStreams
	httpDebugWriter io.Writer
	config          config.Config
	resolveRepos    bool
	buildInfo       api.BuildInfo
	defaultHostname string
	defaultProtocol string
	transports      *api.TransportCache
	hostEnvVar      string
	// envTokenWarned holds the hosts warnIfEnvTokenWithheld already warned
	// about, since one command can build several clients for the same host.
	envTokenWarned sync.Map

	mu sync.Mutex // protects the fields below
	// cachedBaseRepo if set is the SSoT of the repository to use in BaseRepo(), GitLabClient() and other factory function that require a repository.
	// This is also being set for a repo override.
	cachedBaseRepo glrepo.Interface
}

func NewFactory(io *iostreams.IOStreams, resolveRepos bool, cfg config.Config, buildInfo api.BuildInfo) *DefaultFactory {
	f := &DefaultFactory{
		io:           io,
		config:       cfg,
		resolveRepos: resolveRepos,
		buildInfo:    buildInfo,
		transports:   api.NewTransportCache(),
	}

	if enabled, _ := utils.IsEnvVarEnabled("GLAB_DEBUG_HTTP"); enabled && io != nil {
		f.httpDebugWriter = io.StdErr
	}

	f.defaultHostname, f.defaultProtocol, f.hostEnvVar = hostDefaults(cfg)

	baseRepo, err := f.BaseRepo()
	if err == nil {
		f.defaultHostname = baseRepo.RepoHost()
	}

	return f
}

func (f *DefaultFactory) HTTPDebugWriter() io.Writer {
	return f.httpDebugWriter
}

// hostDefaults returns the default host and protocol, and the environment
// variable that set the host, if one did. It reads the host from environment
// variables, then the local config.yml, then the global config.yml.
func hostDefaults(cfg config.Config) (string, string, string) {
	hostname, protocol, envVar := glinstance.DefaultHostname, glinstance.DefaultProtocol, ""
	customGLHost, hostSource, _ := cfg.GetWithSource("", "host", true)
	if slices.Contains(config.EnvKeyEquivalence("host"), hostSource) {
		envVar = hostSource
	}
	if customGLHost != "" {
		if utils.IsValidURL(customGLHost) {
			customGLHost, protocol = glinstance.StripHostProtocol(customGLHost)
		}
		hostname = customGLHost
	}
	return hostname, protocol, envVar
}

func (f *DefaultFactory) DefaultHostname() string {
	return f.defaultHostname
}

func (f *DefaultFactory) RepoOverride(repo string) error {
	if repo == "" {
		return nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	baseRepo, err := glrepo.FromFullName(repo, f.defaultHostname, f.config)
	if err != nil {
		return err // return the error if repo was overridden.
	}
	f.cachedBaseRepo = baseRepo
	return nil
}

func (f *DefaultFactory) GitLabComClient() (*api.Client, error) {
	opts := []api.ClientOption{
		api.WithBaseURL(glinstance.APIEndpoint(glinstance.DefaultHostname, glinstance.DefaultProtocol, "", "")),
		api.WithUserAgent(f.buildInfo.UserAgent()),
		api.WithHTTPDebugWriter(f.httpDebugWriter),
	}

	return api.NewClient(
		func(*http.Client) (gitlab.AuthSource, error) {
			return gitlab.Unauthenticated{}, nil
		},
		opts...,
	)
}

func (f *DefaultFactory) ApiClient(repoHost string) (*api.Client, error) {
	if repoHost == "" {
		repoHost = f.defaultHostname
	}
	c, err := api.NewClientFromConfig(repoHost, f.config, false, f.buildInfo.UserAgent(), api.WithTransportCache(f.transports), api.WithHTTPDebugWriter(f.httpDebugWriter))
	if err != nil {
		return nil, err
	}
	f.warnIfEnvTokenWithheld(repoHost)
	return c, nil
}

// warnIfEnvTokenWithheld reports a credential environment variable that
// config.IsTrustedHost withheld from repoHost, which would otherwise silently
// leave the command unauthenticated.
func (f *DefaultFactory) warnIfEnvTokenWithheld(repoHost string) {
	if f.io == nil || config.IsTrustedHost(f.config, repoHost) {
		return
	}
	// is_oauth2 is a header-scheme flag, not a standalone credential: when it
	// is withheld alone the credential it decorates is also withheld and warned
	// about, so a second warning would be noise.
	var sources []string
	for _, key := range []string{"token", "job_token"} {
		if _, source := config.GetFromEnvWithSource(key); source != "" {
			sources = append(sources, source)
		}
	}
	if len(sources) == 0 {
		return
	}
	if _, warned := f.envTokenWarned.LoadOrStore(repoHost, struct{}{}); warned {
		return
	}
	c := f.io.Color()
	f.io.LogErrorf("%s %s is set, but %q is neither the default host nor a configured host, so glab did not send the credential to it. To authenticate to this host, run %s.\n",
		c.WarnIcon(), strings.Join(sources, ", "), repoHost, c.Bold("glab auth login --hostname "+repoHost))
}

func (f *DefaultFactory) GitLabClient() (*gitlab.Client, error) {
	// TODO: the above code is a safety net for the factory changes introduced with
	// https://gitlab.com/gitlab-org/cli/-/merge_requests/2181
	// Eventually, we should make the factory independent of the repository a command
	// uses and move that logic into a separate repository resolver.
	// The factory should only be used to create things that to not have a state.
	// Currently, the base repository is treated as state.
	// Use the following code if you want to remove the safety net:
	// repo, err := f.BaseRepo()
	// if err != nil {
	// 	return nil, err
	// }
	var repoHost string
	repo, err := f.BaseRepo()
	switch err {
	case nil:
		repoHost = repo.RepoHost()
	default:
		repoHost = f.defaultHostname
		dbg.Debug("The current command request Factory.GitLabClient() without being able to resolve a base repository. The command should probably use Factory.ApiClient() instead")
	}

	c, err := api.NewClientFromConfig(repoHost, f.config, false, f.buildInfo.UserAgent(), api.WithTransportCache(f.transports), api.WithHTTPDebugWriter(f.httpDebugWriter))
	if err != nil {
		return nil, err
	}
	f.warnIfEnvTokenWithheld(repoHost)

	return c.Lab(), nil
}

// No final period: fang adds one when stderr is a terminal.
const notAGitRepositoryHint = "Run this command inside a Git repository, or use -R <group/project> to select a project"

func (f *DefaultFactory) BaseRepo() (glrepo.Interface, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	cachedBaseRepo := f.cachedBaseRepo
	if cachedBaseRepo != nil {
		return cachedBaseRepo, nil
	}

	baseRepo, err := f.resolveBaseRepoFromRemotes(context.Background())
	// -R caches the base repo in RepoOverride, so this point is only reached without it.
	if errors.Is(err, git.ErrNotAGitRepository) {
		return nil, fmt.Errorf("%w\n\n%s", err, notAGitRepositoryHint)
	}
	if err != nil {
		return nil, err
	}

	f.cachedBaseRepo = baseRepo
	return f.cachedBaseRepo, nil
}

func (f *DefaultFactory) resolveBaseRepoFromRemotes(ctx context.Context) (glrepo.Interface, error) {
	remotes, err := f.Remotes()
	if err != nil {
		return nil, err
	}

	if !f.resolveRepos {
		return remotes[0], nil
	}

	ac, err := api.NewClientFromConfig(remotes[0].RepoHost(), f.config, false, f.buildInfo.UserAgent(), api.WithTransportCache(f.transports), api.WithHTTPDebugWriter(f.httpDebugWriter))
	if err != nil {
		return nil, err
	}

	repoContext, err := glrepo.ResolveRemotesToRepos(remotes, ac.Lab(), f.defaultHostname, f.config)
	if err != nil {
		return nil, err
	}

	baseRepo, err := repoContext.BaseRepo(ctx, f.io)
	if err != nil {
		return nil, err
	}

	return baseRepo, nil
}

func (f *DefaultFactory) Remotes() (glrepo.Remotes, error) {
	return resolveRemotes(git.Remotes, f.config, f.defaultHostname, f.hostEnvVar)
}

func resolveRemotes(readRemotes func() (git.RemoteSet, error), cfg config.Config, defaultHostname, hostEnvVar string) (glrepo.Remotes, error) {
	hostOverride := ""
	if !strings.EqualFold(glinstance.DefaultHostname, defaultHostname) {
		hostOverride = defaultHostname
	}
	rr := &remoteResolver{
		readRemotes:        readRemotes,
		getConfig:          func() config.Config { return cfg },
		parseSSHConfig:     git.ParseSSHConfig,
		defaultHostname:    defaultHostname,
		hostOverrideEnvVar: hostEnvVar,
	}
	fn := rr.Resolver(hostOverride)
	return fn()
}

// LocalBaseRepo returns the repository that BaseRepo resolves from the
// remotes readRemotes returns, such as those of another folder, when it
// cannot prompt. Unlike BaseRepo, it never calls the API.
func LocalBaseRepo(cfg config.Config, readRemotes func() (git.RemoteSet, error)) (glrepo.Interface, error) {
	hostname, _, hostEnvVar := hostDefaults(cfg)
	remotes, err := resolveRemotes(readRemotes, cfg, hostname, hostEnvVar)
	if err != nil {
		return nil, err
	}
	return glrepo.LocalBaseRepo(remotes, hostname, cfg)
}

func (f *DefaultFactory) Config() config.Config {
	return f.config
}

func (f *DefaultFactory) Branch() (string, error) {
	currentBranch, err := git.CurrentBranch()
	if err != nil {
		return "", fmt.Errorf("could not determine current branch: %w", err)
	}
	return currentBranch, nil
}

func (f *DefaultFactory) IO() *iostreams.IOStreams {
	return f.io
}

func (f *DefaultFactory) BuildInfo() api.BuildInfo {
	return f.buildInfo
}

func (f *DefaultFactory) Executor() Executor {
	return &factoryExecutor{
		io: f.io,
	}
}

func (f *DefaultFactory) GitRunner() git.GitRunner {
	return git.NewGitCommand(f.Executor())
}

func (f *DefaultFactory) Wait() WaitFunc {
	return Wait
}
