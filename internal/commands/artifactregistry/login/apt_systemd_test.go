//go:build !integration

package login

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

func TestLogin_Apt_PrintsTheSystemdUnits(t *testing.T) {
	exec, _, _ := aptExec(t, aptToken(t), "linux")

	out, err := exec("--apt --registry " + aptRegistry + " --duration 2h --hostname gitlab.example.com")
	require.NoError(t, err)

	stdout := out.OutBuf.String()
	assert.Contains(t, stdout, "# /etc/systemd/system/glab-apt-apt-internal.service\n")
	assert.Contains(t, stdout, "# /etc/systemd/system/glab-apt-apt-internal.timer\n")
	assert.Contains(t, stdout, "systemctl enable --now glab-apt-apt-internal.timer")
	assert.Contains(t, stdout, "ExecStart=/usr/bin/glab artifact-registry login --apt --registry "+aptRegistry+" --duration 2h0m0s --hostname gitlab.example.com\n")
	assert.Contains(t, stdout, "OnBootSec=1min\nOnUnitActiveSec=40min\nOnCalendar=*-*-* *:0/40:00\nPersistent=true\nAccuracySec=1s\n")
	assert.Contains(t, stdout, "TimeoutStartSec=5min\nRestart=on-failure\nRestartSec=30s\n")
	assert.Contains(t, stdout, "After=network-online.target\nStartLimitIntervalSec=40min\nStartLimitBurst=5\n", "without a start limit, Restart= retries a failure that cannot clear every 30 seconds")
	assert.Contains(t, stdout, "needs systemd 244 or later", "older systemd refuses Restart= in a oneshot service")
	assert.Contains(t, stdout, "WantedBy=timers.target\n")
	assert.Contains(t, stdout, "Environment=\"GITLAB_HOST=gitlab.example.com\"\n", "an environment token resolves only for a host config.IsTrustedHost accepts")
	assert.Contains(t, stdout, "Do not put the token in the unit itself: unit files are world-readable.\n")
}

// TestLogin_Apt_UnitPinsTheConfigDirectory guards the service against starting
// with no HOME: glab would then look for root's credential under /.
func TestLogin_Apt_UnitPinsTheConfigDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", dir)
	exec, _, _ := aptExec(t, aptToken(t), "linux")

	out, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	assert.Contains(t, out.OutBuf.String(), "Environment=\"GLAB_CONFIG_DIR="+dir+"\"\n")
}

// TestLogin_Apt_UnitPinsTheResolvedHost guards the service against picking a
// different default host: it runs from / with none of GITLAB_HOST, the
// config's host, or a git remote that this login may have used.
func TestLogin_Apt_UnitPinsTheResolvedHost(t *testing.T) {
	exec, _, _ := aptExec(t, aptToken(t), "linux", cmdtest.WithDefaultHostname("gitlab.example.com:8443"))

	out, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	stdout := out.OutBuf.String()
	assert.Contains(t, stdout, "ExecStart=/usr/bin/glab artifact-registry login --apt --registry "+aptRegistry+" --duration 15m0s\n")
	assert.Contains(t, stdout, "Environment=\"GITLAB_HOST=gitlab.example.com:8443\"\n")
	assert.Contains(t, stdout, "OnUnitActiveSec=5min\n", "the default 15m duration refreshes every 5 minutes")
}

// TestLogin_Apt_NamesWhereTheTimerFindsItsToken guards the printed text against
// promising a refresh that fails: only a token in config.yml or in an
// EnvironmentFile= reaches a system service.
func TestLogin_Apt_NamesWhereTheTimerFindsItsToken(t *testing.T) {
	stored := "hosts:\n  gitlab.com:\n    token: glpat-stored\n"
	keyringConfig := "hosts:\n  gitlab.com:\n    use_keyring: \"true\"\n"
	for _, tc := range []struct {
		name      string
		config    string
		writeFile bool
		env       string
		keyring   bool
		want      string
	}{
		{name: "stored in config.yml", config: stored, writeFile: true, want: "It reads the GitLab token stored in "},
		{name: "config.yml missing", config: stored, want: "No GitLab token is stored in "},
		{name: "nothing stored", config: "hosts:\n  gitlab.com:\n    api_protocol: https\n", writeFile: true, want: "No GitLab token is stored in "},
		{name: "GITLAB_TOKEN", writeFile: true, env: "glpat-env", want: "from GITLAB_TOKEN, which the timer cannot see"},
		{name: "GITLAB_TOKEN and a stored token", config: stored, writeFile: true, env: "glpat-env", want: "config.yml, not the GITLAB_TOKEN this login used"},
		{name: "keyring", config: keyringConfig, writeFile: true, keyring: true, want: "stored for this host is in the operating system keyring"},
		{name: "keyring and GITLAB_TOKEN", config: keyringConfig, writeFile: true, keyring: true, env: "glpat-env", want: "stored for this host is in the operating system keyring"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("GLAB_CONFIG_DIR", dir)
			if tc.writeFile {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yml"), []byte(tc.config), 0o600))
			}
			if tc.env != "" {
				t.Setenv("GITLAB_TOKEN", tc.env)
			}
			if tc.keyring {
				require.NoError(t, keyring.Set("glab:gitlab.com:token", "", "glpat-keyring"))
				t.Cleanup(func() { _ = keyring.Delete("glab:gitlab.com:token", "") })
			}
			exec, _, _ := aptExec(t, aptToken(t), "linux", cmdtest.WithConfig(config.NewFromString(tc.config)))

			out, err := exec("--apt --registry " + aptRegistry)
			require.NoError(t, err)

			assert.Contains(t, out.OutBuf.String(), tc.want)
		})
	}
}

func TestLogin_Apt_WarnsWhenAnotherUserCanChangeWhatTheTimerRuns(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", configDir)
	parent := filepath.Dir(configDir)
	for _, tc := range []struct {
		name     string
		bad      []string
		want     string
		wantSeen map[string]bool
	}{
		{
			name: "config directory",
			bad:  []string{configDir},
			want: "trusts " + configDir + ", but it is owned by uid 1000. A process running as that user could then run code as root on the next refresh. Make the path root-owned, or log in with sudo without -E.",
		},
		{
			name:     "root-owned config directory in a caller-owned parent",
			bad:      []string{parent, filepath.Dir(parent)},
			want:     "trusts " + parent + ", but it is owned by uid 1000.",
			wantSeen: map[string]bool{configDir: false, parent: true},
		},
		{
			name: "executable directory",
			bad:  []string{"/home/alice/go/bin", "/home/alice"},
			want: "trusts /home/alice/go/bin, but it is owned by uid 1000. A process running as that user could then run code as root on the next refresh. Make the path root-owned, or run a glab installed in a root-owned directory such as /usr/local/bin.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "etc", "apt"), 0o755))
			key := testKey(t, 0)
			token := aptToken(t)
			registry := &fakeRegistry{token: token, primary: fingerprintOf(key), keyASC: armorKeys(t, key)}
			srv, _ := tokenServer(t, token, &wireRequest{})
			seen := map[string]bool{}
			exec := tokenexchangetest.NewTestExec(t, srv, func(f cmdutils.Factory) *cobra.Command {
				return newCmd(f, "linux", defaultDNFHost(), aptHost{
					aptRoot:            root,
					registryHTTPClient: registry.client(t),
					executable:         func() (string, error) { return "/home/alice/go/bin/glab", nil },
					rootOnlyWritable: func(path string, parent bool) (string, error) {
						seen[path] = parent
						if slices.Contains(tc.bad, path) {
							return "it is owned by uid 1000", nil
						}
						return "", nil
					},
				})
			}, aptTerminal(t))

			out, err := exec("--apt --registry " + aptRegistry)
			require.NoError(t, err, "the warning must not fail a login that wrote its credential")
			assert.Contains(t, out.ErrBuf.String(), tc.want)
			assert.Equal(t, 1, strings.Count(out.ErrBuf.String(), "The timer runs as root"), "a path and its parents warn once, at the first problem")
			for path, parent := range tc.wantSeen {
				assert.Contains(t, seen, path)
				assert.Equal(t, parent, seen[path], "parent flag for %s", path)
			}
			assert.Contains(t, seen, "/", "the walk reaches /")
		})
	}
}

func TestLogin_Apt_ExecStartFallsBackToABareGlab(t *testing.T) {
	t.Setenv("GLAB_DEBUG", "true")
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc", "apt"), 0o755))
	key := testKey(t, 0)
	token := aptToken(t)
	registry := &fakeRegistry{token: token, primary: fingerprintOf(key), keyASC: armorKeys(t, key)}
	srv, _ := tokenServer(t, token, &wireRequest{})
	exec := tokenexchangetest.NewTestExec(t, srv, func(f cmdutils.Factory) *cobra.Command {
		return newCmd(f, "linux", defaultDNFHost(), aptHost{
			aptRoot:            root,
			executable:         func() (string, error) { return "", errors.New("no /proc") },
			rootOnlyWritable:   rootOwned,
			registryHTTPClient: registry.client(t),
		})
	}, aptTerminal(t))

	out, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err, "a login that wrote its credential must not fail on the printed unit")
	assert.Contains(t, out.OutBuf.String(), "ExecStart=glab artifact-registry login")
	assert.Contains(t, logged.String(), "no /proc", "GLAB_DEBUG says why the unit holds a bare glab")
}

func TestSystemdQuote(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{in: "/usr/bin/glab", want: "/usr/bin/glab"},
		{in: "https://ar.example.com:8443/acme/debian/apt-internal", want: "https://ar.example.com:8443/acme/debian/apt-internal"},
		{in: "/opt/my tools/glab", want: `"/opt/my tools/glab"`},
		{in: "/opt/100%/glab", want: `"/opt/100%%/glab"`},
		{in: "/opt/$HOME/glab", want: `"/opt/$$HOME/glab"`},
		{in: `/opt/a"b\c`, want: `"/opt/a\"b\\c"`},
		{in: "", want: `""`},
		{in: "/opt/a\nb/glab", want: `"/opt/a\nb/glab"`},
		{in: "/opt/a\\\nb/glab", want: `"/opt/a\\\nb/glab"`},
	} {
		assert.Equal(t, tc.want, systemdQuote(tc.in), tc.in)
	}
}

// TestSystemdEnvironment pins that '$' stays single: Environment= does not
// expand variables, so a doubled '$' would reach glab doubled.
func TestSystemdEnvironment(t *testing.T) {
	assert.Equal(t, `"GLAB_CONFIG_DIR=/root/.config/glab-cli"`, systemdEnvironment("GLAB_CONFIG_DIR", "/root/.config/glab-cli"))
	assert.Equal(t, `"GLAB_CONFIG_DIR=/opt/$x/100%%/a\"b"`, systemdEnvironment("GLAB_CONFIG_DIR", `/opt/$x/100%/a"b`))
}

func TestSystemdTimespan(t *testing.T) {
	assert.Equal(t, "1h", systemdTimespan(time.Hour))
	assert.Equal(t, "6h", systemdTimespan(6*time.Hour))
	assert.Equal(t, "90min", systemdTimespan(90*time.Minute))
	assert.Equal(t, "450s", systemdTimespan(450*time.Second))
}

// TestLogin_Apt_PrintsTheSetupOnlyToAPerson guards the journal: the timer
// re-runs this login, so a refresh must not print the setup text again.
func TestLogin_Apt_PrintsTheSetupOnlyToAPerson(t *testing.T) {
	for _, tc := range []struct {
		name         string
		tty          bool
		invocationID string
		wantSetup    bool
	}{
		{name: "terminal", tty: true, wantSetup: true},
		{name: "terminal under systemd", tty: true, invocationID: "0123abcd"},
		{name: "not a terminal", tty: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec, root, _ := aptExec(t, aptToken(t), "linux", func(f *cmdtest.Factory) { f.IOStub.IsaTTY = tc.tty })
			t.Setenv("INVOCATION_ID", tc.invocationID)

			out, err := exec("--apt --registry " + aptRegistry)
			require.NoError(t, err)

			stdout := out.OutBuf.String()
			assert.FileExists(t, authConfPath(root))
			assert.Contains(t, stdout, "Wrote the apt credential")
			for _, setup := range []string{"Types: deb\n", "# /etc/systemd/system/glab-apt-apt-internal.timer\n"} {
				if tc.wantSetup {
					assert.Contains(t, stdout, setup)
				} else {
					assert.NotContains(t, stdout, setup)
				}
			}
		})
	}
}

// TestSystemdCalendar pins that the calendar trigger never fires later than
// the monotonic one: a step that does not divide its unit restarts early.
func TestSystemdCalendar(t *testing.T) {
	assert.Equal(t, "*-*-* *:0/5:00", systemdCalendar(5*time.Minute))
	assert.Equal(t, "*-*-* *:0/7:00", systemdCalendar(450*time.Second))
	assert.Equal(t, "*-*-* *:*:0/20", systemdCalendar(20*time.Second))
	assert.Equal(t, "*-*-* 0/1:00:00", systemdCalendar(90*time.Minute))
	assert.Equal(t, "*-*-* 0/4:00:00", systemdCalendar(4*time.Hour))
}

func TestAptRefreshInterval(t *testing.T) {
	assert.Equal(t, 5*time.Minute, aptRefreshInterval(15*time.Minute))
	assert.Equal(t, 40*time.Minute, aptRefreshInterval(2*time.Hour))
	assert.Equal(t, 4*time.Hour, aptRefreshInterval(12*time.Hour))
	assert.Equal(t, time.Second, aptRefreshInterval(time.Second), "the shortest duration still gives systemd a nonzero interval")
}

func TestGlabExecutable_IsAbsolute(t *testing.T) {
	path, err := glabExecutable()
	require.NoError(t, err)
	assert.True(t, filepath.IsAbs(path), path)
}

// TestGlabExecutable_KeepsTheSymlink guards ExecStart against a versioned
// path that an upgrade deletes: os.Executable resolves the link on Linux.
func TestGlabExecutable_KeepsTheSymlink(t *testing.T) {
	target, err := os.Executable()
	require.NoError(t, err)
	link := filepath.Join(t.TempDir(), "glab")
	require.NoError(t, os.Symlink(target, link))
	args := os.Args
	os.Args = append([]string{link}, args[1:]...)
	t.Cleanup(func() { os.Args = args })

	path, err := glabExecutable()
	require.NoError(t, err)
	assert.Equal(t, link, path)
}

func TestGlabExecutable_LogsAMissedPathLookup(t *testing.T) {
	t.Setenv("GLAB_DEBUG", "true")
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	args := os.Args
	os.Args = append([]string{filepath.Join(t.TempDir(), "missing-glab")}, args[1:]...)
	t.Cleanup(func() { os.Args = args })

	want, err := os.Executable()
	require.NoError(t, err)
	path, err := glabExecutable()
	require.NoError(t, err)
	assert.Equal(t, want, path)
	assert.Contains(t, logged.String(), "missing-glab in PATH")
}
