//go:build !integration

package pm

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestPnpmEnvironmentPinsRoutingForEveryMajor(t *testing.T) {
	t.Parallel()
	const proxyURL = "http://127.0.0.1:9999"
	env := Pnpm().Environment(proxyURL)

	// pnpm 10 reads npm's variables, so it keeps every npm pin.
	assert.Subset(t, env, NPM().Environment(proxyURL))
	assert.Contains(t, env, "NPM_CONFIG_HTTP_PROXY="+proxyURL)
	assert.Contains(t, env, "NPM_CONFIG_NO_PROXY="+npmNoProxySentinel)

	assert.Contains(t, env, "PNPM_CONFIG_HTTPS_PROXY="+proxyURL)
	assert.Contains(t, env, "PNPM_CONFIG_HTTP_PROXY="+proxyURL)
	assert.Contains(t, env, "PNPM_CONFIG_PROXY="+proxyURL)
	assert.Contains(t, env, "PNPM_CONFIG_NO_PROXY="+npmNoProxySentinel)
	assert.Contains(t, env, "PNPM_CONFIG_NOPROXY="+npmNoProxySentinel)
	assert.Contains(t, env, "PNPM_CONFIG_CA=")
}

// pnpmExecutor answers "pnpm --version" with version and records every call.
type pnpmExecutor struct {
	version string
	// dirVersions is the version --version prints with --dir set to the key.
	dirVersions map[string]string
	err         error
	bins        []string
	calls       [][]string
	envs        [][]string
}

func (e *pnpmExecutor) LookPath(file string) (string, error) { return "/bin/" + file, nil }

func (e *pnpmExecutor) ExecWithIO(_ context.Context, bin string, args []string, env []string, _ io.Reader, stdout, _ io.Writer) error {
	e.bins = append(e.bins, bin)
	e.calls = append(e.calls, args)
	e.envs = append(e.envs, env)
	if e.err != nil {
		return e.err
	}
	if slices.Contains(args, "--version") {
		version := e.version
		if len(args) == 3 && args[0] == "--dir" && e.dirVersions[args[1]] != "" {
			version = e.dirVersions[args[1]]
		}
		_, err := io.WriteString(stdout, version+"\n")
		return err
	}
	return nil
}

func writeWorkspaceManifest(t *testing.T, dir, content string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	file := filepath.Join(dir, "pnpm-workspace.yaml")
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return file
}

func pnpmSetup(t *testing.T, exec Executor, dir string, args, parent []string) error {
	t.Helper()
	return setupAs(t, Pnpm(), "/bin/pnpm", exec, dir, args, parent)
}

func setupAs(t *testing.T, manager PackageManager, bin string, exec Executor, dir string, args, parent []string) error {
	t.Helper()
	m, ok := manager.(setupManager)
	require.True(t, ok, "pnpm must set itself up")
	result, err := m.Setup(t.Context(), setupInput{
		parent:   parent,
		childEnv: func() []string { return []string{"HTTPS_PROXY=http://127.0.0.1:9999"} },
		dir:      dir,
		args:     args,
		bin:      bin,
		exec:     exec,
	})
	if err == nil {
		result.stop()
	}
	return err
}

func TestPnpmSetupRefusesPnpm10WorkspaceRouting(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		manifest string
		keys     string
	}{
		{"httpsProxy", "httpsProxy: http://elsewhere:8080\n", "httpsProxy"},
		{"empty httpsProxy", "httpsProxy: ''\nproxy: http://elsewhere:8080\n", "httpsProxy"},
		{"httpProxy", "httpProxy: http://elsewhere:8080\n", "httpProxy"},
		{"noProxy", "noProxy: registry.npmjs.org\n", "noProxy"},
		{"several keys", "noProxy: x\nhttpsProxy: http://elsewhere:8080\n", "httpsProxy, noProxy"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			file := writeWorkspaceManifest(t, dir, c.manifest)
			exec := &pnpmExecutor{version: "10.34.9"}

			err := pnpmSetup(t, exec, dir, []string{"install"}, nil)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "pnpm 10.34.9 applies "+c.keys+" from "+file)
			assert.Contains(t, err.Error(), "use pnpm 11 or later")
		})
	}
}

func TestPnpmSetupAllowsWorkspaceSettingsEnvironmentOverrides(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, manifest, version string
	}{
		{"pnpm 11 with a workspace proxy", "httpsProxy: http://elsewhere:8080\n", "11.28.9"},
		{"pnpm 12 with a workspace no-proxy", "noProxy: registry.npmjs.org\n", "12.16.1"},
		{"pnpm 10 with keys the environment overrides", "proxy: http://elsewhere:8080\nnoproxy: registry.npmjs.org\nhttps-proxy: http://elsewhere:8080\n", "10.34.9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeWorkspaceManifest(t, dir, c.manifest)
			exec := &pnpmExecutor{version: c.version}

			assert.NoError(t, pnpmSetup(t, exec, dir, []string{"install"}, nil))
		})
	}
}

func TestPnpmSetupChecksVersionOnlyForRoutingKeys(t *testing.T) {
	t.Parallel()
	withoutManifest := t.TempDir()
	withoutRouting := t.TempDir()
	writeWorkspaceManifest(t, withoutRouting, "packages:\n  - 'pkgs/*'\nproxy: http://elsewhere:8080\n")

	for _, dir := range []string{withoutManifest, withoutRouting} {
		exec := &pnpmExecutor{err: errors.New("pnpm must not run")}
		require.NoError(t, pnpmSetup(t, exec, dir, []string{"install"}, nil))
		assert.Empty(t, exec.calls)
	}
}

func TestPnpmSetupChecksVersionThroughChildEnvironment(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeWorkspaceManifest(t, dir, "httpsProxy: http://elsewhere:8080\n")
	exec := &pnpmExecutor{version: "11.28.9"}

	require.NoError(t, pnpmSetup(t, exec, dir, []string{"install"}, nil))

	require.Len(t, exec.calls, 1)
	assert.Equal(t, []string{"--version"}, exec.calls[0])
	assert.Equal(t, []string{"HTTPS_PROXY=http://127.0.0.1:9999"}, exec.envs[0])
}

// pnpm runs the word after -d (--loglevel) as a script or command even with
// --version, so the check must not pass it on. -d may still be a prefix of
// --dir, so an existing directory of that name is asked too.
func TestPnpmSetupVersionCheckPassesOnlyDirectories(t *testing.T) {
	t.Parallel()
	for _, exists := range []bool{false, true} {
		dir := t.TempDir()
		writeWorkspaceManifest(t, dir, "httpsProxy: http://elsewhere:8080\n")
		want := [][]string{{"--version"}}
		if exists {
			require.NoError(t, os.Mkdir(filepath.Join(dir, "build"), 0o755))
			want = append(want, []string{"--dir", filepath.Join(dir, "build"), "--version"})
		}
		exec := &pnpmExecutor{version: "11.28.9"}

		require.NoError(t, pnpmSetup(t, exec, dir, []string{"-d", "build"}, nil))

		assert.Equal(t, want, exec.calls, "build exists: %v", exists)
	}
}

// When pnpm may or may not switch directories, the oldest pnpm it could run
// decides. An option spelled in full is sure to switch, so the working
// directory's pnpm doesn't count, unless it comes after a word: pnpm runs an
// unknown first word such as build as a script and passes --dir on to it, and
// -r takes no value, so the same goes for the script after -r run.
func TestPnpmSetupOldestPnpmDecides(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		args       func(other string) []string
		cwd, other string
		allowed    bool
	}{
		{name: "a -C cluster may leave pnpm 10 in the working directory", args: func(o string) []string { return []string{"-rC", o, "install"} }, cwd: "10.34.9", other: "11.28.9"},
		{name: "a -C cluster may switch to pnpm 10", args: func(o string) []string { return []string{"-rC", o, "install"} }, cwd: "11.28.9", other: "10.34.9"},
		{name: "-C switches away from pnpm 10", args: func(o string) []string { return []string{"-C", o, "install"} }, cwd: "10.34.9", other: "11.28.9", allowed: true},
		{name: "-C switches to pnpm 10", args: func(o string) []string { return []string{"-C", o, "install"} }, cwd: "11.28.9", other: "10.34.9"},
		{name: "--dir after a script name may leave pnpm 10 in the working directory", args: func(o string) []string { return []string{"build", "--dir", o} }, cwd: "10.34.9", other: "11.28.9"},
		{name: "--dir after the script run names may leave pnpm 10 in the working directory", args: func(o string) []string { return []string{"-r", "run", "build", "--dir", o} }, cwd: "10.34.9", other: "11.28.9"},
		{name: "--dir after the command exec runs may leave pnpm 10 in the working directory", args: func(o string) []string { return []string{"-r", "exec", "tool", "--dir", o} }, cwd: "10.34.9", other: "11.28.9"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			other := t.TempDir()
			file := writeWorkspaceManifest(t, other, "httpsProxy: http://elsewhere:8080\n")
			exec := &pnpmExecutor{version: c.cwd, dirVersions: map[string]string{other: c.other}}

			err := pnpmSetup(t, exec, t.TempDir(), c.args(other), nil)

			if c.allowed {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, "pnpm 10.34.9 applies httpsProxy from "+file)
		})
	}
}

func TestPnpmSetupFindsTheWorkspaceManifestPnpmReads(t *testing.T) {
	t.Parallel()

	t.Run("an ancestor of the working directory", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		file := writeWorkspaceManifest(t, root, "httpsProxy: http://elsewhere:8080\n")
		sub := filepath.Join(root, "packages", "app")
		require.NoError(t, os.MkdirAll(sub, 0o755))

		err := pnpmSetup(t, &pnpmExecutor{version: "10.34.9"}, sub, []string{"install"}, nil)

		assert.ErrorContains(t, err, file)
	})

	// Each spelling is one pnpm 10.34.9 reads as the directory option. nopt
	// drops every leading dash, so the dash count doesn't matter. Only an
	// option spelled in full before the first word is sure to switch pnpm away
	// from the working directory.
	dirOptions := []struct {
		name string
		args func(dir string) []string
		sure bool
	}{
		{"-C", func(d string) []string { return []string{"-C", d, "install"} }, true},
		{"--dir", func(d string) []string { return []string{"--dir", d, "install"} }, true},
		{"--dir after the command", func(d string) []string { return []string{"install", "--dir", d} }, false},
		{"--dir=", func(d string) []string { return []string{"--dir=" + d, "install"} }, true},
		{"--prefix", func(d string) []string { return []string{"--prefix", d, "install"} }, true},
		{"-C=", func(d string) []string { return []string{"-C=" + d, "install"} }, true},
		{"-dir", func(d string) []string { return []string{"-dir", d, "install"} }, true},
		{"-dir=", func(d string) []string { return []string{"-dir=" + d, "install"} }, true},
		{"-prefix", func(d string) []string { return []string{"-prefix", d, "install"} }, true},
		{"---dir", func(d string) []string { return []string{"---dir", d, "install"} }, true},
		{"--C", func(d string) []string { return []string{"--C", d, "install"} }, true},
		{"--C=", func(d string) []string { return []string{"--C=" + d, "install"} }, true},
		{"---C", func(d string) []string { return []string{"---C", d, "install"} }, true},
		{"-C in a cluster", func(d string) []string { return []string{"-rC", d, "install"} }, false},
		{"-C in a cluster after two dashes", func(d string) []string { return []string{"--rC", d, "install"} }, false},
		{"a prefix of --prefix", func(d string) []string { return []string{"--prefi", d, "install"} }, false},
		{"a prefix of --prefix with one dash", func(d string) []string { return []string{"-prefi", d, "install"} }, false},
		{"a prefix of --prefix with three dashes", func(d string) []string { return []string{"---prefi", d, "install"} }, false},
		{"a prefix of --prefix with =", func(d string) []string { return []string{"add", "start", "--prefi=" + d} }, false},
	}
	for _, c := range dirOptions {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			other := t.TempDir()
			file := writeWorkspaceManifest(t, other, "httpsProxy: http://elsewhere:8080\n")
			exec := &pnpmExecutor{version: "10.34.9"}

			err := pnpmSetup(t, exec, t.TempDir(), c.args(other), nil)

			require.ErrorContains(t, err, file)
			want := [][]string{{"--dir", other, "--version"}}
			if !c.sure {
				want = [][]string{{"--version"}, {"--dir", other, "--version"}}
			}
			assert.Equal(t, want, exec.calls, "the version check must run in each directory pnpm may switch to")
		})
	}

	passedThrough := []struct {
		name  string
		pnpx  bool
		args  func(dir string) []string
		taken bool
	}{
		{name: "after test", args: func(d string) []string { return []string{"test", "--dir", d} }},
		{name: "after start", args: func(d string) []string { return []string{"start", "--dir", d} }},
		{name: "after the script run names", args: func(d string) []string { return []string{"run", "build", "--dir", d} }},
		{name: "after the command exec runs", args: func(d string) []string { return []string{"exec", "tool", "-C", d} }},
		{name: "after the package dlx runs", args: func(d string) []string { return []string{"dlx", "create-foo", "--dir=" + d} }},
		{name: "after the package create runs", args: func(d string) []string { return []string{"create", "foo", "--prefix", d} }},
		{name: "after the package pnpx runs", pnpx: true, args: func(d string) []string { return []string{"create-foo", "--dir", d} }},
		{name: "before the script run names", args: func(d string) []string { return []string{"run", "--dir", d, "build"} }, taken: true},
		{name: "after a word that may be an option's value", args: func(d string) []string { return []string{"--filter", "test", "install", "--dir", d} }, taken: true},
		{name: "after a boolean option and a package named start", args: func(d string) []string { return []string{"-D", "add", "start", "--dir", d} }, taken: true},
		{name: "after a boolean option and a package named exec", args: func(d string) []string { return []string{"-D", "add", "exec", "tool", "--dir", d} }, taken: true},
		{name: "before the package pnpx runs", pnpx: true, args: func(d string) []string { return []string{"--dir", d, "create-foo"} }, taken: true},
	}
	for _, c := range passedThrough {
		t.Run("a directory option "+c.name, func(t *testing.T) {
			t.Parallel()
			other := t.TempDir()
			file := writeWorkspaceManifest(t, other, "httpsProxy: http://elsewhere:8080\n")
			manager, bin := Pnpm(), "/bin/pnpm"
			if c.pnpx {
				manager, bin = Pnpx(), "/bin/pnpx"
			}
			exec := &pnpmExecutor{version: "10.34.9"}

			err := setupAs(t, manager, bin, exec, t.TempDir(), c.args(other), nil)

			if c.taken {
				assert.ErrorContains(t, err, file)
				return
			}
			require.NoError(t, err, "pnpm passes this option to what it runs")
			assert.Empty(t, exec.calls)
		})
	}

	t.Run("a directory option after --", func(t *testing.T) {
		t.Parallel()
		other := t.TempDir()
		writeWorkspaceManifest(t, other, "httpsProxy: http://elsewhere:8080\n")
		exec := &pnpmExecutor{err: errors.New("pnpm must not run")}

		assert.NoError(t, pnpmSetup(t, exec, t.TempDir(), []string{"exec", "--", "tool", "-C", other}, nil))
	})

	for _, key := range []string{"NPM_CONFIG_WORKSPACE_DIR", "npm_config_workspace_dir"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			other := t.TempDir()
			file := writeWorkspaceManifest(t, other, "noProxy: registry.npmjs.org\n")

			err := pnpmSetup(t, &pnpmExecutor{version: "10.34.9"}, t.TempDir(), []string{"install"}, []string{key + "=" + other})

			assert.ErrorContains(t, err, file)
		})
	}
}

func TestPnpmSetupFailsClosed(t *testing.T) {
	t.Parallel()

	t.Run("unparsable manifest", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		file := writeWorkspaceManifest(t, dir, "httpsProxy: [\n")

		assert.ErrorContains(t, pnpmSetup(t, &pnpmExecutor{version: "11.0.0"}, dir, nil, nil), "failed to parse "+file)
	})

	t.Run("manifest whose parse error would quote it", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		file := writeWorkspaceManifest(t, dir, "s3cret@proxy.example\n")

		err := pnpmSetup(t, &pnpmExecutor{version: "11.0.0"}, dir, nil, nil)

		require.EqualError(t, err, "failed to parse "+file+" line 1")
	})

	t.Run("version check fails", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeWorkspaceManifest(t, dir, "httpsProxy: http://elsewhere:8080\n")

		err := pnpmSetup(t, &pnpmExecutor{err: errors.New("exit status 1")}, dir, nil, nil)

		assert.ErrorContains(t, err, "failed to read the pnpm version: exit status 1")
	})

	t.Run("unparsable version", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeWorkspaceManifest(t, dir, "httpsProxy: http://elsewhere:8080\n")

		err := pnpmSetup(t, &pnpmExecutor{version: "next"}, dir, nil, nil)

		assert.ErrorContains(t, err, `failed to parse the pnpm version "next"`)
	})
}

func TestRunPnpmRoutesPnpm11ThroughTheProxy(t *testing.T) {
	t.Setenv("GITLAB_CI", "") // honor fake mode even when the suite runs in CI
	t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
	t.Setenv("PATH", "") // keep a pnpm on the test machine from answering the proxy lookup
	t.Setenv("pnpm_config_https_proxy", "http://elsewhere:8080")
	dir := t.TempDir()
	writeWorkspaceManifest(t, dir, "httpsProxy: http://elsewhere:8080\n")
	ios, _, _, _ := cmdtest.TestIOStreams()
	exec := &pnpmExecutor{version: "11.28.9"}

	err := Run(t.Context(), Pnpm(), RunOptions{IO: ios, Executor: exec, BaseDir: dir, ProjectID: "p", Args: []string{"install"}})
	require.NoError(t, err)

	require.Len(t, exec.calls, 2)
	assert.Equal(t, []string{"install"}, exec.calls[1])
	proxyURL := lookupEnv(exec.envs[1], "HTTPS_PROXY")
	require.True(t, strings.HasPrefix(proxyURL, "http://127.0.0.1:"), "child must route through the inspection proxy, got %q", proxyURL)
	assert.Equal(t, exec.envs[1], exec.envs[0], "the version check must see the child's environment")
	assert.Equal(t, proxyURL, lookupEnv(exec.envs[1], "PNPM_CONFIG_HTTPS_PROXY"))
	assert.Empty(t, lookupEnv(exec.envs[1], "pnpm_config_https_proxy"), "an inherited lowercase pnpm_config_https_proxy must not reach pnpm")
}

func TestRunPnpmRefusesPnpm10WorkspaceProxy(t *testing.T) {
	t.Setenv("GITLAB_CI", "") // honor fake mode even when the suite runs in CI
	t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
	t.Setenv("PATH", "") // keep a pnpm on the test machine from answering the proxy lookup
	dir := t.TempDir()
	file := writeWorkspaceManifest(t, dir, "httpsProxy: http://elsewhere:8080\n")
	ios, _, _, _ := cmdtest.TestIOStreams()
	exec := &pnpmExecutor{version: "10.34.9"}

	err := Run(t.Context(), Pnpm(), RunOptions{IO: ios, Executor: exec, BaseDir: dir, ProjectID: "p", Args: []string{"install"}})

	require.ErrorContains(t, err, "failed to set up pnpm for the Dependency Firewall: pnpm 10.34.9 applies httpsProxy from "+file)
	assert.Equal(t, [][]string{{"--version"}}, exec.calls, "pnpm install must not run")
}

func TestRunPnpxAsksThePnpmBesideItForTheVersion(t *testing.T) {
	t.Setenv("GITLAB_CI", "") // honor fake mode even when the suite runs in CI
	t.Setenv("GLAB_DF_FAKE_DEFAULT", "allow")
	t.Setenv("PATH", "") // keep a pnpm on the test machine from answering the proxy lookup
	dir := t.TempDir()
	file := writeWorkspaceManifest(t, dir, "httpsProxy: http://elsewhere:8080\n")
	ios, _, _, _ := cmdtest.TestIOStreams()
	exec := &pnpmExecutor{version: "10.34.9"}

	err := Run(t.Context(), Pnpx(), RunOptions{IO: ios, Executor: exec, BaseDir: dir, ProjectID: "p", Args: []string{"cowsay"}})

	require.ErrorContains(t, err, "pnpm 10.34.9 applies httpsProxy from "+file)
	assert.Equal(t, []string{"/bin/pnpm"}, exec.bins, "pnpx would pass --version to the package it runs")
}
