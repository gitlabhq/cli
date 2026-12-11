//go:build !integration

package login

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

func netrcFilePath(home string) string {
	return filepath.Join(home, ".netrc")
}

func TestLoginGo_CreatesFileWhenAbsent(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	path, err := loginGo(mustURL(t, "https://ar.example.com/acme/go/modules"), "tok1", "linux")
	require.NoError(t, err)
	assert.Equal(t, netrcFilePath(home), path)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "machine ar.example.com login glab password tok1\n", string(got))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// TestLoginGo_KeepsThePort pins the port in the machine name: the go command
// looks the entry up by the request's host and port, so a port-less entry
// never matches a registry on a non-default port.
func TestLoginGo_KeepsThePort(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	path, err := loginGo(mustURL(t, "https://ar.example.com:8443/acme/go/modules"), "tok1", "linux")
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "machine ar.example.com:8443 login glab password tok1\n", string(got))
}

func TestLoginGo_WritesTheFileNETRCNames(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	override := filepath.Join(t.TempDir(), "ci", "netrc")
	t.Setenv("NETRC", override)

	path, err := loginGo(mustURL(t, "https://ar.example.com/acme/go/modules"), "tok1", "linux")
	require.NoError(t, err)
	assert.Equal(t, override, path)

	_, err = os.Stat(netrcFilePath(home))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// TestLoginGo_ReplacesTheEntryForTheMachine pins that a second login replaces
// the first entry instead of appending behind it: the go command uses the
// first entry it finds for a machine, so an appended one would never be read.
func TestLoginGo_ReplacesTheEntryForTheMachine(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	registry := mustURL(t, "https://ar.example.com/acme/go/modules")

	_, err := loginGo(registry, "old", "linux")
	require.NoError(t, err)
	path, err := loginGo(registry, "new", "linux")
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "machine ar.example.com login glab password new\n", string(got))
}

// TestNetrcPath pins the file the go command reads, from
// cmd/go/internal/auth.netrcPath: NETRC on any platform, then on Windows an
// existing _netrc, then .netrc.
func TestNetrcPath(t *testing.T) {
	tests := []struct {
		name   string
		goos   string
		netrc  bool
		legacy bool
		want   func(home, netrc string) string
	}{
		{
			name: "NETRC on Linux",
			goos: "linux", netrc: true,
			want: func(_, netrc string) string { return netrc },
		},
		{
			name: "NETRC wins over an existing _netrc on Windows",
			goos: "windows", netrc: true, legacy: true,
			want: func(_, netrc string) string { return netrc },
		},
		{
			name: ".netrc on Linux",
			goos: "linux",
			want: func(home, _ string) string { return filepath.Join(home, ".netrc") },
		},
		{
			name: ".netrc on macOS, even with a _netrc",
			goos: "darwin", legacy: true,
			want: func(home, _ string) string { return filepath.Join(home, ".netrc") },
		},
		{
			name: "an existing _netrc on Windows",
			goos: "windows", legacy: true,
			want: func(home, _ string) string { return filepath.Join(home, "_netrc") },
		},
		{
			name: ".netrc on Windows without a _netrc",
			goos: "windows",
			want: func(home, _ string) string { return filepath.Join(home, ".netrc") },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			setHome(t, home)
			netrc := ""
			if tc.netrc {
				netrc = filepath.Join(t.TempDir(), "netrc")
				t.Setenv("NETRC", netrc)
			}
			if tc.legacy {
				require.NoError(t, os.WriteFile(filepath.Join(home, "_netrc"), nil, 0o600))
			}

			got, err := netrcPath(tc.goos)
			require.NoError(t, err)
			assert.Equal(t, tc.want(home, netrc), got)
		})
	}
}

// TestNetrcPath_FailsWhenWindowsCannotCheckForNetrc pins that an error other
// than "not found" from checking for _netrc fails, as it does in the go
// command, instead of writing a .netrc the go command never reads.
func TestNetrcPath_FailsWhenWindowsCannotCheckForNetrc(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on ENOTDIR, which Windows reports as not found")
	}
	// A regular file as the home directory, so checking for home/_netrc
	// fails with ENOTDIR.
	home := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.WriteFile(home, nil, 0o600))
	setHome(t, home)

	_, err := netrcPath("windows")
	require.Error(t, err)
	assert.NotErrorIs(t, err, os.ErrNotExist)
}

// TestLogin_Go_WritesTheWindowsNetrc pins that --go resolves the file for the
// platform the command runs on, so a Windows user with a _netrc gets the
// credential there.
func TestLogin_Go_WritesTheWindowsNetrc(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	legacy := filepath.Join(home, "_netrc")
	require.NoError(t, os.WriteFile(legacy, nil, 0o600))

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, _ := tokenServer(t, token, &gotBody)
	exec := tokenexchangetest.NewTestExec(t, srv, func(f cmdutils.Factory) *cobra.Command {
		return newCmd(f, "windows", defaultDNFHost(), defaultAptHost())
	})

	out, err := exec("--go --registry https://ar.example.com/acme/go/modules")

	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "to "+legacy+".")
	got, err := os.ReadFile(legacy)
	require.NoError(t, err)
	assert.Equal(t, "machine ar.example.com login glab password "+token+"\n", string(got))
}

func TestUpsertNetrcMachine(t *testing.T) {
	const entry = "machine ar.example.com login glab password new"

	tests := []struct {
		name  string
		lines []string
		want  []string
	}{
		{
			name:  "empty file",
			lines: nil,
			want:  []string{entry},
		},
		{
			name:  "other machines are kept byte for byte",
			lines: []string{"machine  gitlab.com\tlogin u password p", "# a comment"},
			want:  []string{entry, "machine  gitlab.com\tlogin u password p", "# a comment"},
		},
		{
			name:  "a comment after the machine's entry is kept",
			lines: []string{"machine ar.example.com login x password old", "# gitlab token", "machine gitlab.com login u password p"},
			want:  []string{entry, "# gitlab token", "machine gitlab.com login u password p"},
		},
		{
			name:  "an entry spread over several lines is removed",
			lines: []string{"machine ar.example.com", "  login x", "  password old", "machine gitlab.com login u password p"},
			want:  []string{entry, "machine gitlab.com login u password p"},
		},
		{
			name:  "an entry sharing a line keeps its neighbour",
			lines: []string{"machine gitlab.com login u password p machine ar.example.com login x password old"},
			want:  []string{entry, "machine gitlab.com login u password p"},
		},
		{
			name:  "every entry for the machine is removed",
			lines: []string{"machine ar.example.com login x password a", "machine ar.example.com login x password b"},
			want:  []string{entry},
		},
		{
			name:  "a host that only starts with the machine is not matched",
			lines: []string{"machine ar.example.com.evil.test login x password p", "machine ar.example.com:8443 login x password p"},
			want:  []string{entry, "machine ar.example.com.evil.test login x password p", "machine ar.example.com:8443 login x password p"},
		},
		{
			name:  "the entry goes before default, which ends curl's search",
			lines: []string{"machine gitlab.com login u password p", "default login anonymous password me@example.com"},
			want:  []string{entry, "machine gitlab.com login u password p", "default login anonymous password me@example.com"},
		},
		{
			name:  "an entry after a default the go command reads past is removed",
			lines: []string{"default login anonymous password x", "machine ar.example.com login x password old"},
			want:  []string{entry, "default login anonymous password x"},
		},
		{
			name:  "lines after the default that ends the go command's search are left alone",
			lines: []string{"default", "machine ar.example.com login x password old"},
			want:  []string{entry, "default", "machine ar.example.com login x password old"},
		},
		{
			name:  "an entry before default on the same line is removed",
			lines: []string{"machine ar.example.com login x password old default login a password b"},
			want:  []string{entry, "default login a password b"},
		},
		{
			name:  "a password on the line after a curl default stays",
			lines: []string{"machine gitlab.com login u password p", "machine ar.example.com login x password old", "default login anonymous", "password guest@example.com"},
			want:  []string{entry, "machine gitlab.com login u password p", "default login anonymous", "password guest@example.com"},
		},
		{
			name:  "a password after a default is removed when it would complete an open entry",
			lines: []string{"machine gitlab.com login u", "machine ar.example.com login x", "default y password b"},
			want:  []string{entry, "machine gitlab.com login u", "default y"},
		},
		{
			name:  "a macro body that looks like an entry is not touched",
			lines: []string{"machine gitlab.com login u password p macdef init", "machine ar.example.com login x password old", "", "machine other.test login u password p"},
			want:  []string{entry, "machine gitlab.com login u password p macdef init", "machine ar.example.com login x password old", "", "machine other.test login u password p"},
		},
		{
			name:  "a macro in the machine's entry stays a macro",
			lines: []string{"machine ar.example.com login x password old macdef init", "machine gitlab.com login u password p", ""},
			want:  []string{entry, "macdef init", "machine gitlab.com login u password p", ""},
		},
		{
			name:  "a file ending inside a macro is kept",
			lines: []string{"machine gitlab.com login u password p macdef init", "cd /pub"},
			want:  []string{entry, "machine gitlab.com login u password p macdef init", "cd /pub"},
		},
		{
			name:  "an entry inside a # line is removed",
			lines: []string{"# old machine ar.example.com login glab password OLD"},
			want:  []string{entry, "# old"},
		},
		{
			name:  "a machine inside a # line ends the machine's entry",
			lines: []string{"machine ar.example.com login x password old", "# see machine gitlab.com", "login u password p"},
			want:  []string{entry, "# see machine gitlab.com", "login u password p"},
		},
		{
			name:  "a # line ending in default ends the go command's search",
			lines: []string{"machine gitlab.com login u password p", "# the default", "machine ar.example.com login x password old"},
			want:  []string{entry, "machine gitlab.com login u password p", "# the default", "machine ar.example.com login x password old"},
		},
		{
			name:  "a # line holding macdef starts a macro",
			lines: []string{"machine gitlab.com login u password p", "# no macdef here", "machine ar.example.com login x password old", ""},
			want:  []string{entry, "machine gitlab.com login u password p", "# no macdef here", "machine ar.example.com login x password old", ""},
		},
		{
			name:  "an entry split by a default on its last line is kept",
			lines: []string{"machine gitlab.com login u", "password p default"},
			want:  []string{entry, "machine gitlab.com login u", "password p default"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := upsertNetrcMachine(tc.lines, "ar.example.com", entry)
			assert.Equal(t, tc.want, got)

			want := goNetrcCredentials(tc.lines)
			want["ar.example.com"] = netrcLine{machine: "ar.example.com", login: "glab", password: "new"}
			assert.Equal(t, want, goNetrcCredentials(got), "credentials the go command reads")
		})
	}
}

// goNetrcCredentials returns the credential the go command uses for each
// machine in lines, joined the way upsertLines writes them: the first entry
// for a machine wins.
func goNetrcCredentials(lines []string) map[string]netrcLine {
	creds := map[string]netrcLine{}
	for _, l := range parseNetrc(strings.Join(lines, "\n") + "\n") {
		if _, ok := creds[l.machine]; !ok {
			creds[l.machine] = l
		}
	}
	return creds
}

func TestLogin_Go_RegistryMustUseHTTPS(t *testing.T) {
	srv, count := tokenexchangetest.NewTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to fake server: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	})
	exec := newWriterTestExec(t, srv)

	_, err := exec("--go --registry http://ar.example.com/acme/go/modules")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be an https URL when using --go")
	assert.EqualValues(t, 0, count.Load())
}

func TestLogin_Go_SuccessMessageNamesTheGoEnvironment(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
	var gotBody wireRequest
	srv, _ := tokenServer(t, token, &gotBody)
	exec := newWriterTestExec(t, srv)

	out, err := exec("--go --registry https://ar.example.com:8443/acme/go/modules/")

	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "Wrote a Go credential for ar.example.com:8443 to "+netrcFilePath(home)+".")
	assert.Contains(t, out.OutBuf.String(), "GOPROXY=https://ar.example.com:8443/acme/go/modules,direct")
	assert.Contains(t, out.OutBuf.String(), "GONOPROXY=none")
	assert.Contains(t, out.OutBuf.String(), "GONOSUMDB")
}
