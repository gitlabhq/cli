//go:build !integration && !windows

package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitWrapped(t *testing.T) {
	t.Parallel()
	job, wrapped := SplitWrapped([]string{
		"HTTPS_PROXY=http://127.0.0.1:1", "PIP_PROXY=http://127.0.0.1:2", "NO_PROXY=localhost",
		"SSL_CERT_FILE=/ca.pem", "BUNDLE_SSL_CA_CERT=/ca.pem", "REQUESTS_CA_BUNDLE=/ca.pem",
	})
	assert.Equal(t, []string{"PIP_PROXY=http://127.0.0.1:2", "NO_PROXY=localhost", "BUNDLE_SSL_CA_CERT=/ca.pem"}, job)
	assert.Equal(t, []string{"HTTPS_PROXY=http://127.0.0.1:1", "SSL_CERT_FILE=/ca.pem", "REQUESTS_CA_BUNDLE=/ca.pem"}, wrapped)
}

// wrapperPath writes the wrappers and, after them on PATH, a stand-in for
// each wrapped executable that prints its proxy, CA file and arguments.
func wrapperPath(t *testing.T, wrapped []string) (string, string) {
	t.Helper()
	root := t.TempDir()
	wrappers := filepath.Join(root, "state", WrappersDir)
	require.NoError(t, WriteWrappers(wrappers, wrapped))
	realDir := filepath.Join(root, "realDir")
	require.NoError(t, os.MkdirAll(realDir, 0o755))
	for _, name := range WrappedCommands() {
		if name == "pipenv" {
			continue
		}
		script := "#!/bin/sh\necho \"" + name + " proxy=${HTTPS_PROXY:-unset} ca=${SSL_CERT_FILE:-unset} args=$*\"\n"
		require.NoError(t, os.WriteFile(filepath.Join(realDir, name), []byte(script), 0o755)) //nolint:gosec // the stand-in must be executable
	}
	return wrappers, realDir
}

// toolsDir holds the only system command the wrappers run, so a package
// manager installed in /usr/bin can't stand in for a missing one.
func toolsDir(t *testing.T) string {
	t.Helper()
	dirname, err := exec.LookPath("dirname")
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.Symlink(dirname, filepath.Join(dir, "dirname")))
	return dir
}

func runWrapped(t *testing.T, path, command string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = []string{"PATH=" + path}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func TestWrappersSetVariablesOnlyForDownloadCommands(t *testing.T) {
	t.Parallel()
	wrappers, realDir := wrapperPath(t, []string{"HTTPS_PROXY=http://127.0.0.1:1", "SSL_CERT_FILE=/state/it's.pem"})
	path := wrappers + ":" + realDir + ":" + toolsDir(t)
	tests := []struct {
		command string
		want    string
	}{
		{"bundle", "bundle proxy=http://127.0.0.1:1 ca=/state/it's.pem args="},
		{"bundle install --jobs 4", "bundle proxy=http://127.0.0.1:1 ca=/state/it's.pem args=install --jobs 4"},
		{"bundle exec rspec", "bundle proxy=unset ca=unset args=exec rspec"},
		{"bundle --verbose ex rspec", "bundle proxy=unset ca=unset args=--verbose ex rspec"},
		{"bundle -r 3 exec rspec", "bundle proxy=unset ca=unset args=-r 3 exec rspec"},
		{"bundle _2.4.22_ exec rspec", "bundle proxy=unset ca=unset args=_2.4.22_ exec rspec"},
		{"bundle _2.4.22_ install", "bundle proxy=http://127.0.0.1:1 ca=/state/it's.pem args=_2.4.22_ install"},
		{"bundler update rails", "bundler proxy=http://127.0.0.1:1 ca=/state/it's.pem args=update rails"},
		{"gem install rake", "gem proxy=http://127.0.0.1:1 ca=/state/it's.pem args=install rake"},
		{"uv sync", "uv proxy=http://127.0.0.1:1 ca=/state/it's.pem args=sync"},
		{"uv run pytest", "uv proxy=unset ca=unset args=run pytest"},
		{"uv --directory run sync", "uv proxy=http://127.0.0.1:1 ca=/state/it's.pem args=--directory run sync"},
		{"uvx ruff", "uvx proxy=http://127.0.0.1:1 ca=/state/it's.pem args=ruff"},
		{"twine upload dist/x.whl", "twine proxy=http://127.0.0.1:1 ca=/state/it's.pem args=upload dist/x.whl"},
		{"poetry -C app run pytest", "poetry proxy=unset ca=unset args=-C app run pytest"},
		{"poetry install", "poetry proxy=http://127.0.0.1:1 ca=/state/it's.pem args=install"},
		{"dotnet restore", "dotnet proxy=http://127.0.0.1:1 ca=/state/it's.pem args=restore"},
		{"dotnet test", "dotnet proxy=unset ca=unset args=test"},
		{"dotnet vstest Tests.dll", "dotnet proxy=unset ca=unset args=vstest Tests.dll"},
		{"dotnet bin/MyApp.dll", "dotnet proxy=unset ca=unset args=bin/MyApp.dll"},
		{"dotnet --roll-forward Major app.dll", "dotnet proxy=unset ca=unset args=--roll-forward Major app.dll"},
		{"dotnet --roll-forward Major restore", "dotnet proxy=http://127.0.0.1:1 ca=/state/it's.pem args=--roll-forward Major restore"},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			t.Parallel()
			out, err := runWrapped(t, path, tt.command)
			require.NoError(t, err, out)
			assert.Equal(t, tt.want, out)
		})
	}
}

func TestWrappersSkipThemselvesOnPath(t *testing.T) {
	t.Parallel()
	wrappers, realDir := wrapperPath(t, []string{"HTTPS_PROXY=http://127.0.0.1:1"})
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(wrappers, link))

	out, err := runWrapped(t, wrappers+":"+link+"::"+realDir+":"+toolsDir(t), "bundle install")
	require.NoError(t, err, out)
	assert.Equal(t, "bundle proxy=http://127.0.0.1:1 ca=unset args=install", out)
}

func TestWrapperFailsWhenTheCommandIsMissing(t *testing.T) {
	t.Parallel()
	wrappers, realDir := wrapperPath(t, nil)

	out, err := runWrapped(t, wrappers+":"+realDir+":"+toolsDir(t), "pipenv install")
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 127, exitErr.ExitCode())
	assert.Equal(t, "pipenv: command not found (looked up by the Dependency Firewall wrapper "+filepath.Join(wrappers, "pipenv")+")", out)
}

func TestWriteWrappersReplacesAnEarlierRun(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), WrappersDir)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stale"), nil, 0o755)) //nolint:gosec // as an earlier run left it

	require.NoError(t, WriteWrappers(dir, nil))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.ElementsMatch(t, WrappedCommands(), names)
}
