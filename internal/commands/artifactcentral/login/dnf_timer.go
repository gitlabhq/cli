package login

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/fsx"
)

const (
	// dnfRefreshInterval leaves a refresh that fails twice in a row inside
	// the 12-hour token's lifetime.
	dnfRefreshInterval = 4 * time.Hour
	// dnfRefreshTimeout stops a refresh stuck on a registry that accepts the
	// connection and never answers. A oneshot service has no start timeout
	// of its own, and while one run hangs the timer starts no other.
	dnfRefreshTimeout = 5 * time.Minute
)

// serviceUnit returns the service that refreshes d's token by running
// `glab artifact-central login`. The name is fixed, as in aptExecStart, so a
// login through the deprecated `artifact-registry` parent does not install a
// unit that stops working when that parent is removed.
//
// The service pins GLAB_CONFIG_DIR because systemd gives it no HOME, so glab
// would otherwise look for its configuration somewhere this login never wrote.
// It pins the host in GITLAB_HOST, not --hostname, because --hostname refuses
// a host with a port or a path, which a configured default host can have.
func (d dnfRepo) serviceUnit(glab, configDir, hostname string) []byte {
	args := []string{systemdQuoted(glab, true), "artifact-central", "login", "--dnf", "--refresh", "--registry", systemdQuoted(d.repo.BaseURL().String(), true)}

	env := "Environment=" + systemdEnvironment("GLAB_CONFIG_DIR", configDir) + "\nEnvironment=" + systemdEnvironment("GITLAB_HOST", hostname)

	return fmt.Appendf(nil, `[Unit]
Description=Refresh the Artifact Central token of dnf repository %s
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
TimeoutStartSec=%dmin
%s
ExecStart=%s
`, d.repo.Name(), int(dnfRefreshTimeout.Minutes()), env, strings.Join(args, " "))
}

// timerUnit is calendar-based with Persistent=, not OnUnitActiveSec=: a
// monotonic timer does not count time asleep, so a host suspended past the
// token's 12 hours would wake with a dead token and wait a full interval.
func (d dnfRepo) timerUnit() []byte {
	return fmt.Appendf(nil, `[Unit]
Description=Refresh the Artifact Central token of dnf repository %[1]s every %[2]d hours

[Timer]
OnCalendar=*-*-* 00/%[2]d:00:00
RandomizedDelaySec=15min
Persistent=true

[Install]
WantedBy=timers.target
`, d.repo.Name(), int(dnfRefreshInterval.Hours()))
}

func (d dnfRepo) serviceFile() string {
	return filepath.Join(d.host.unitDir, d.unitName()+".service")
}

func (d dnfRepo) timerFile() string {
	return filepath.Join(d.host.unitDir, d.unitName()+".timer")
}

func (d dnfRepo) unitFiles() []string {
	return []string{d.serviceFile(), d.timerFile()}
}

func (d dnfRepo) timerInstalled() bool {
	for _, file := range d.unitFiles() {
		if _, err := os.Lstat(file); err == nil {
			return true
		}
	}
	return false
}

// installsTimer reports whether a login installs the refresh timer. A token
// from the job gets none: the timer cannot present the job's credentials.
func (o *options) installsTimer(fromJob bool) bool {
	return !fromJob && !o.refresh && !o.noRefreshTimer && o.dnfTarget.host.systemdBooted()
}

// checkTimerPaths runs resolveTimerPaths once, for a login that installs the
// timer.
func (o *options) checkTimerPaths(fromJob bool) error {
	if o.timerGlab != "" || !o.installsTimer(fromJob) {
		return nil
	}
	return o.resolveTimerPaths()
}

func (h dnfHost) systemdBooted() bool {
	_, err := os.Stat(h.systemdRuntimeDir)
	return err == nil
}

// resolveTimerPaths picks the glab and the configuration directory the timer
// will run as root, and refuses any that a user other than root can change:
// whoever can write the glab, the directory, or a configuration file in it
// gets root every four hours.
func (o *options) resolveTimerPaths() error {
	// On Linux os.Executable resolves symlinks, so this is the file itself.
	running, err := o.dnfTarget.host.executable()
	if err != nil {
		return fmt.Errorf("could not find the running glab: %w", err)
	}
	glab, err := filepath.Abs(running)
	if err != nil {
		return err
	}
	configDir, err := filepath.Abs(config.ConfigDir())
	if err != nil {
		return err
	}
	paths, err := withTarget(nil, configDir)
	if err != nil {
		return err
	}
	paths = append([]string{glab}, paths...)
	// glab checks the mode of config.yml, not its owner. A file another user
	// owns can run a command as root through custom_headers.
	for _, name := range []string{"config.yml", "aliases.yml"} {
		file := filepath.Join(configDir, name)
		if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if paths, err = withTarget(paths, file); err != nil {
			return err
		}
	}
	for _, path := range paths {
		if err := o.dnfTarget.host.checkOnlyRootCanWrite(path); err != nil {
			return fmt.Errorf("the refresh timer would run as root with %s, but %w; install it where only root can write, set GLAB_CONFIG_DIR to such a directory, or pass --no-refresh-timer", path, err)
		}
	}
	o.timerGlab, o.timerConfigDir = glab, configDir
	return nil
}

// withTarget appends path and, when a symlink is on the way, where it leads:
// a symlink's own mode bits say nothing about who can write the target.
func withTarget(paths []string, path string) ([]string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	paths = append(paths, path)
	if resolved != path {
		paths = append(paths, resolved)
	}
	return paths, nil
}

// checkOnlyRootCanWrite reports a path that a user other than root can
// replace: one that path or a directory above it is owned by such a user, or
// writable by group or others. A sticky directory, like /tmp, is refused too:
// once root's entry in it is gone, as after a reboot, any user can create it.
func (h dnfHost) checkOnlyRootCanWrite(path string) error {
	for p := path; p != h.trustedDir; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		uid, err := fileOwner(info)
		if err != nil {
			return err
		}
		if uid != 0 && uid != h.trustedUID {
			return fmt.Errorf("%s is owned by uid %d", p, uid)
		}
		if info.Mode()&os.ModeSymlink == 0 && info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s is writable by group or others", p)
		}
		if parent := filepath.Dir(p); parent == p {
			return nil
		}
	}
	return nil
}

// installRefreshTimer writes the units, starts the timer, replacing any
// installed before so a second login picks up a new glab path or
// configuration directory, and runs the service once. The service has its own
// environment, without HOME or proxy variables, so only a run of it shows that
// a refresh works before the token expires.
func (o *options) installRefreshTimer(ctx context.Context, hostname string) (string, error) {
	units := []struct {
		path    string
		content []byte
	}{
		{o.dnfTarget.serviceFile(), o.dnfTarget.serviceUnit(o.timerGlab, o.timerConfigDir, hostname)},
		{o.dnfTarget.timerFile(), o.dnfTarget.timerUnit()},
	}
	for _, unit := range units {
		if err := fsx.WriteWorldReadable(unit.path, unit.content); err != nil {
			return "", fmt.Errorf("writing %s: %w", unit.path, err)
		}
	}
	timer := o.dnfTarget.unitName() + ".timer"
	if err := o.systemctl(ctx, "daemon-reload"); err != nil {
		return "", err
	}
	if err := o.systemctl(ctx, "enable", "--now", timer); err != nil {
		return "", err
	}
	// A oneshot service blocks start until it exits, and fails it when the
	// run fails.
	service := o.dnfTarget.unitName() + ".service"
	if err := o.systemctl(ctx, "start", service); err != nil {
		return "", fmt.Errorf("%w\nThe timer is enabled, but its first refresh failed; see `journalctl -u %s`", err, service)
	}
	return timer, nil
}

// removeRefreshTimer stops and deletes the units an earlier login installed,
// and reports whether there were any.
func (o *options) removeRefreshTimer(ctx context.Context) (bool, error) {
	if !o.dnfTarget.timerInstalled() {
		return false, nil
	}
	booted := o.dnfTarget.host.systemdBooted()
	if booted {
		if err := o.systemctl(ctx, "disable", "--now", o.dnfTarget.unitName()+".timer"); err != nil {
			return false, err
		}
	}
	for _, file := range o.dnfTarget.unitFiles() {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	if booted {
		if err := o.systemctl(ctx, "daemon-reload"); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (o *options) systemctl(ctx context.Context, args ...string) error {
	if out, err := o.executor.ExecWithCombinedOutput(ctx, "systemctl", args, nil); err != nil {
		return fmt.Errorf("systemctl %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}
