//go:build !integration

package fallbacksync

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/claudehooks"
	"gitlab.com/gitlab-org/cli/internal/commands/govern/internal/opencodeplugin"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestUnits_Darwin(t *testing.T) {
	t.Parallel()

	units, err := Units("darwin", "/home/me", Job{GlabPath: "/opt/homebrew/bin/glab", ConfigDir: "/home/me/.config/glab-cli"})
	require.NoError(t, err)
	require.Len(t, units, 1)

	assert.Equal(t, "/home/me/Library/LaunchAgents/com.gitlab.glab-govern-audit-sync.plist", units[0].Path)
	assert.Equal(t, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.gitlab.glab-govern-audit-sync</string>
    <key>ProgramArguments</key>
    <array>
        <string>/opt/homebrew/bin/glab</string>
        <string>minder</string>
        <string>audit</string>
        <string>sync</string>
        <string>--all</string>
        <string>--silent</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>GLAB_CONFIG_DIR</key>
        <string>/home/me/.config/glab-cli</string>
    </dict>
    <key>StartInterval</key>
    <integer>1800</integer>
    <key>RunAtLoad</key>
    <false/>
</dict>
</plist>
`, units[0].Content)
}

func TestUnits_Linux(t *testing.T) {
	t.Parallel()

	units, err := Units("linux", "/home/me", Job{GlabPath: "/home/me/.local/share/mise/shims/glab", ConfigDir: "/home/me/.config/glab-cli"})
	require.NoError(t, err)
	require.Len(t, units, 2)

	assert.Equal(t, "/home/me/.config/systemd/user/glab-govern-audit-sync.service", units[0].Path)
	assert.Equal(t, `[Unit]
Description=GitLab AI agent governance fallback sync

[Service]
Type=oneshot
Environment="GLAB_CONFIG_DIR=/home/me/.config/glab-cli"
ExecStart="/home/me/.local/share/mise/shims/glab" minder audit sync --all --silent
`, units[0].Content)

	assert.Equal(t, "/home/me/.config/systemd/user/glab-govern-audit-sync.timer", units[1].Path)
	assert.Equal(t, `[Unit]
Description=GitLab AI agent governance fallback sync timer

[Timer]
OnBootSec=5min
OnUnitActiveSec=30min

[Install]
WantedBy=timers.target
`, units[1].Content)
}

func TestUnits_ClaudeConfigDir(t *testing.T) {
	t.Parallel()

	job := Job{GlabPath: "/usr/bin/glab", ConfigDir: "/home/me/.config/glab-cli", ClaudeConfigDir: `/home/me/claude 50%/"a&b"`}

	units, err := Units("darwin", "/home/me", job)
	require.NoError(t, err)
	assert.Contains(t, units[0].Content, `        <key>GLAB_CONFIG_DIR</key>
        <string>/home/me/.config/glab-cli</string>
        <key>CLAUDE_CONFIG_DIR</key>
        <string>/home/me/claude 50%/&#34;a&amp;b&#34;</string>
    </dict>`)

	units, err = Units("linux", "/home/me", job)
	require.NoError(t, err)
	assert.Contains(t, units[0].Content, `Environment="GLAB_CONFIG_DIR=/home/me/.config/glab-cli"
Environment="CLAUDE_CONFIG_DIR=/home/me/claude 50%%/\"a&b\""
ExecStart="/usr/bin/glab" minder audit sync --all --silent
`)

	for _, goos := range []string{"darwin", "linux"} {
		units, err := Units(goos, "/home/me", Job{GlabPath: "/usr/bin/glab"})
		require.NoError(t, err)
		assert.NotContains(t, units[0].Content, "CLAUDE_CONFIG_DIR", "%s: an unset CLAUDE_CONFIG_DIR is not passed", goos)
	}
}

func TestUnits_RefusesControlCharacters(t *testing.T) {
	t.Parallel()

	for _, goos := range []string{"darwin", "linux"} {
		_, err := Units(goos, "/home/me", Job{GlabPath: "/usr/bin/glab", ClaudeConfigDir: "/home/me/cc\nExecStartPre=/bin/evil"})
		require.ErrorContains(t, err, "control character", goos)
	}
	for _, goos := range []string{"darwin", "linux"} {
		_, err := Units(goos, "/home/me", Job{GlabPath: "/usr/bin/glab", ClaudeConfigDir: "/home/me/cc\xff"})
		require.ErrorContains(t, err, "invalid UTF-8", goos)
	}
}

func TestInstalledClaudeConfigDir_RoundTrip(t *testing.T) {
	t.Parallel()

	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			_, err := InstalledClaudeConfigDir(t.Context(), nil, goos, home)
			require.ErrorIs(t, err, ErrNotInstalled)

			for _, dir := range []string{`/odd path/100%/%h/a&b/"q"\x/cc`, ""} {
				units, err := Units(goos, home, Job{GlabPath: "/usr/bin/glab", ConfigDir: "/cfg", ClaudeConfigDir: dir})
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(filepath.Dir(units[0].Path), 0o755))
				require.NoError(t, os.WriteFile(units[0].Path, []byte(units[0].Content), 0o644))

				got, err := InstalledClaudeConfigDir(t.Context(), nil, goos, home)
				require.NoError(t, err)
				assert.Equal(t, dir, got)
			}
		})
	}
}

func TestUnits_Unsupported(t *testing.T) {
	t.Parallel()

	_, err := Units("windows", `C:\Users\me`, Job{GlabPath: `C:\glab.exe`})
	require.ErrorIs(t, err, ErrUnsupportedOS)
}

func TestInstalledBinary_RoundTrip(t *testing.T) {
	t.Parallel()

	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			glab := `/odd path/100%/a&b/"q"\x/glab`

			units, err := Units(goos, home, Job{GlabPath: glab, ConfigDir: `/cfg/50%/"x"`})
			require.NoError(t, err)
			for _, u := range units {
				require.NoError(t, os.MkdirAll(filepath.Dir(u.Path), 0o755))
				require.NoError(t, os.WriteFile(u.Path, []byte(u.Content), 0o644))
			}

			got, err := ReadInstalled(goos, home)
			require.NoError(t, err)
			assert.Equal(t, glab, got.GlabPath)
		})
	}
}

// systemd expands $VAR and ${VAR} in the arguments of ExecStart, even
// within quotes, but not in its executable or in Environment=.
func TestUnits_SystemdDollar(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	job := Job{GlabPath: "/opt/$HOME/${USER}/glab", ConfigDir: "/cfg/$x", ClaudeConfigDir: "/cc/$y"}

	units, err := Units("linux", home, job)
	require.NoError(t, err)
	assert.Contains(t, units[0].Content, `ExecStart="/opt/$HOME/${USER}/glab" minder audit sync --all --silent`)
	assert.Contains(t, units[0].Content, `Environment="GLAB_CONFIG_DIR=/cfg/$x"`)
	assert.Contains(t, units[0].Content, `Environment="CLAUDE_CONFIG_DIR=/cc/$y"`)

	for _, u := range units {
		require.NoError(t, os.MkdirAll(filepath.Dir(u.Path), 0o755))
		require.NoError(t, os.WriteFile(u.Path, []byte(u.Content), 0o644))
	}
	got, err := ReadInstalled("linux", home)
	require.NoError(t, err)
	assert.Equal(t, job.GlabPath, got.GlabPath)
	dir, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
	require.NoError(t, err)
	assert.Equal(t, job.ClaudeConfigDir, dir)
}

// writeSystemdService writes the service to ~/.config/systemd/user, and
// dropIns, by name, to its own drop-in directory.
func writeSystemdService(t *testing.T, home, service string, dropIns map[string]string) {
	t.Helper()
	dir := filepath.Join(systemdDir(home), systemdServiceName+".d")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(systemdDir(home), systemdServiceName), []byte(service), 0o644))
	for name, content := range dropIns {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
}

// A job edited by hand, for example with systemctl --user edit, gives the
// value systemd runs it with.
func TestInstalledClaudeConfigDir_SystemdSettings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		service string
		dropIns map[string]string
		want    string
	}{
		{name: "unquoted, after whitespace", service: "[Service]\n  Environment=CLAUDE_CONFIG_DIR=/x\n", want: "/x"},
		{name: "several assignments on one line", service: "[Service]\nEnvironment=\"A=1 2\" \"CLAUDE_CONFIG_DIR=/my cc\" B=3\n", want: "/my cc"},
		{name: "the last assignment wins", service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/first\nEnvironment=\"CLAUDE_CONFIG_DIR=/second\"\n", want: "/second"},
		{name: "outside [Service]", service: "[Unit]\nEnvironment=CLAUDE_CONFIG_DIR=/x\n[Service]\nType=oneshot\n", want: ""},
		{name: "comments", service: "[Service]\n# Environment=CLAUDE_CONFIG_DIR=/x\n; Environment=CLAUDE_CONFIG_DIR=/y\n", want: ""},
		{name: "the escapes and %% that systemd.Quote writes", service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/a \\\"b\\\"/c\\\\/100%%/%%h\"\n", want: `/a "b"/c\/100%/%h`},
		{
			name:    "a drop-in overrides the unit",
			service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n",
			dropIns: map[string]string{"override.conf": "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/override\n"},
			want:    "/override",
		},
		{
			name:    "drop-ins apply in name order",
			service: "[Service]\n",
			dropIns: map[string]string{"20-b.conf": "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/b\n", "10-a.conf": "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/a\n"},
			want:    "/b",
		},
		{
			name:    "a hidden drop-in, or a file that is not one",
			service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n",
			dropIns: map[string]string{".override.conf": "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/hidden\n", "override.conf.bak": "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/backup\n"},
			want:    "/unit",
		},
		{
			name:    "an empty Environment= clears it",
			service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n",
			dropIns: map[string]string{"override.conf": "[Service]\nEnvironment=\n"},
			want:    "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeSystemdService(t, home, tc.service, tc.dropIns)

			got, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Anything else in the service or its drop-ins gives an error, so that glab
// makes no claim about it: syntax that systemd.Quote does not write, and
// settings other than Environment= that can change the environment.
func TestInstalledClaudeConfigDir_SystemdSettingsGlabDoesNotRead(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct{ service, dropIn, wantErr string }{
		"a C escape":                                  {service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/x\\x20y\"\n", wantErr: "has an escape that glab does not read"},
		"a backslash outside quotes":                  {service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/x\\sy\n", wantErr: "quote or backslash outside double quotes"},
		"single quotes":                               {service: "[Service]\nEnvironment='CLAUDE_CONFIG_DIR=/x'\n", wantErr: "quote or backslash outside double quotes"},
		"a quote in the middle of a word":             {service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=\"/my cc\"/x\n", wantErr: "quote or backslash outside double quotes"},
		"a word that goes on after its closing quote": {service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/my cc\"/x\n", wantErr: "goes on after its closing quote"},
		"an unterminated quote":                       {service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/x\n", wantErr: "unterminated quote"},
		"a specifier":                                 {service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=%h/cc\n", wantErr: `"CLAUDE_CONFIG_DIR=%h/cc" uses a systemd specifier other than %%`},
		"a specifier in an absolute path":             {service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/srv/%u/cc\n", wantErr: "uses a systemd specifier other than %%"},
		"a specifier in a drop-in":                    {service: "[Service]\n", dropIn: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=%t/cc\"\n", wantErr: "uses a systemd specifier other than %%"},
		"a percent sign at the end":                   {service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/cc/%%%\"\n", wantErr: "uses a systemd specifier other than %%"},
		"a control character":                         {service: "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/x\x01\"\n", wantErr: "is not valid text"},
		"a continued line":                            {service: "[Service]\nEnvironment=GLAB_CONFIG_DIR=/cfg \\\n  CLAUDE_CONFIG_DIR=/continued\n", wantErr: "continues on the next"},
		"a line that is not a setting":                {service: "[Service]\n.include /etc/other.service\n", wantErr: "is not a setting"},
		"an invalid section header":                   {service: "[Service\nEnvironment=CLAUDE_CONFIG_DIR=/x\n", wantErr: "invalid section header"},
		"a carriage return in the line":               {service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/x\rEnvironment=CLAUDE_CONFIG_DIR=/y\n", wantErr: "carriage return"},
		"an environment file in a drop-in":            {service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/x\n", dropIn: "[Service]\nEnvironmentFile=-/home/u/job.env\n", wantErr: "EnvironmentFile= in the service"},
		"an unset variable":                           {service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/x\nUnsetEnvironment=CLAUDE_CONFIG_DIR\n", wantErr: "UnsetEnvironment= in the service"},
		"an empty setting that glab does not read":    {service: "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/x\nUnsetEnvironment=\n", wantErr: "UnsetEnvironment= in the service"},
		"a variable from the manager":                 {service: "[Service]\nPassEnvironment=CLAUDE_CONFIG_DIR\n", wantErr: "PassEnvironment= in the service"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			dropIns := map[string]string{}
			if tc.dropIn != "" {
				dropIns["override.conf"] = tc.dropIn
			}
			writeSystemdService(t, home, tc.service, dropIns)

			_, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// Without systemctl, glab refuses a service that anything in ~/.config/systemd
// besides its unit file and own drop-ins can change, as systemd applies those
// too. It reads nothing outside ~/.config, such as ~/.local/share or /etc.
func TestInstalledClaudeConfigDir_SystemdDropInsElsewhere(t *testing.T) {
	t.Parallel()
	const elsewhere = "[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/elsewhere\n"
	user := filepath.Join(".config", "systemd", "user")
	control := filepath.Join(".config", "systemd", "user.control")

	for _, tc := range []struct {
		file, refused string
		shared        bool
	}{
		{file: filepath.Join(user, "service.d", "override.conf"), refused: filepath.Join(user, "service.d"), shared: true},
		{file: filepath.Join(user, "glab-.service.d", "override.conf"), refused: filepath.Join(user, "glab-.service.d"), shared: true},
		{file: filepath.Join(user, "glab-govern-.service.d", "override.conf"), refused: filepath.Join(user, "glab-govern-.service.d"), shared: true},
		{file: filepath.Join(user, "glab-govern-audit-.service.d", "override.conf"), refused: filepath.Join(user, "glab-govern-audit-.service.d"), shared: true},
		{file: filepath.Join(control, systemdServiceName), refused: filepath.Join(control, systemdServiceName)},
		{file: filepath.Join(control, systemdServiceName+".d", "50-x.conf"), refused: filepath.Join(control, systemdServiceName+".d")},
		{file: filepath.Join(control, "service.d", "override.conf"), refused: filepath.Join(control, "service.d"), shared: true},
		{file: filepath.Join(control, "glab-govern-.service.d", "override.conf"), refused: filepath.Join(control, "glab-govern-.service.d"), shared: true},
	} {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeSystemdService(t, home, "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n", nil)
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(home, tc.file)), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(home, tc.file), []byte(elsewhere), 0o644))

			_, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
			var override *OverrideError
			require.ErrorAs(t, err, &override)
			assert.Equal(t, filepath.Join(home, tc.refused), override.Path)
			assert.Equal(t, filepath.Join(systemdDir(home), systemdServiceName), override.Unit)
			assert.Equal(t, tc.shared, override.Shared)
		})
	}

	t.Run("an empty drop-in directory", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		writeSystemdService(t, home, "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n", nil)
		require.NoError(t, os.MkdirAll(filepath.Join(home, user, "service.d"), 0o755))

		_, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
		require.ErrorContains(t, err, "service.d can change the job")
	})

	t.Run("a file in place of user.control", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		writeSystemdService(t, home, "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n", nil)
		require.NoError(t, os.WriteFile(filepath.Join(home, control), nil, 0o644))

		got, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
		require.NoError(t, err)
		assert.Equal(t, "/unit", got)
	})

	t.Run("a user.control that glab cannot search", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a directory that can't be searched")
		}
		t.Parallel()
		home := t.TempDir()
		writeSystemdService(t, home, "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n", nil)
		dir := filepath.Join(home, control)
		require.NoError(t, os.Mkdir(dir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

		_, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
		require.ErrorIs(t, err, fs.ErrPermission)
	})

	t.Run("outside ~/.config", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		writeSystemdService(t, home, "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n", nil)
		path := filepath.Join(home, ".local", "share", "systemd", "user", systemdServiceName+".d", "override.conf")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(elsewhere), 0o644))

		got, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
		require.NoError(t, err)
		assert.Equal(t, "/unit", got)
	})
}

// Like systemd, glab skips a drop-in that is not a regular file. A file in
// place of the drop-in directory gives an error.
func TestInstalledClaudeConfigDir_SystemdDropInsThatAreNotFiles(t *testing.T) {
	t.Parallel()
	const service = "[Service]\nEnvironment=\"CLAUDE_CONFIG_DIR=/unit\"\n"

	for name, add := range map[string]func(dropIns, dir string) error{
		"a directory": func(dropIns, _ string) error { return os.Mkdir(filepath.Join(dropIns, "override.conf"), 0o755) },
		"a dangling link": func(dropIns, _ string) error {
			return os.Symlink(filepath.Join(dropIns, "gone"), filepath.Join(dropIns, "override.conf"))
		},
		"a link to a directory": func(dropIns, dir string) error { return os.Symlink(dir, filepath.Join(dropIns, "override.conf")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeSystemdService(t, home, service, nil)
			require.NoError(t, add(filepath.Join(systemdDir(home), systemdServiceName+".d"), t.TempDir()))

			got, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
			require.NoError(t, err)
			assert.Equal(t, "/unit", got)
		})
	}

	t.Run("a file in place of the drop-in directory", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		require.NoError(t, os.MkdirAll(systemdDir(home), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(systemdDir(home), systemdServiceName), []byte(service), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(systemdDir(home), systemdServiceName+".d"), []byte("[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/file\n"), 0o644))

		_, err := InstalledClaudeConfigDir(t.Context(), nil, "linux", home)
		require.ErrorContains(t, err, "not a directory")
	})
}

// systemctl reports the environment the loaded service runs with. glab
// reads the files instead when systemctl cannot tell, or prints it in a
// way that can be read more than one way.
func TestInstalledClaudeConfigDir_AsksSystemctl(t *testing.T) {
	t.Parallel()
	show := []string{"--user", "show", "glab-govern-audit-sync.service", "--property=LoadState,Environment,EnvironmentFiles,UnsetEnvironment,PassEnvironment"}

	tests := []struct {
		name string
		out  string
		err  error
		want string
	}{
		{name: "the loaded service's environment", out: "LoadState=loaded\nEnvironment=GLAB_CONFIG_DIR=/cfg CLAUDE_CONFIG_DIR=/from-systemd\n", want: "/from-systemd"},
		{name: "a value that systemd 246 and later quote", out: "Environment=\"GLAB_CONFIG_DIR=/my cfg\" \"CLAUDE_CONFIG_DIR=/my \\\"cc\\\" \\$x\"\nLoadState=loaded\n", want: `/my "cc" $x`},
		{name: "no CLAUDE_CONFIG_DIR", out: "LoadState=loaded\nEnvironment=GLAB_CONFIG_DIR=/cfg\n", want: ""},
		{name: "empty settings that glab does not read", out: "LoadState=loaded\nEnvironment=CLAUDE_CONFIG_DIR=/from-systemd\nUnsetEnvironment=\nPassEnvironment=\n", want: "/from-systemd"},
		{name: "a setting that glab does not read, of a unit that systemd has not loaded", out: "LoadState=not-found\nEnvironment=\nUnsetEnvironment=CLAUDE_CONFIG_DIR\n", want: "/from-files"},
		{name: "a value that earlier versions cannot print", out: "LoadState=loaded\nEnvironment=[unprintable] GLAB_CONFIG_DIR=/cfg\n", want: "/from-files"},
		{name: "an escape that systemctl does not print", out: "LoadState=loaded\nEnvironment=\"CLAUDE_CONFIG_DIR=/a\\nb\"\n", want: "/from-files"},
		{name: "an unterminated quote", out: "LoadState=loaded\nEnvironment=\"CLAUDE_CONFIG_DIR=/a\n", want: "/from-files"},
		{name: "a unit that systemd has not loaded", out: "LoadState=not-found\nEnvironment=\n", want: "/from-files"},
		{name: "no user manager", out: "Failed to connect to bus", err: errors.New("exit status 1"), want: "/from-files"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			dir := filepath.Join(home, ".config", "systemd", "user")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, systemdServiceName), []byte("[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/from-files\n"), 0o644))
			mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
			mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", show, nil).Return([]byte(tc.out), tc.err)

			got, err := InstalledClaudeConfigDir(t.Context(), mExec, "linux", home)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A loaded service whose environment another setting than Environment= can
// change gives an error, so that glab makes no claim about it.
func TestInstalledClaudeConfigDir_SystemctlSettingsGlabDoesNotRead(t *testing.T) {
	t.Parallel()
	show := []string{"--user", "show", "glab-govern-audit-sync.service", "--property=LoadState,Environment,EnvironmentFiles,UnsetEnvironment,PassEnvironment"}

	for name, out := range map[string]string{
		"an environment file":         "LoadState=loaded\nEnvironment=CLAUDE_CONFIG_DIR=/x\nEnvironmentFiles=/home/u/job.env (ignore_errors=no)\n",
		"an unset variable":           "LoadState=loaded\nEnvironment=CLAUDE_CONFIG_DIR=/x\nUnsetEnvironment=CLAUDE_CONFIG_DIR\n",
		"a variable from the manager": "PassEnvironment=CLAUDE_CONFIG_DIR\nLoadState=loaded\nEnvironment=\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			dir := filepath.Join(home, ".config", "systemd", "user")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, systemdServiceName), []byte("[Service]\nEnvironment=CLAUDE_CONFIG_DIR=/from-files\n"), 0o644))
			mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
			mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", show, nil).Return([]byte(out), nil)

			_, err := InstalledClaudeConfigDir(t.Context(), mExec, "linux", home)
			require.Error(t, err)
		})
	}
}

// Only EnvironmentVariables counts, and keys pair with their own values.
func TestInstalledClaudeConfigDir_PlistAsLaunchdReadsIt(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		dict string
		want string
	}{
		{name: "another dictionary", dict: `<key>Other</key><dict><key>CLAUDE_CONFIG_DIR</key><string>/other</string></dict>`, want: ""},
		// plutil -p shows that launchd's parser keeps the whitespace.
		{name: "a key with whitespace", dict: `<key>EnvironmentVariables</key><dict><key> CLAUDE_CONFIG_DIR</key><string>/cc</string></dict>`, want: ""},
		{
			name: "a value that is not a string before it",
			dict: `<key>EnvironmentVariables</key><dict><key>DEBUG</key><true/><key>A</key><string>/a</string><key>CLAUDE_CONFIG_DIR</key><string>/cc</string></dict>`,
			want: "/cc",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			path := filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>x</string>`+tc.dict+`</dict></plist>`), 0o644))

			got, err := InstalledClaudeConfigDir(t.Context(), nil, "darwin", home)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Both readers refuse a relative CLAUDE_CONFIG_DIR, which would be resolved
// against the directory glab runs in.
func TestInstalledClaudeConfigDir_Relative(t *testing.T) {
	t.Parallel()

	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			units, err := Units(goos, home, Job{GlabPath: "/usr/bin/glab", ConfigDir: "/cfg", ClaudeConfigDir: "cc"})
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(units[0].Path), 0o755))
			require.NoError(t, os.WriteFile(units[0].Path, []byte(units[0].Content), 0o644))

			_, err = InstalledClaudeConfigDir(t.Context(), nil, goos, home)
			require.ErrorContains(t, err, `CLAUDE_CONFIG_DIR is not an absolute path: "cc"`)
		})
	}
}

// A job edited by hand gives the glab that systemd runs.
func TestInstalledBinary_SystemdSettings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		service string
		dropIn  string
		want    string
	}{
		{
			name:    "a drop-in replaces ExecStart",
			service: "[Service]\nExecStart=\"/usr/bin/glab\" govern audit sync --all --silent\n",
			dropIn:  "[Service]\nExecStart=\nExecStart=/opt/glab/bin/glab govern audit sync --all --silent\n",
			want:    "/opt/glab/bin/glab",
		},
		{name: "unquoted", service: "[Service]\nExecStart=/usr/local/bin/glab govern audit sync --all\n", want: "/usr/local/bin/glab"},
		{name: "the escapes and %% that systemd.Quote writes", service: "[Service]\nExecStart=\"/opt/my \\\"glab\\\"\\\\/100%%/glab\" minder\n", want: `/opt/my "glab"\/100%/glab`},
		{name: "a dollar sign, which systemd does not substitute there", service: "[Service]\nExecStart=\"/opt/a$$b/glab\" govern\n", want: "/opt/a$$b/glab"},
		{name: "the first of several", service: "[Service]\nExecStart=/a/glab govern\nExecStart=/b/glab govern\n", want: "/a/glab"},
		{name: "arguments that glab does not read", service: "[Service]\nExecStart=/usr/bin/glab 'minder' %h\n", want: "/usr/bin/glab"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			dropIns := map[string]string{}
			if tc.dropIn != "" {
				dropIns["override.conf"] = tc.dropIn
			}
			writeSystemdService(t, home, tc.service, dropIns)

			got, err := ReadInstalled("linux", home)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.GlabPath)
		})
	}

	for name, tc := range map[string]struct{ execStart, wantErr string }{
		"a prefix":                   {execStart: "-/usr/bin/glab govern", wantErr: `"-/usr/bin/glab" is not an absolute path`},
		"a prefix within the quotes": {execStart: `"-/opt/my glab/glab" govern`, wantErr: "is not an absolute path"},
		"a command run by the shell": {execStart: "|/usr/bin/glab govern", wantErr: "is not an absolute path"},
		"a C escape":                 {execStart: `/opt/my\x20glab/glab govern`, wantErr: "quote or backslash outside double quotes"},
		"a specifier":                {execStart: "%h/bin/glab govern", wantErr: "uses a systemd specifier other than %%"},
		"an unterminated quote":      {execStart: `"/usr/bin/glab govern`, wantErr: "unterminated quote"},
		"a path systemd searches":    {execStart: "glab govern", wantErr: "is not an absolute path"},
	} {
		t.Run(name+" is not read", func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeSystemdService(t, home, "[Service]\nExecStart="+tc.execStart+"\n", nil)

			_, err := ReadInstalled("linux", home)
			require.ErrorContains(t, err, "could not read ExecStart=")
			require.ErrorContains(t, err, tc.wantErr)
		})
	}

	t.Run("a continued line is not read", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		writeSystemdService(t, home, "[Service]\nExecStart=\\\n  /usr/bin/glab govern audit sync\n", nil)

		_, err := ReadInstalled("linux", home)
		require.ErrorContains(t, err, "continues on the next")
	})

	t.Run("a drop-in for every service is not read", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		writeSystemdService(t, home, "[Service]\nExecStart=/usr/bin/glab minder audit sync\n", nil)
		path := filepath.Join(systemdDir(home), "service.d", "override.conf")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte("[Service]\nExecStart=\nExecStart=/opt/glab minder audit sync\n"), 0o644))

		_, err := ReadInstalled("linux", home)
		require.ErrorContains(t, err, "service.d can change the job")
	})

	t.Run("an ExecStart= that clears the command", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		writeSystemdService(t, home, "[Service]\nExecStart=/usr/bin/glab govern\n", map[string]string{"override.conf": "[Service]\nExecStart=\n"})

		_, err := ReadInstalled("linux", home)
		require.ErrorContains(t, err, "could not find ExecStart")
	})
}

func TestInstalledBinary_NotInstalled(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	_, err := ReadInstalled("linux", home)
	require.ErrorIs(t, err, ErrNotInstalled)
}

func TestInstallUninstall_Darwin(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	plist := filepath.Join(home, "Library", "LaunchAgents", "com.gitlab.glab-govern-audit-sync.plist")
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))

	gomock.InOrder(
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"bootout", "gui/501/com.gitlab.glab-govern-audit-sync"}, nil).
			Return([]byte("not loaded"), errors.New("exit status 3")),
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"bootstrap", "gui/501", plist}, nil).
			Return(nil, nil),
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"bootout", "gui/501/com.gitlab.glab-govern-audit-sync"}, nil).
			Return(nil, nil),
	)

	require.NoError(t, Install(t.Context(), mExec, "darwin", home, Job{GlabPath: "/usr/local/bin/glab"}, 501))
	assert.FileExists(t, plist)

	removed, err := Uninstall(t.Context(), mExec, "darwin", home, 501)
	require.NoError(t, err)
	assert.True(t, removed)
	assert.NoFileExists(t, plist)
}

func TestInstallUninstall_Linux(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	dir := filepath.Join(home, ".config", "systemd", "user")
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))

	gomock.InOrder(
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).
			Return(nil, nil),
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "enable", "--now", "glab-govern-audit-sync.timer"}, nil).
			Return(nil, nil),
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "disable", "--now", "glab-govern-audit-sync.timer"}, nil).
			Return(nil, nil),
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).
			Return(nil, nil),
	)

	require.NoError(t, Install(t.Context(), mExec, "linux", home, Job{GlabPath: "/usr/bin/glab"}, 1000))
	assert.FileExists(t, filepath.Join(dir, "glab-govern-audit-sync.service"))
	assert.FileExists(t, filepath.Join(dir, "glab-govern-audit-sync.timer"))

	removed, err := Uninstall(t.Context(), mExec, "linux", home, 1000)
	require.NoError(t, err)
	assert.True(t, removed)
	assert.NoFileExists(t, filepath.Join(dir, "glab-govern-audit-sync.service"))
	assert.NoFileExists(t, filepath.Join(dir, "glab-govern-audit-sync.timer"))
}

// A job that does not load is removed, and unloaded: systemd keeps running
// a timer it has loaded until it is disabled and its files are reloaded.
func TestInstall_LoadFailure(t *testing.T) {
	t.Parallel()
	exit := &exec.ExitError{}

	tests := []struct {
		name        string
		goos        string
		previous    bool
		enabledLink bool
		calls       func(m *cmdtest.MockExecutor, plist string) []any
		mayStillRun bool
	}{
		{
			name: "systemd unloads it",
			goos: "linux",
			calls: func(m *cmdtest.MockExecutor, plist string) []any {
				return []any{
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(nil, nil),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "enable", "--now", "glab-govern-audit-sync.timer"}, nil).Return([]byte("Failed to enable unit"), errors.New("exit status 1")),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "disable", "--now", "glab-govern-audit-sync.timer"}, nil).Return(nil, nil),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(nil, nil),
				}
			},
		},
		{
			name: "systemd cannot be reached and there was no previous job",
			goos: "linux",
			calls: func(m *cmdtest.MockExecutor, _ string) []any {
				return systemdUnreachable(m)
			},
		},
		{
			name:     "systemd cannot be reached and there was a previous job",
			goos:     "linux",
			previous: true,
			calls: func(m *cmdtest.MockExecutor, _ string) []any {
				return systemdUnreachable(m)
			},
			mayStillRun: true,
		},
		{
			name:        "systemd cannot be reached and a previous timer's enablement link is left",
			goos:        "linux",
			enabledLink: true,
			calls: func(m *cmdtest.MockExecutor, _ string) []any {
				return systemdUnreachable(m)
			},
			mayStillRun: true,
		},
		{
			name: "systemd cannot reload after removing the files",
			goos: "linux",
			calls: func(m *cmdtest.MockExecutor, _ string) []any {
				return []any{
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(nil, nil),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "enable", "--now", "glab-govern-audit-sync.timer"}, nil).Return(nil, errors.New("exit status 1")),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "disable", "--now", "glab-govern-audit-sync.timer"}, nil).Return(nil, nil),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(nil, errors.New("exit status 1")),
				}
			},
			mayStillRun: true,
		},
		{
			name: "launchd has no job",
			goos: "darwin",
			calls: func(m *cmdtest.MockExecutor, plist string) []any {
				return []any{
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"bootout", "gui/501/com.gitlab.glab-govern-audit-sync"}, nil).Return(nil, nil),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"bootstrap", "gui/501", plist}, nil).Return(nil, errors.New("exit status 5")),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"print", "gui/501/com.gitlab.glab-govern-audit-sync"}, nil).Return(nil, exit),
				}
			},
		},
		{
			name: "launchd still has the previous job",
			goos: "darwin",
			calls: func(m *cmdtest.MockExecutor, plist string) []any {
				return []any{
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"bootout", "gui/501/com.gitlab.glab-govern-audit-sync"}, nil).Return(nil, errors.New("exit status 5")),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"bootstrap", "gui/501", plist}, nil).Return(nil, errors.New("exit status 5")),
					m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"print", "gui/501/com.gitlab.glab-govern-audit-sync"}, nil).Return([]byte("state = running"), nil),
				}
			},
			mayStillRun: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			if tc.previous {
				units, err := Units(tc.goos, home, Job{GlabPath: "/usr/bin/old-glab"})
				require.NoError(t, err)
				require.NoError(t, writeUnits(units))
			}
			if tc.enabledLink {
				wants := filepath.Join(systemdDir(home), "timers.target.wants")
				require.NoError(t, os.MkdirAll(wants, 0o755))
				require.NoError(t, os.Symlink(filepath.Join(systemdDir(home), systemdTimerName), filepath.Join(wants, systemdTimerName)))
			}
			mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
			gomock.InOrder(tc.calls(mExec, launchdPlistPath(home))...)

			err := Install(t.Context(), mExec, tc.goos, home, Job{GlabPath: "/usr/bin/glab"}, 501)
			var removed *RemovedError
			require.ErrorAs(t, err, &removed, "the previous job's files are gone")
			assert.Equal(t, tc.mayStillRun, removed.MayStillRun)

			_, err = ReadInstalled(tc.goos, home)
			require.ErrorIs(t, err, ErrNotInstalled, "a job that could not be loaded is not left installed")
		})
	}
}

// systemdUnreachable expects every systemctl call of a failed install to
// fail, as it does where there is no user bus.
func systemdUnreachable(m *cmdtest.MockExecutor) []any {
	bus := []byte("Failed to connect to bus")
	return []any{
		m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(bus, errors.New("exit status 1")),
		m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "disable", "--now", "glab-govern-audit-sync.timer"}, nil).Return(bus, errors.New("exit status 1")),
		m.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "daemon-reload"}, nil).Return(bus, errors.New("exit status 1")),
	}
}

// A unit that cannot be written leaves every file of the previous job as
// it was.
func TestInstall_FailedWriteKeepsThePreviousJob(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	t.Parallel()

	home := t.TempDir()
	units, err := Units("linux", home, Job{GlabPath: "/usr/bin/old-glab"})
	require.NoError(t, err)
	for _, u := range units {
		require.NoError(t, os.MkdirAll(filepath.Dir(u.Path), 0o755))
		require.NoError(t, os.WriteFile(u.Path, []byte(u.Content), 0o644))
	}
	dir := filepath.Dir(units[0].Path)
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	err = Install(t.Context(), cmdtest.NewMockExecutor(gomock.NewController(t)), "linux", home, Job{GlabPath: "/usr/bin/glab"}, 1000)
	require.ErrorContains(t, err, "could not write")
	var removed *RemovedError
	assert.NotErrorAs(t, err, &removed)
	for _, u := range units {
		data, err := os.ReadFile(u.Path)
		require.NoError(t, err)
		assert.Equal(t, u.Content, string(data))
	}
}

func TestInstall_FailedSecondMoveIsAPartialReplacement(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	units, err := Units("linux", home, Job{GlabPath: "/usr/bin/glab"})
	require.NoError(t, err)
	require.Len(t, units, 2)
	// A non-empty directory where the timer goes makes only its move fail.
	require.NoError(t, os.MkdirAll(filepath.Join(units[1].Path, "x"), 0o755))

	err = Install(t.Context(), cmdtest.NewMockExecutor(gomock.NewController(t)), "linux", home, Job{GlabPath: "/usr/bin/glab"}, 1000)
	var partly *PartlyReplacedError
	require.ErrorAs(t, err, &partly)
	require.ErrorContains(t, err, "could not write "+units[1].Path)
	data, err := os.ReadFile(units[0].Path)
	require.NoError(t, err)
	assert.Equal(t, units[0].Content, string(data), "the service was replaced before the timer failed")
}

// Only a load failure removes the previous job. Other errors come before
// Install changes anything.
func TestInstall_ErrorsBeforeAnyChangeAreNotRemovals(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".config"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".config", "systemd"), nil, 0o644))
	var removed *RemovedError
	for _, tc := range []struct {
		goos string
		job  Job
	}{
		{"linux", Job{GlabPath: "/usr/bin/glab\n"}},
		{"freebsd", Job{GlabPath: "/usr/bin/glab"}},
		{"linux", Job{GlabPath: "/usr/bin/glab"}},
	} {
		err := Install(t.Context(), nil, tc.goos, home, tc.job, 1000)
		require.Error(t, err, tc.goos)
		assert.NotErrorAs(t, err, &removed, "%s: %v", tc.goos, err)
	}
}

func TestUninstall_NothingInstalled(t *testing.T) {
	t.Parallel()

	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	mExec.EXPECT().
		ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "disable", "--now", "glab-govern-audit-sync.timer"}, nil).
		Return(nil, errors.New("unit not found"))

	removed, err := Uninstall(t.Context(), mExec, "linux", t.TempDir(), 1000)
	require.NoError(t, err)
	assert.False(t, removed)
}

func TestStatus_RoundTrip(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())

	_, err := ReadStatus()
	require.ErrorIs(t, err, ErrNoStatus)

	want := Status{
		StartedAt:      time.Date(2026, 10, 8, 1, 0, 0, 0, time.UTC),
		FinishedAt:     time.Date(2026, 10, 8, 1, 0, 2, 0, time.UTC),
		SessionsSynced: 2,
		EventsPosted:   5,
		Errors:         []string{"session a: boom"},
	}
	require.NoError(t, WriteStatus(want))

	got, err := ReadStatus()
	require.NoError(t, err)
	assert.Equal(t, want, *got)
}

func TestState_Darwin(t *testing.T) {
	t.Parallel()

	launchctlPrint := func(t *testing.T, out string, err error) JobState {
		t.Helper()
		mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "launchctl", []string{"print", "gui/501/com.gitlab.glab-govern-audit-sync"}, nil).
			Return([]byte(out), err)
		state, stateErr := State(t.Context(), mExec, "darwin", 501)
		require.NoError(t, stateErr)
		return state
	}

	t.Run("failed run", func(t *testing.T) {
		t.Parallel()
		state := launchctlPrint(t, "gui/501/com.gitlab.glab-govern-audit-sync = {\n\texit timeout = 5\n\truns = 1\n\tlast exit code = 1\n}\n", nil)
		assert.Equal(t, JobState{Loaded: true, Ran: true, ExitCode: 1}, state)
	})

	t.Run("never run", func(t *testing.T) {
		t.Parallel()
		state := launchctlPrint(t, "gui/501/com.gitlab.glab-govern-audit-sync = {\n\truns = 0\n\tlast exit code = (never exited)\n}\n", nil)
		assert.Equal(t, JobState{Loaded: true}, state)
	})

	t.Run("not loaded", func(t *testing.T) {
		t.Parallel()
		state := launchctlPrint(t, "Could not find service \"com.gitlab.glab-govern-audit-sync\" in domain for user gui: 501\n", &exec.ExitError{})
		assert.Equal(t, JobState{}, state)
	})

	t.Run("launchctl does not run", func(t *testing.T) {
		t.Parallel()
		mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "launchctl", gomock.Any(), nil).Return(nil, exec.ErrNotFound)
		_, err := State(t.Context(), mExec, "darwin", 501)
		require.ErrorIs(t, err, exec.ErrNotFound)
	})
}

func TestState_Linux(t *testing.T) {
	t.Parallel()

	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	gomock.InOrder(
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "is-active", "--quiet", "glab-govern-audit-sync.timer"}, nil).
			Return(nil, nil),
		mExec.EXPECT().
			ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"--user", "show", "glab-govern-audit-sync.service", "--property=ExecMainStartTimestampMonotonic,ExecMainStatus"}, nil).
			Return([]byte("ExecMainStartTimestampMonotonic=0\nExecMainStatus=0\n"), nil),
	)

	state, err := State(t.Context(), mExec, "linux", 1000)
	require.NoError(t, err)
	assert.Equal(t, JobState{Loaded: true}, state, "a start timestamp of 0 means the service has not run since boot")
}

func TestDiscoveredAgents_RoundTrip(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())

	agents, err := DiscoveredAgents()
	require.NoError(t, err)
	assert.Empty(t, agents, "no agents are discovered until setup enables them")

	require.NoError(t, SetDiscoveredAgents([]string{"codex"}))
	agents, err = DiscoveredAgents()
	require.NoError(t, err)
	assert.Equal(t, []string{"codex"}, agents)
}

func TestHookAgents(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())

	_, recorded, err := RecordedHookAgents()
	require.NoError(t, err)
	assert.False(t, recorded, "nothing is recorded before setup chooses")

	require.NoError(t, SetHookAgents([]string{}))
	agents, recorded, err := RecordedHookAgents()
	require.NoError(t, err)
	assert.True(t, recorded, "choosing no hook agents is a choice")
	assert.Empty(t, agents)

	require.NoError(t, SetHookAgents([]string{"opencode"}))
	agents, _, err = RecordedHookAgents()
	require.NoError(t, err)
	assert.Equal(t, []string{"opencode"}, agents)

	require.NoError(t, ForgetHookAgents())
	_, recorded, err = RecordedHookAgents()
	require.NoError(t, err)
	assert.False(t, recorded)
	require.NoError(t, ForgetHookAgents(), "forgetting twice is fine")
}

func TestAgentSetups_RoundTrip(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())

	setups, err := ReadAgentSetups()
	require.NoError(t, err)
	assert.Empty(t, setups, "nothing is recorded before setup")

	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	want := AgentSetups{
		"claude-code": {SetUpAt: at, ClaudeSettings: []string{"/home/me/claude-a/settings.json", "/home/me/claude-b/settings.json"}},
		"codex":       {SetUpAt: at, History: true},
	}
	require.NoError(t, SetAgentSetups(want))
	setups, err = ReadAgentSetups()
	require.NoError(t, err)
	assert.Equal(t, want, setups)
}

func TestAgentSetups_ReadsRecordsWithoutClaudeSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", dir)
	path := filepath.Join(dir, "gaig", "agent-setups.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"claude-code":{"set_up_at":"2026-11-20T10:00:00Z","history":true}}`), 0o600))

	setups, err := ReadAgentSetups()
	require.NoError(t, err)
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, AgentSetup{SetUpAt: at, History: true}, setups["claude-code"])
}

func TestAgentSetups_Unreadable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", dir)
	path := filepath.Join(dir, "gaig", "agent-setups.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))

	_, err := ReadAgentSetups()
	require.ErrorContains(t, err, "could not parse "+path)
	assert.Contains(t, AgentsReadFix(err), "--uninstall", "uninstalling removes the file")
}

func TestAgentSetups_UploadsFrom(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	setups := AgentSetups{"claude-code": {SetUpAt: at}, "codex": {SetUpAt: at, History: true}}

	tests := map[string]struct {
		setups AgentSetups
		agent  string
		want   time.Time
	}{
		"set up":                         {setups: setups, agent: "claude-code", want: at},
		"opted in to history":            {setups: setups, agent: "codex"},
		"set up before setups were kept": {setups: setups, agent: "cursor"},
		"nothing recorded":               {agent: "claude-code"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.setups.UploadsFrom(tc.agent))
		})
	}
}

func TestResolvedHookAgents(t *testing.T) {
	setup := func(t *testing.T) string {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
		return filepath.Join(home, ".claude", "settings.json")
	}
	installHooks := func(t *testing.T, path string) {
		t.Helper()
		hooks := map[string][]claudehooks.HookGroup{}
		claudehooks.AddHook(hooks, "Stop", claudehooks.StopHookCommand)
		hooksJSON, err := claudehooks.MarshalHooks(hooks)
		require.NoError(t, err)
		require.NoError(t, claudehooks.WriteSettings(path, map[string]json.RawMessage{"hooks": hooksJSON}))
	}

	t.Run("nothing set up", func(t *testing.T) {
		settings := setup(t)
		agents, err := ResolvedHookAgents(settings)
		require.NoError(t, err)
		assert.Empty(t, agents)
	})

	t.Run("recorded choice", func(t *testing.T) {
		settings := setup(t)
		installHooks(t, settings)
		require.NoError(t, SetHookAgents([]string{"opencode"}))
		agents, err := ResolvedHookAgents(settings)
		require.NoError(t, err)
		assert.Equal(t, []string{"opencode"}, agents, "the recorded choice wins over what is installed")
	})

	t.Run("older glab: installed hooks and plugin", func(t *testing.T) {
		settings := setup(t)
		installHooks(t, settings)
		plugin, err := opencodeplugin.Path()
		require.NoError(t, err)
		_, err = opencodeplugin.Install(plugin)
		require.NoError(t, err)
		agents, err := ResolvedHookAgents(settings)
		require.NoError(t, err)
		assert.Equal(t, []string{"claude-code", "opencode"}, agents)
	})

	t.Run("unreadable settings file", func(t *testing.T) {
		settings := setup(t)
		require.NoError(t, os.MkdirAll(filepath.Dir(settings), 0o755))
		require.NoError(t, os.WriteFile(settings, []byte("{not json"), 0o644))
		_, err := ResolvedHookAgents(settings)
		require.Error(t, err, "an unknown answer must not be recorded as no Claude Code")
	})
}

func TestDefaultHookAgents(t *testing.T) {
	t.Parallel()

	assert.Equal(t, []string{"claude-code"}, DefaultHookAgents(nil, nil), "a first setup syncs Claude Code")
	assert.Empty(t, DefaultHookAgents(nil, []string{"codex"}), "Claude Code is not added for someone who only set up Codex")
	assert.Equal(t, []string{"opencode"}, DefaultHookAgents([]string{"opencode"}, nil))
}

func TestReadInstalled_Legacy(t *testing.T) {
	t.Parallel()

	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()

			units, err := Units(goos, home, Job{GlabPath: "/usr/local/bin/glab", ConfigDir: "/home/me/.config/glab-cli"})
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Dir(units[0].Path), 0o755))
			require.NoError(t, os.WriteFile(units[0].Path, []byte(units[0].Content), 0o644))

			job, err := ReadInstalled(goos, home)
			require.NoError(t, err)
			assert.Equal(t, Installed{GlabPath: "/usr/local/bin/glab"}, job)

			old := strings.NewReplacer("<string>minder</string>", "<string>govern</string>", `" minder audit sync `, `" govern audit sync `).
				Replace(units[0].Content)
			require.NotEqual(t, units[0].Content, old)
			require.NoError(t, os.WriteFile(units[0].Path, []byte(old), 0o644))

			job, err = ReadInstalled(goos, home)
			require.NoError(t, err)
			assert.Equal(t, Installed{GlabPath: "/usr/local/bin/glab", Legacy: true}, job, "a job from before the rename to glab minder runs glab govern")
		})
	}
}

// Only the first four words tell a job from before the rename, so later
// arguments that glab does not read leave it legacy.
func TestReadInstalled_LegacyWithArgumentsGlabDoesNotRead(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		execStart string
		legacy    bool
	}{
		"glab govern":           {execStart: `"/usr/local/bin/glab" govern audit sync --all --since='1 day' %h`, legacy: true},
		"glab minder":           {execStart: `"/usr/local/bin/glab" minder audit sync --all --since='1 day' %h`},
		"fewer than four words": {execStart: `"/usr/local/bin/glab" govern audit`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			writeSystemdService(t, home, "[Service]\nExecStart="+tc.execStart+"\n", nil)

			job, err := ReadInstalled("linux", home)
			require.NoError(t, err)
			assert.Equal(t, Installed{GlabPath: "/usr/local/bin/glab", Legacy: tc.legacy}, job)
		})
	}
}
