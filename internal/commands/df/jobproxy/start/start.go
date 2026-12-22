package start

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/cilog"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/policy"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/session"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

// readyTimeout bounds how long start waits for the daemon to listen. The daemon
// fetches the policy summary first, so the wait covers that call's AttemptTimeout.
const readyTimeout = policy.AttemptTimeout + 20*time.Second

// Values of the --scope flag.
const (
	scopeJob             = "job"
	scopePackageManagers = "package-managers"
)

// scopeEnv sets --scope when the flag isn't given, so a project can choose the
// scope in a CI/CD variable.
const scopeEnv = "GLAB_DF_JOB_PROXY_SCOPE"

var scopes = []string{scopeJob, scopePackageManagers}

type options struct {
	io    *iostreams.IOStreams
	scope string
	// scopeSet is whether --scope or scopeEnv chose the scope.
	scopeSet bool
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{io: f.IO()}
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the job-level proxy and print shell exports to route the job's package managers through it.",
		Long: heredoc.Docf(`
			Start the job-level Dependency Firewall proxy as a background process and print %[1]sexport%[1]s lines that route the job's package managers through it, or with %[1]s--scope job%[1]s every process in the job. Evaluate the output so the exports apply to the rest of the job.

			If the proxy cannot start, the command prints %[1]sfalse%[1]s, so the %[1]seval%[1]s fails and a CI/CD job (which runs with %[1]sset -e%[1]s) stops instead of running without the firewall.

			The proxy stores the project's unreachable fallback in %[1]s.gitlab/df/policy-summary.json%[1]s. Cache that file between jobs with %[1]scache:paths%[1]s, so a job that starts while GitLab is unreachable can still apply it. The stored copy is used only when Git confirms it isn't committed, so the job needs %[1]sgit%[1]s and a checkout of the repository. A job with %[1]sGIT_STRATEGY: none%[1]s gets no fallback.

			By default, the job's shell doesn't get %[1]sHTTP_PROXY%[1]s, %[1]sHTTPS_PROXY%[1]s, %[1]sSSL_CERT_FILE%[1]s, %[1]sCURL_CA_BUNDLE%[1]s, or %[1]sREQUESTS_CA_BUNDLE%[1]s, so the project's own code and tests don't send their requests through the proxy. Package managers with proxy settings of their own, such as npm, pip, and Maven, keep them. %[1]sbundle%[1]s, %[1]sgem%[1]s, %[1]suv%[1]s, %[1]suvx%[1]s, %[1]stwine%[1]s, %[1]spoetry%[1]s, %[1]spipenv%[1]s, and %[1]sdotnet%[1]s get the variables from wrappers that the command puts first on %[1]sPATH%[1]s, except for subcommands that run the project's code, such as %[1]sbundle exec%[1]s, %[1]suv run%[1]s, and %[1]sdotnet test%[1]s.

			In both scopes, %[1]sNO_PROXY%[1]s adds the GitLab instance, a Docker-in-Docker daemon, and loopback. If the runner sets %[1]sHTTPS_PROXY%[1]s for its own network, the job's requests to those hosts don't use the runner's proxy either.

			In both scopes, %[1]stwine%[1]s verifies certificates against the bundle in %[1]sREQUESTS_CA_BUNDLE%[1]s that the command gives it. A CA passed with %[1]stwine --cert%[1]s or set as %[1]sca_cert%[1]s in %[1]s.pypirc%[1]s doesn't apply. Set a registry's CA in %[1]sTWINE_CERT%[1]s or %[1]sREQUESTS_CA_BUNDLE%[1]s instead. The command adds both to that bundle and trusts them on its own connections to the registry.

			In the default scope, the firewall doesn't check downloads made with %[1]scurl%[1]s or %[1]swget%[1]s, or by a tool that has no wrapper and reads only %[1]sHTTPS_PROXY%[1]s, such as %[1]spdm%[1]s. It also doesn't check %[1]spip --isolated%[1]s, which ignores %[1]sPIP_PROXY%[1]s, or a package manager run by its full path, through a binstub such as %[1]sbin/bundle%[1]s, or as a Python module such as %[1]spython -m twine%[1]s, or one found through a version manager's shims or a Python virtual environment, such as %[1]s. .venv/bin/activate%[1]s, added to %[1]sPATH%[1]s after the %[1]seval%[1]s.

			The firewall also doesn't check packages that %[1]suv run%[1]s, %[1]sdotnet run%[1]s, %[1]sdotnet test%[1]s, or %[1]sdotnet watch%[1]s install on their own, or gems that %[1]sbundle exec%[1]s installs when Bundler's %[1]sauto_install%[1]s setting is on, so run %[1]suv sync%[1]s, %[1]sdotnet restore%[1]s, or %[1]sbundle install%[1]s first.

			The wrappers are on %[1]sPATH%[1]s even for tools the image doesn't have, so %[1]scommand -v%[1]s and %[1]swhich%[1]s find them, and a script that installs a tool only when it is missing skips the install. To give every process in the job the variables instead, use %[1]s--scope job%[1]s.

			Node.js code that sends requests with axios still goes through the proxy in the default scope, because axios reads the %[1]snpm_config_proxy%[1]s and %[1]snpm_config_https_proxy%[1]s variables that npm keeps.

			If the shell already evaluated the output of an earlier %[1]sjob-proxy start%[1]s and that proxy is still running, the command prints that proxy's exports again and starts no second proxy. It fails instead when %[1]s--scope%[1]s or %[1]sGLAB_DF_JOB_PROXY_SCOPE%[1]s asks for a different scope than that proxy has, because it can't change that proxy's scope. If that proxy has stopped, the command fails. Run it in a new shell instead.

			Warnings the proxy raises while it starts, such as settings it cannot read, are printed to standard error. Warnings it raises later, such as a registry it cannot reach, are printed by %[1]sglab dependency-firewall ci-summary%[1]s.
		`, "`"),
		Example: heredoc.Doc(`
			# In before_script: route the job's package managers through the proxy
			eval "$(glab dependency-firewall job-proxy start)"

			# Route every process in the job through the proxy, not only the package managers
			eval "$(glab dependency-firewall job-proxy start --scope job)"

			# As the last command in script: fail the job if a package was blocked
			glab dependency-firewall ci-summary
		`),
		Args:              opts.noArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
			"help:environment":     "DOCKER_HOST: when it is a tcp:// address or has no scheme, start adds the Docker daemon host to NO_PROXY, so the Docker CLI reaches a Docker-in-Docker service directly.\nGRADLE_USER_HOME: Gradle user home whose init.d directory start writes the Gradle init script into, unless -Dgradle.user.home in GRADLE_OPTS or JAVA_OPTS sets another. Defaults to ~/.gradle. The proxy refreshes its script every minute until CI_JOB_TIMEOUT has passed, and start removes the scripts earlier runs left there once no proxy has refreshed them for 10 minutes.\n" + session.StateDirEnv + ": directory for the proxy's runtime state (address, pid, CA). Set it to pin a known location; otherwise start creates a fresh per-user directory and exports this variable so `job-proxy stop` finds the same proxy.\n" + scopeEnv + ": the scope to use when --scope isn't given. Set it in a CI/CD variable to choose the scope without changing the job script.\n",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.complete(cmd)
			return opts.run(cmd.Context())
		},
	}
	opts.bindFlags(cmd)
	return cmd
}

func (o *options) bindFlags(cmd *cobra.Command) {
	cmd.Flags().Var(cmdutils.NewEnumValue(scopes, scopePackageManagers, &o.scope), "scope",
		fmt.Sprintf("Which processes get the proxy's HTTP(S)_PROXY and CA variables. Allowed values: %s.", strings.Join(scopes, ", ")))
	// Cobra rejects a bad flag before RunE, so print the false that run would.
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		o.io.LogInfo("false")
		return &cmdutils.FlagError{Err: err}
	})
}

// noArgs is cobra.NoArgs, printing the false that run would: cobra checks
// arguments before RunE, and empty output would let the eval succeed.
func (o *options) noArgs(cmd *cobra.Command, args []string) error {
	if err := cobra.NoArgs(cmd, args); err != nil {
		o.io.LogInfo("false")
		return err
	}
	return nil
}

func (o *options) complete(cmd *cobra.Command) {
	o.scopeSet = cmd.Flags().Changed("scope")
	if v := os.Getenv(scopeEnv); v != "" && !o.scopeSet {
		o.scope, o.scopeSet = v, true
	}
}

func (o *options) validate() error {
	if !slices.Contains(scopes, o.scope) {
		return &cmdutils.FlagError{Err: fmt.Errorf("%s must be one of: %s", scopeEnv, strings.Join(scopes, ", "))}
	}
	return nil
}

// run starts the proxy. Its output is eval'd, so on failure it prints `false`:
// empty output would make the eval succeed and leave the job running green
// with no firewall.
func (o *options) run(ctx context.Context) error {
	err := o.validate()
	if err == nil {
		err = o.start(ctx)
	}
	if err != nil {
		o.io.LogInfo("false")
		return err
	}
	return nil
}

func (o *options) start(ctx context.Context) error {
	running, ok, err := session.RunningExports(os.Environ())
	if err != nil {
		return err
	}
	if ok {
		if o.scopeSet && o.scope != running.Scope {
			return fmt.Errorf("this shell already uses a running Dependency Firewall proxy with --scope %s, and start can't change its scope. Use --scope %s for the first start too, or set %s=%s and pass --scope to neither", running.Scope, o.scope, scopeEnv, o.scope)
		}
		o.io.LogInfof("%s", session.ShellExports(running.Env))
		return nil
	}

	stateDir, err := session.NewStateDir()
	if err != nil {
		return fmt.Errorf("creating the Dependency Firewall proxy state directory: %w", err)
	}
	// Clear an earlier run's state: start waits for the address file, so a stale
	// one would hand the job a dead proxy and a CA the new daemon doesn't use.
	for _, name := range []string{session.AddrFile, session.ListenersFile, session.NoticesFile, session.PIDFile, session.CACertFile, session.ExportsFile} {
		if err := os.Remove(filepath.Join(stateDir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("clearing stale Dependency Firewall proxy state: %w", err)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	logPath := filepath.Join(stateDir, "daemon.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer logFile.Close()

	daemon := exec.Command(exe, "dependency-firewall", "job-proxy", "serve", "--state-dir", stateDir)
	daemon.Stdout = logFile
	daemon.Stderr = logFile
	// The daemon keeps the caller's original HTTP(S)_PROXY/NO_PROXY and package
	// manager proxy settings so its own upstream fetches chain to a corporate
	// egress proxy; the exports printed below only repoint the job, not the
	// daemon.
	daemon.Env = os.Environ()
	if err := detach(daemon); err != nil {
		return err
	}
	if err := daemon.Start(); err != nil {
		return fmt.Errorf("starting the Dependency Firewall proxy daemon: %w", err)
	}
	_ = daemon.Process.Release()

	addr, err := waitForFile(ctx, filepath.Join(stateDir, session.AddrFile), readyTimeout)
	if err != nil {
		return fmt.Errorf("the Dependency Firewall proxy did not become ready: %w\n--- daemon log ---\n%s", err, tail(logPath))
	}
	proxyURL := "http://" + strings.TrimSpace(addr)
	if err := printNotices(o.io, stateDir); err != nil {
		return err
	}
	caPath := filepath.Join(stateDir, session.CACertFile)

	baseDir, err := session.LogBaseDir()
	if err != nil {
		return err
	}

	// Trust, additive: install into the system store (covers curl, git, apt),
	// and write a merged bundle (system roots + the caller's bundles + the proxy
	// CA) for tools that read a bundle instead of the system store.
	session.InstallSystemTrust(stateDir, caPath, o.io.LogErrorf)
	callerTrust := session.ReadCallerTrust(os.Environ(), baseDir, o.io.LogErrorf)
	mergedPath, err := session.WriteMergedBundle(stateDir, caPath, callerTrust.BundlePaths, o.io.LogErrorf)
	if err != nil {
		return fmt.Errorf("writing merged CA bundle: %w", err)
	}

	// Never route traffic to the GitLab instance itself through the firewall
	// proxy: the job's git fetches and API calls must reach GitLab directly, not
	// be MITM'd. CI_SERVER_HOST and a Docker-in-Docker daemon are exempted on
	// top of the caller's NO_PROXY.
	noProxy := os.Getenv("NO_PROXY") + "," + os.Getenv("no_proxy")
	if host := os.Getenv("CI_SERVER_HOST"); host != "" {
		noProxy = noProxy + "," + host
	}
	if host := session.DockerDaemonHost(os.Getenv("DOCKER_HOST")); host != "" {
		noProxy = noProxy + "," + host
	}
	env, groupURLs, err := routingEnv(stateDir, proxyURL, mergedPath, noProxy, callerTrust.CAVars())
	if err != nil {
		return err
	}
	// Maven/Gradle need a generated settings.xml and JVM trust store rather than
	// the env-var routing/trust the other managers use; best-effort, so a failure
	// here never blocks the rest of the job's coverage.
	jvm, jvmErr := session.JVMTrustEnv(stateDir, proxyURL, groupURLs, caPath, o.io.LogErrorf)
	if jvmErr != nil {
		o.io.LogErrorf("dependency firewall: Java (Maven/Gradle) not fully routed through the proxy: %v\n", jvmErr)
	}
	env = append(env, jvm...)
	env = append(env, o.bundleEnv(stateDir, baseDir, caPath)...)
	env = append(env, session.StateDirEnv+"="+stateDir)
	pm.WarnJobTrustStoreOverrides(os.Environ(), baseDir, o.io.LogErrorf)
	env = append(env, cilog.DirEnv+"="+baseDir)

	env, err = o.applyScope(stateDir, env)
	if err != nil {
		return err
	}
	if err := session.SaveExports(stateDir, session.Exports{Scope: o.scope, Env: env}); err != nil {
		return fmt.Errorf("saving the Dependency Firewall proxy exports: %w", err)
	}
	o.io.LogInfof("%s", session.ShellExports(env))
	return nil
}

// applyScope returns env as the job's shell gets it: whole in job scope, and
// with the generic variables moved into wrappers in package-managers scope.
func (o *options) applyScope(stateDir string, env []string) ([]string, error) {
	if o.scope != scopePackageManagers {
		return env, nil
	}
	return o.wrapManagers(stateDir, env)
}

// wrapManagers moves the variables every HTTP client reads out of env and into
// wrappers for the package managers that need them, and puts the wrappers
// first on PATH.
func (o *options) wrapManagers(stateDir string, env []string) ([]string, error) {
	job, wrapped := session.SplitWrapped(env)
	dir := filepath.Join(stateDir, session.WrappersDir)
	if err := session.WriteWrappers(dir, wrapped); err != nil {
		return nil, fmt.Errorf("writing the package manager wrappers: %w", err)
	}
	o.io.LogErrorf("dependency firewall: only %s get HTTP(S)_PROXY and the proxy's CA variables, and not for subcommands that run the project's code, such as bundle exec. Use --scope job to give them to the whole job\n",
		strings.Join(session.WrappedCommands(), ", "))
	return append(job, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")), nil
}

// routingEnv returns the job's routing and trust variables, with each proxy
// group's variables pointing at the listener the daemon in stateDir started
// for it, and the URLs of those listeners. caVars are passed through to
// session.BuildJobEnv.
func routingEnv(stateDir, proxyURL, mergedBundlePath, noProxy string, caVars []string) ([]string, map[string]string, error) {
	groupURLs, err := session.ReadListenerURLs(stateDir)
	if err != nil {
		return nil, nil, err
	}
	return session.BuildJobEnv(proxyURL, groupURLs, mergedBundlePath, noProxy, caVars), groupURLs, nil
}

func (o *options) bundleEnv(stateDir, projectDir, caPath string) []string {
	env, err := session.BundleAppConfigEnv(stateDir, projectDir, caPath, os.Environ(), o.io.LogErrorf)
	switch {
	case err != nil:
		o.io.LogErrorf("dependency firewall: Bundler's local BUNDLE_SSL_CA_CERT does not trust the proxy: %v\n", err)
	case len(env) > 0:
		o.io.LogErrorf("dependency firewall: every bundle command in this job now reads a copy of this project's local Bundler config, so it trusts the proxy; `bundle config --local` changes made in this job go to the copy, and other projects' own .bundle/config isn't read\n")
	}
	return env
}

// printNotices prints the notices the daemon in stateDir wrote: which outbound
// proxy each manager's traffic uses and the warnings it raised while starting.
// The daemon's own log reaches the job log only when start fails.
func printNotices(ios *iostreams.IOStreams, stateDir string) error {
	notices, err := session.ReadNotices(stateDir)
	if err != nil {
		return err
	}
	for _, n := range notices {
		ios.LogErrorf("%s\n", text.SanitizeInline(n))
	}
	return nil
}

// waitForFile polls path until it exists and is non-empty, returning its
// contents, or errors on timeout or context cancellation.
func waitForFile(ctx context.Context, path string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
			return string(b), nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timed out after %s waiting for %s", timeout, path)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// tail returns roughly the last 2 KiB of the file at path, for surfacing a
// failed daemon's log when startup times out.
func tail(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	const maxBytes = 2048
	if len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	return string(b)
}
