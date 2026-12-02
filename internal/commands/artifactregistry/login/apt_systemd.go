package login

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/systemd"
)

// systemdQuote leaves an ExecStart argument bare when it holds only bytes
// systemd reads literally. Anything else is quoted, and '%' and '$' are doubled
// even inside quotes, because systemd expands specifiers and variables there
// too.
func systemdQuote(arg string) string {
	safe := arg != "" && !strings.ContainsFunc(arg, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._:=+,@-", r))
	})
	if safe {
		return arg
	}
	return systemdQuoted(arg, true)
}

// systemdEnvironment formats an Environment= assignment. systemd expands
// specifiers there but not variables, so only '%' is doubled.
func systemdEnvironment(name, value string) string {
	return systemdQuoted(name+"="+value, false)
}

// systemdQuoted runs after systemd.Quote, so the backslash it adds for a
// newline is not escaped again.
func systemdQuoted(s string, doubleDollar bool) string {
	s = strings.ReplaceAll(systemd.Quote(s), "\n", `\n`)
	if doubleDollar {
		s = strings.ReplaceAll(s, "$", "$$")
	}
	return `"` + s + `"`
}

// glabExecutable returns the path the user started glab by, made absolute. On
// Linux, os.Executable resolves symlinks to a versioned path, such as a
// Homebrew Cellar directory, that an upgrade deletes. The PATH entry survives
// the upgrade.
func glabExecutable() (string, error) {
	path, err := exec.LookPath(os.Args[0])
	if err != nil {
		dbg.Debugf("falling back to os.Executable: finding %s in PATH: %v", os.Args[0], err)
		return os.Executable()
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		dbg.Debugf("falling back to os.Executable: making %s absolute: %v", path, err)
		return os.Executable()
	}
	return abs, nil
}

// systemdTimespan formats d in the largest unit that divides it, because
// systemd reads a bare number as seconds and "1h" is easier to check by eye.
func systemdTimespan(d time.Duration) string {
	d = d.Truncate(time.Second)
	switch {
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dmin", d/time.Minute)
	default:
		return fmt.Sprintf("%ds", d/time.Second)
	}
}

// aptRefreshInterval is a third of the token's lifetime, so after one failed
// refresh the next one still runs before the token expires.
func aptRefreshInterval(duration time.Duration) time.Duration {
	return max((duration / 3).Truncate(time.Second), time.Second)
}

// systemdCalendar returns an OnCalendar= expression that fires at least every
// interval. Monotonic timers stop while the machine is suspended, but token
// expiry runs on wall-clock time, and a calendar timer that came due during
// suspend fires on resume. A repetition restarts at each minute, hour or day,
// so the step is rounded down to a whole unit: the last gap in each cycle is
// then shorter than interval, never longer.
func systemdCalendar(interval time.Duration) string {
	switch {
	case interval >= time.Hour:
		return fmt.Sprintf("*-*-* 0/%d:00:00", interval/time.Hour)
	case interval >= time.Minute:
		return fmt.Sprintf("*-*-* *:0/%d:00", interval/time.Minute)
	default:
		return fmt.Sprintf("*-*-* *:*:0/%d", interval/time.Second)
	}
}

// aptExecStart rebuilds this command line with the flags that decide what the
// refresh writes, so the timer repeats this login instead of a default one.
func (o *options) aptExecStart(executable string) string {
	args := []string{executable, "artifact-registry", "login", "--apt", "--registry", o.apt.url.String(), "--duration", o.duration.String()}
	if o.hostname != "" {
		args = append(args, "--hostname", o.hostname)
	}
	for _, fingerprint := range o.keyFingerprints {
		args = append(args, "--key-fingerprint", fingerprint)
	}

	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = systemdQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// aptEnvironment pins what this login read from its environment. A system
// service starts with no HOME and from /, so on its own it would find no
// stored credential and could pick a different default host.
//
// GITLAB_HOST is pinned even when --hostname is set: a token from the
// environment resolves only for a host config.IsTrustedHost accepts, so a
// GITLAB_TOKEN in EnvironmentFile= would not reach an unconfigured host passed
// by flag. It also carries a host:port, which --hostname rejects.
func (o *options) aptEnvironment() []string {
	env := []string{"Environment=" + systemdEnvironment("GLAB_CONFIG_DIR", config.ConfigDir())}
	if o.resolvedHostname != "" {
		env = append(env, "Environment="+systemdEnvironment("GITLAB_HOST", o.resolvedHostname))
	}
	return env
}

// aptCredential says where the refresh finds its GitLab token. The service
// sees only a token in config.ConfigFile() or one passed through
// EnvironmentFile=, so the stored token decides, not the one this login used.
// GetWithSource names config.ConfigFile() even for a token it read from a
// system-wide XDG directory, so the file must also exist.
func (o *options) aptCredential() string {
	envFile := func(name string) string {
		return fmt.Sprintf("put %s=<token> in a root-owned file with mode 0600 and add\nEnvironmentFile=<that file> to [Service].", name)
	}
	_, loginSource, _ := o.cfg.GetWithSource(o.resolvedHostname, "token", true)
	token, source, _ := o.cfg.GetWithSource(o.resolvedHostname, "token", false)
	_, envSource := config.GetFromEnvWithSource("token")
	loginUsedEnv := envSource != "" && loginSource == envSource
	switch {
	case source == "keyring":
		return fmt.Sprintf("The GitLab token stored for this host is in the operating system keyring, which a\nsystem service cannot read, so every refresh fails. Run\n`glab auth login --insecure-storage` as root to store it in %s, or\n%s", config.ConfigFile(), envFile("GITLAB_TOKEN"))
	case token != "" && source == config.ConfigFile() && fileExists(source):
		if loginUsedEnv {
			return fmt.Sprintf("It reads the GitLab token stored in %s, not the %s this login used.\nTo use %s instead, %s", source, envSource, envSource, envFile(envSource))
		}
		return fmt.Sprintf("It reads the GitLab token stored in %s. To use GITLAB_TOKEN instead,\n%s", source, envFile("GITLAB_TOKEN"))
	case loginUsedEnv:
		return fmt.Sprintf("This login read its GitLab token from %s, which the timer cannot see, so every\nrefresh fails until you %s", envSource, envFile(envSource))
	default:
		return fmt.Sprintf("No GitLab token is stored in %s, so every refresh fails. Run\n`glab auth login --insecure-storage` as root, or %s", config.ConfigFile(), envFile("GITLAB_TOKEN"))
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// warnAptUntrusted warns about each path the root service runs code from that
// another user can change: config.yml can run commands through
// custom_headers, and the executable runs as is. sudo -E keeps the caller's
// HOME, so the pinned GLAB_CONFIG_DIR can be the caller's own, and glab
// creates it root-owned inside the caller's ~/.config.
//
// A user who can write to any parent can rename the path and put their own in
// its place, so every parent up to / counts, for the path as given and for
// the path its symlinks lead to. Each chain warns once, at its first problem.
func (o *options) warnAptUntrusted(executable string) {
	checked := map[string]struct{}{}
	warn := func(path, advice string) {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			dbg.Debugf("not resolving symlinks in %s: %v", path, err)
			resolved = path
		}
		for _, start := range []string{path, resolved} {
			for p, parent := start, false; ; p, parent = filepath.Dir(p), true {
				if _, ok := checked[p]; !ok {
					checked[p] = struct{}{}
					reason, err := o.rootOnlyWritable(p, parent)
					if err != nil {
						dbg.Debugf("not checking who can write %s: %v", p, err)
					} else if reason != "" {
						o.io.LogErrorf("%s The timer runs as root and trusts %s, but %s. A process running as that user could then run code as root on the next refresh. %s\n", o.io.Color().WarnIcon(), p, reason, advice)
						return
					}
				}
				if filepath.Dir(p) == p {
					break
				}
			}
		}
	}

	warn(config.ConfigDir(), "Make the path root-owned, or log in with sudo without -E.")
	if filepath.IsAbs(executable) {
		warn(executable, "Make the path root-owned, or run a glab installed in a root-owned directory such as /usr/local/bin.")
	}
}

func (o *options) aptUnitName() string {
	return "glab-apt-" + o.apt.name
}

// printAptUnits prints a systemd service and timer that re-run this login.
// glab does not install them: the user decides whether the host keeps a
// long-lived GitLab credential for the timer to use.
//
// A failed executable lookup falls back to a bare "glab", which systemd looks
// up on its own fixed PATH. Failing instead would report an error for a login
// that already wrote its credential.
func (o *options) printAptUnits() {
	executable, err := o.executable()
	if err != nil {
		dbg.Debugf("printing a bare glab in ExecStart: %v", err)
		executable = "glab"
	}

	o.warnAptUntrusted(executable)

	unit := o.aptUnitName()
	interval := aptRefreshInterval(o.duration)
	o.io.LogInfof(`
To refresh the credential before it expires, save these two units and run
`+"`systemctl daemon-reload && systemctl enable --now %[1]s.timer`"+`.
The timer re-runs this command every %[2]s, a third of --duration, and after a
resume from suspend. The service retries a failed run after 30 seconds, and
systemd starts it at most five times in each %[2]s.
Restart= in a oneshot service needs systemd 244 or later, so on Debian 10,
Ubuntu 18.04 or older, remove the Restart= and RestartSec= lines.
%[5]s
Do not put the token in the unit itself: unit files are world-readable.

# /etc/systemd/system/%[1]s.service
[Unit]
Description=Refresh the apt credential for %[3]s
Wants=network-online.target
After=network-online.target
StartLimitIntervalSec=%[2]s
StartLimitBurst=5

[Service]
Type=oneshot
TimeoutStartSec=5min
Restart=on-failure
RestartSec=30s
%[6]s
ExecStart=%[4]s

# /etc/systemd/system/%[1]s.timer
[Unit]
Description=Refresh the apt credential for %[3]s before it expires

[Timer]
OnBootSec=1min
OnUnitActiveSec=%[2]s
OnCalendar=%[7]s
Persistent=true
AccuracySec=1s

[Install]
WantedBy=timers.target
`, unit, systemdTimespan(interval), o.apt.name, o.aptExecStart(executable), o.aptCredential(), strings.Join(o.aptEnvironment(), "\n"), systemdCalendar(interval))
}
