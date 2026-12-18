//go:build !integration

package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Not parallel: it clears the state-directory variable.
func TestNewStateDirIsPrivateAndPerRun(t *testing.T) {
	t.Setenv(StateDirEnv, "")
	a, err := NewStateDir()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(a) })
	b, err := NewStateDir()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(b) })

	assert.NotEqual(t, a, b, "concurrent runs must not share a state directory")
	fi, err := os.Stat(a)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), fi.Mode().Perm(), "other users may pass through, but not list or write")
}

// Not parallel: it sets the state-directory variable.
func TestNewStateDirHonorsAPinnedDir(t *testing.T) {
	pinned := filepath.Join(t.TempDir(), "state")
	t.Setenv(StateDirEnv, pinned)
	got, err := NewStateDir()
	require.NoError(t, err)
	assert.Equal(t, pinned, got)
	fi, err := os.Stat(pinned)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), fi.Mode().Perm(), "other users may pass through, but not list or write")
}

// Not parallel: it sets the state-directory variable.
func TestNewStateDirLetsOthersTraverseAnExistingPinnedDir(t *testing.T) {
	pinned := filepath.Join(t.TempDir(), "state")
	require.NoError(t, os.Mkdir(pinned, 0o700))
	require.NoError(t, os.Chmod(pinned, 0o700))
	t.Setenv(StateDirEnv, pinned)

	_, err := NewStateDir()

	require.NoError(t, err)
	fi, err := os.Stat(pinned)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o711), fi.Mode().Perm())
}

// Not parallel: it changes directory and sets the state-directory variable.
func TestNewStateDirMakesARelativePinnedDirAbsolute(t *testing.T) {
	wd := t.TempDir()
	t.Chdir(wd)
	t.Setenv(StateDirEnv, filepath.Join(".gitlab", "df", "state"))

	got, err := NewStateDir()

	require.NoError(t, err)
	want, err := filepath.Abs(filepath.Join(".gitlab", "df", "state"))
	require.NoError(t, err)
	assert.Equal(t, want, got, "the wrappers on PATH must still be found after the job changes directory")
	assert.DirExists(t, got)
}

func TestRunningExportsReplaysALiveDaemonsExports(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeDaemonState(t, dir, os.Getpid())
	saved := Exports{Scope: "job", Env: []string{"HTTPS_PROXY=http://127.0.0.1:4321", "NODE_EXTRA_CA_CERTS=/state/it's.pem", StateDirEnv + "=" + dir}}
	require.NoError(t, SaveExports(dir, saved))

	got, ok, err := RunningExports([]string{StateDirEnv + "=" + dir, "HTTPS_PROXY=http://127.0.0.1:4321"})

	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, saved, got)
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, ExportsFile))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}
}

func TestRunningExportsFailsWhenTheDaemonIsGone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exited := exec.Command(os.Args[0], "-test.run=^$")
	require.NoError(t, exited.Run())
	writeDaemonState(t, dir, exited.Process.Pid)
	require.NoError(t, SaveExports(dir, Exports{Scope: "job", Env: []string{"HTTPS_PROXY=http://127.0.0.1:4321"}}))

	_, ok, err := RunningExports([]string{StateDirEnv + "=" + dir, "https_proxy=http://127.0.0.1:4321"})

	assert.False(t, ok)
	require.Error(t, err)
	assert.Contains(t, err.Error(), dir)
}

func TestRunningExportsIgnoresAStateDirTheShellIsNotRoutedThrough(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeDaemonState(t, dir, os.Getpid())

	for _, environ := range [][]string{
		{StateDirEnv + "=" + dir},
		{StateDirEnv + "=" + dir, "HTTPS_PROXY=http://proxy.corp.example:3128"},
		{StateDirEnv + "=" + t.TempDir(), "HTTPS_PROXY=http://127.0.0.1:4321"},
		{"HTTPS_PROXY=http://127.0.0.1:4321"},
		{StateDirEnv + "=" + dir, "PATH=" + filepath.Join(t.TempDir(), WrappersDir)},
	} {
		_, ok, err := RunningExports(environ)
		require.NoError(t, err, environ)
		assert.False(t, ok, environ)
	}
}

func TestRunningExportsFindsTheShellThroughItsWrappers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeDaemonState(t, dir, os.Getpid())
	wrappers := filepath.Join(dir, WrappersDir)
	saved := []string{"PIP_PROXY=http://127.0.0.1:4322", "PATH=" + wrappers + string(os.PathListSeparator) + "/usr/bin"}
	require.NoError(t, SaveExports(dir, Exports{Scope: "package-managers", Env: saved}))

	got, ok, err := RunningExports([]string{StateDirEnv + "=" + dir, "PATH=/job/bin" + string(os.PathListSeparator) + wrappers})

	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, Exports{Scope: "package-managers", Env: saved[:1]}, got, "the shell keeps its own PATH")
}

func TestRunningExportsKeepsTheShellsNoProxy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		scope   string
		wrapped bool
	}{
		{scope: "job"},
		{scope: "package-managers", wrapped: true},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeDaemonState(t, dir, os.Getpid())
			routing := "HTTPS_PROXY=http://127.0.0.1:4321"
			if tc.wrapped {
				routing = "PATH=" + filepath.Join(dir, WrappersDir)
			}
			const pipProxy = "PIP_PROXY=http://127.0.0.1:4321"
			saved := []string{routing, "NO_PROXY=localhost,gitlab.example", "no_proxy=localhost,gitlab.example", pipProxy}
			require.NoError(t, SaveExports(dir, Exports{Scope: tc.scope, Env: saved}))

			got, ok, err := RunningExports([]string{
				StateDirEnv + "=" + dir, routing,
				"NO_PROXY=localhost,gitlab.example,internal.example", "no_proxy=localhost,gitlab.example,internal.example",
			})

			require.NoError(t, err)
			assert.True(t, ok)
			want := []string{routing, pipProxy}
			if tc.wrapped {
				want = want[1:]
			}
			assert.Equal(t, Exports{Scope: tc.scope, Env: want}, got, "the shell keeps the host it added to NO_PROXY")
		})
	}
}

func TestRunningExportsReportsStateItCannotRead(t *testing.T) {
	t.Parallel()
	routed := func(dir string) []string {
		return []string{StateDirEnv + "=" + dir, "HTTPS_PROXY=http://127.0.0.1:4321"}
	}

	t.Run("an address file that isn't a file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, AddrFile), 0o700))

		_, ok, err := RunningExports(routed(dir))

		assert.False(t, ok)
		require.ErrorContains(t, err, "reading the address of the Dependency Firewall proxy in "+dir)
	})

	t.Run("a pid file that isn't a file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, AddrFile), []byte("127.0.0.1:4321"), 0o600))
		require.NoError(t, os.Mkdir(filepath.Join(dir, PIDFile), 0o700))

		_, _, err := RunningExports(routed(dir))

		require.ErrorContains(t, err, "reading the pid of the Dependency Firewall proxy in "+dir)
	})

	t.Run("a pid that isn't a number", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, AddrFile), []byte("127.0.0.1:4321"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, PIDFile), []byte("12a"), 0o600))

		_, _, err := RunningExports(routed(dir))

		require.ErrorContains(t, err, "reading the pid of the Dependency Firewall proxy in "+dir)
		assert.ErrorContains(t, err, `"12a"`)
	})

	t.Run("no pid file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, AddrFile), []byte("127.0.0.1:4321"), 0o600))

		_, _, err := RunningExports(routed(dir))

		require.ErrorContains(t, err, "which is no longer running")
	})
}

func writeDaemonState(t *testing.T, dir string, pid int) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, AddrFile), []byte("127.0.0.1:4321"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, PIDFile), []byte(strconv.Itoa(pid)), 0o600))
}
