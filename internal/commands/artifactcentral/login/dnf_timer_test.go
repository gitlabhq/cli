//go:build !integration

package login

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/rpmregistrytest"
)

// withSystemd makes d's host one booted with systemd whose running glab is
// glab, and returns an executor expecting nothing; a test adds the systemctl
// calls it expects.
func withSystemd(t *testing.T, d *dnfTest, glab string) *cmdtest.MockExecutor {
	t.Helper()
	require.NoError(t, os.MkdirAll(d.host.systemdRuntimeDir, 0o755))
	require.NoError(t, os.MkdirAll(d.host.unitDir, 0o755))
	d.host.executable = func() (string, error) { return glab, nil }
	// The timer checks the configuration directory too, and the default one
	// may not exist, as in a CI container.
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	return cmdtest.NewMockExecutor(gomock.NewController(t))
}

// withSystemdExec is withSystemd with a glab only root can write, and an exec
// that runs systemctl through the returned executor.
func withSystemdExec(t *testing.T, d *dnfTest) (*cmdtest.MockExecutor, cmdtest.CmdExecFunc) {
	t.Helper()
	mExec := withSystemd(t, d, writeGlab(t, filepath.Join(t.TempDir(), "glab")))
	return mExec, d.rebuild(t, cmdtest.WithExecutor(mExec))
}

// installTimerUnits stands in for the units an earlier login installed.
func installTimerUnits(t *testing.T, d *dnfTest) {
	t.Helper()
	for _, file := range d.repo(t).unitFiles() {
		require.NoError(t, os.WriteFile(file, nil, 0o644))
	}
}

func assertNoUnits(t *testing.T, d *dnfTest) {
	t.Helper()
	entries, err := os.ReadDir(d.host.unitDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// distrustOwner makes the timer refuse path on its owner and returns that
// owner's uid. Root is always trusted, so a test run as root hands path to
// another user instead.
func distrustOwner(t *testing.T, d *dnfTest, path string) int {
	t.Helper()
	if os.Getuid() == 0 {
		const nobody = 65534
		require.NoError(t, os.Chown(path, nobody, -1))
		return nobody
	}
	d.host.trustedUID = os.Getuid() + 1
	return os.Getuid()
}

// writeGlab creates an empty file standing in for a glab binary.
func writeGlab(t *testing.T, path string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, nil, 0o755))
	return path
}

// writeUnsafeGlab writes a glab in a directory anyone can write, which the
// timer refuses, and returns both.
func writeUnsafeGlab(t *testing.T) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "shared")
	glab := writeGlab(t, filepath.Join(dir, "glab"))
	require.NoError(t, os.Chmod(dir, 0o777))
	return glab, dir
}

func expectTimerInstall(mExec *cmdtest.MockExecutor) {
	gomock.InOrder(
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"daemon-reload"}, nil).Return(nil, nil),
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"enable", "--now", "glab-dnf-rpm-internal.timer"}, nil).Return(nil, nil),
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"start", "glab-dnf-rpm-internal.service"}, nil).Return(nil, nil),
	)
}

func TestLogin_DNF_InstallsTheRefreshTimer(t *testing.T) {
	d := newDNFTest(t)
	glab := writeGlab(t, filepath.Join(t.TempDir(), "bin", "glab"))
	mExec := withSystemd(t, d, glab)
	expectTimerInstall(mExec)
	configDir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", configDir)

	out, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	service := readFile(t, d.repo(t).serviceFile())
	assert.Contains(t, service, `Environment="GLAB_CONFIG_DIR=`+configDir+`"`+"\n")
	assert.Contains(t, service, `Environment="GITLAB_HOST=`+glinstance.DefaultHostname+`"`+"\n")
	// Under cmdtest login is the root command, so no parent names it. The unit
	// still runs artifact-central, whichever parent the login ran under.
	assert.Contains(t, service, `ExecStart="`+glab+`" artifact-central login --dnf --refresh --registry "`+d.repoURL+`"`+"\n")
	assert.Equal(t, `[Unit]
Description=Refresh the Artifact Central token of dnf repository rpm-internal every 4 hours

[Timer]
OnCalendar=*-*-* 00/4:00:00
RandomizedDelaySec=15min
Persistent=true

[Install]
WantedBy=timers.target
`, readFile(t, filepath.Join(d.host.unitDir, "glab-dnf-rpm-internal.timer")))
	assert.Equal(t, os.FileMode(0o644), fileMode(t, filepath.Join(d.host.unitDir, "glab-dnf-rpm-internal.service")))
	assert.Contains(t, out.OutBuf.String(), "Installed glab-dnf-rpm-internal.timer, which refreshes the token every 4h0m0s.")
	assert.NotContains(t, out.Stderr(), "not running systemd")
}

func TestLogin_DNF_ServiceUnit(t *testing.T) {
	t.Parallel()
	repo, err := artifactcentral.ParseRPMRepository("https://ar.example.com/acme/rpm/r")
	require.NoError(t, err)

	service := dnfRepo{repo: repo}.serviceUnit("/usr/bin/glab", "/root/.config/glab-cli", "gitlab.example.com")

	assert.Equal(t, `[Unit]
Description=Refresh the Artifact Central token of dnf repository r
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
TimeoutStartSec=5min
Environment="GLAB_CONFIG_DIR=/root/.config/glab-cli"
Environment="GITLAB_HOST=gitlab.example.com"
ExecStart="/usr/bin/glab" artifact-central login --dnf --refresh --registry "https://ar.example.com/acme/rpm/r"
`, string(service))
}

// TestLogin_DNF_RefreshRunsWhatTheServiceRuns runs the written service back
// through the command, with a default host that has a port, which --hostname
// would refuse.
func TestLogin_DNF_RefreshRunsWhatTheServiceRuns(t *testing.T) {
	d := newDNFTest(t)
	const host = "gitlab.example.com:8443"
	for _, key := range []string{"token", "api_host", "api_protocol", "ca_cert"} {
		value, err := d.cfg.Get(glinstance.DefaultHostname, key)
		require.NoError(t, err)
		require.NoError(t, d.cfg.Set(host, key, value))
	}
	glab := writeGlab(t, filepath.Join(t.TempDir(), "glab"))
	mExec := withSystemd(t, d, glab)
	expectTimerInstall(mExec)
	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec), cmdtest.WithDefaultHostname(host))("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	var gitlabHost string
	var args []string
	for line := range strings.Lines(readFile(t, d.repo(t).serviceFile())) {
		line = strings.TrimSuffix(line, "\n")
		if v, ok := strings.CutPrefix(line, `Environment="GITLAB_HOST=`); ok {
			gitlabHost = strings.TrimSuffix(v, `"`)
		}
		if v, ok := strings.CutPrefix(line, "ExecStart="); ok {
			for arg := range strings.FieldsSeq(v) {
				args = append(args, strings.Trim(arg, `"`))
			}
		}
	}
	require.Equal(t, host, gitlabHost)
	require.Equal(t, glab, args[0])
	require.Equal(t, []string{"artifact-central", "login"}, args[1:3])

	// No executor expectations: a refresh installs no timer.
	exec := d.rebuild(t, cmdtest.WithExecutor(cmdtest.NewMockExecutor(gomock.NewController(t))), cmdtest.WithDefaultHostname(gitlabHost))
	out, err := exec(strings.Join(args[3:], " "))
	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "Refreshed the token for dnf repository rpm-internal.")
}

func TestLogin_DNF_ServiceUnitEscapesWhatSystemdExpands(t *testing.T) {
	t.Parallel()
	repo, err := artifactcentral.ParseRPMRepository("https://ar.example.com/acme/rpm/r")
	require.NoError(t, err)

	service := dnfRepo{repo: repo}.serviceUnit(`/opt/my $HOME/100%/glab`, "/etc/glab \"cfg\" 50%\n[Service]", "gitlab.example.com")

	assert.Contains(t, string(service), `Environment="GLAB_CONFIG_DIR=/etc/glab \"cfg\" 50%%\n[Service]"`+"\n")
	assert.Contains(t, string(service), `ExecStart="/opt/my $$HOME/100%%/glab" artifact-central login --dnf`)
}

func TestLogin_DNF_SystemctlFailureIsAnError(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, writeGlab(t, filepath.Join(t.TempDir(), "glab")))
	mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"daemon-reload"}, nil).Return([]byte("Failed to connect to bus"), errors.New("exit status 1"))

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "configured the repository, but no timer refreshes its token: systemctl daemon-reload: exit status 1\nFailed to connect to bus")
	assert.FileExists(t, d.repo(t).repoFile())
}

func TestLogin_DNF_FailedFirstRefreshIsAnError(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, writeGlab(t, filepath.Join(t.TempDir(), "glab")))
	gomock.InOrder(
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"daemon-reload"}, nil).Return(nil, nil),
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"enable", "--now", "glab-dnf-rpm-internal.timer"}, nil).Return(nil, nil),
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"start", "glab-dnf-rpm-internal.service"}, nil).Return([]byte("Job failed"), errors.New("exit status 1")),
	)

	out, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "configured the repository, but no timer refreshes its token: systemctl start glab-dnf-rpm-internal.service: exit status 1\nJob failed")
	require.ErrorContains(t, err, "see `journalctl -u glab-dnf-rpm-internal.service`")
	assert.NotContains(t, out.OutBuf.String(), "Installed")
}

func TestLogin_DNF_NoRefreshTimerRemovesAnInstalledTimer(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, writeGlab(t, filepath.Join(t.TempDir(), "glab")))
	repo := d.repo(t)
	installTimerUnits(t, d)
	gomock.InOrder(
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"disable", "--now", "glab-dnf-rpm-internal.timer"}, nil).Return(nil, nil),
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"daemon-reload"}, nil).Return(nil, nil),
	)

	out, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --no-refresh-timer --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Contains(t, out.OutBuf.String(), "Removed glab-dnf-rpm-internal.timer.")
	assert.NoFileExists(t, repo.serviceFile())
	assert.NoFileExists(t, repo.timerFile())
}

func TestLogin_DNF_NoRefreshTimerRemovalFailureWritesNothing(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, writeGlab(t, filepath.Join(t.TempDir(), "glab")))
	repo := d.repo(t)
	installTimerUnits(t, d)
	mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"disable", "--now", "glab-dnf-rpm-internal.timer"}, nil).Return([]byte("Failed to connect to bus"), errors.New("exit status 1"))

	out, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --no-refresh-timer --registry " + d.repoURL)

	require.ErrorContains(t, err, "could not remove the refresh timer of dnf repository rpm-internal: systemctl disable --now glab-dnf-rpm-internal.timer: exit status 1\nFailed to connect to bus")
	assert.NotContains(t, err.Error(), "configured")
	assert.NoFileExists(t, repo.repoFile())
	assert.NoFileExists(t, repo.varFile())
	assert.NotContains(t, out.OutBuf.String(), "Configured")
	assert.FileExists(t, repo.timerFile())
}

func TestLogin_DNF_NoRefreshTimer(t *testing.T) {
	d := newDNFTest(t)
	// No expectations: any systemctl call fails the test.
	mExec := withSystemd(t, d, writeGlab(t, filepath.Join(t.TempDir(), "glab")))

	out, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --no-refresh-timer --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Contains(t, out.OutBuf.String(), "Nothing refreshes the token: run this command again before it expires.")
	assert.Empty(t, out.Stderr())
	assertNoUnits(t, d)
}

func loginOnce(t *testing.T, d *dnfTest) {
	t.Helper()
	_, err := d.exec("--dnf --no-refresh-timer --registry " + d.repoURL)
	require.NoError(t, err)
}

func TestLogin_DNF_RefreshWritesTheTokenAndLeavesUnchangedKeys(t *testing.T) {
	d := newDNFTest(t)
	loginOnce(t, d)
	repo := d.repo(t)
	require.NoError(t, os.WriteFile(repo.varFile(), []byte("old-token"), 0o600))
	keyBefore, err := os.Stat(repo.keyFile())
	require.NoError(t, err)
	repoFileBefore := readFile(t, repo.repoFile())

	// No executor expectations: a refresh installs no timer.
	exec := d.rebuild(t, cmdtest.WithExecutor(cmdtest.NewMockExecutor(gomock.NewController(t))))
	out, err := exec("--dnf --refresh --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Equal(t, d.token, readFile(t, repo.varFile()))
	keyAfter, err := os.Stat(repo.keyFile())
	require.NoError(t, err)
	assert.True(t, os.SameFile(keyBefore, keyAfter), "unchanged keys are not rewritten")
	assert.Equal(t, repoFileBefore, readFile(t, repo.repoFile()))
	assert.Equal(t, "✓ Refreshed the token for dnf repository rpm-internal. It expires at "+d.expiresAt.Format(time.RFC3339)+".\n", out.OutBuf.String())
	assert.Len(t, d.exchanges(), 2)
}

func TestLogin_DNF_RefreshFollowsAKeyRotation(t *testing.T) {
	d := newDNFTest(t)
	loginOnce(t, d)
	d.registry.Settings = []map[string]any{rpmregistrytest.Selects(rpmregistrytest.KeyAFingerprint, rpmregistrytest.KeyBFingerprint)}
	d.registry.KeyFile = append(rpmregistrytest.KeyA(), rpmregistrytest.KeyB()...)

	out, err := d.exec("--dnf --refresh --registry " + d.repoURL)
	require.NoError(t, err)

	assertKeyFile(t, d.repo(t).keyFile(), rpmregistrytest.KeyAFingerprint, rpmregistrytest.KeyBFingerprint)
	assert.Contains(t, out.OutBuf.String(), "Updated the keys in "+d.repo(t).keyFile()+".")
}

func TestLogin_DNF_RefreshKeepsTrustedKeysOnAMismatch(t *testing.T) {
	d := newDNFTest(t)
	loginOnce(t, d)
	repo := d.repo(t)
	require.NoError(t, os.WriteFile(repo.varFile(), []byte("old-token"), 0o600))
	d.registry.KeyFile = rpmregistrytest.KeyB()

	_, err := d.exec("--dnf --refresh --registry " + d.repoURL)

	require.ErrorContains(t, err, "refreshed the token, but kept the keys in "+repo.keyFile()+": "+d.repoURL+"/repodata/repomd.xml.key: the key file serves keys "+rpmregistrytest.KeyBFingerprint)
	assert.Equal(t, d.token, readFile(t, repo.varFile()))
	assertKeyFile(t, repo.keyFile(), rpmregistrytest.KeyAFingerprint)
}

func TestLogin_DNF_RefreshNeedsAConfiguredRepository(t *testing.T) {
	d := newDNFTest(t)

	_, err := d.exec("--dnf --refresh --registry " + d.repoURL)

	require.ErrorContains(t, err, "run `glab artifact-central login --dnf` to configure the repository first")
	assert.Empty(t, d.exchanges(), "refused before a token is minted")
	assert.NoDirExists(t, d.host.varsDir)
}

func TestLogin_DNF_UnfindableGlabInstallsNoTimer(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, "")
	d.host.executable = func() (string, error) { return "", errors.New("readlink /proc/self/exe: no such file") }

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "could not find the running glab: readlink /proc/self/exe")
	assert.Empty(t, d.exchanges(), "refused before a token is minted")
	assertNoUnits(t, d)
}

func TestLogin_DNF_TimerRefusesAGlabOthersCanWrite(t *testing.T) {
	d := newDNFTest(t)
	glab, dir := writeUnsafeGlab(t)
	mExec := withSystemd(t, d, glab)

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "the refresh timer would run as root with "+glab+", but "+dir+" is writable by group or others")
	assert.Empty(t, d.exchanges(), "refused before a token is minted")
	assert.NoFileExists(t, d.repo(t).repoFile())
}

// TestLogin_DNF_TimerRefusesAStickyDirectory pins that a sticky directory,
// like /tmp, is refused: once root's entry in it is gone, as after a reboot,
// any user can create it.
func TestLogin_DNF_TimerRefusesAStickyDirectory(t *testing.T) {
	d := newDNFTest(t)
	dir := filepath.Join(t.TempDir(), "tmp")
	glab := writeGlab(t, filepath.Join(dir, "own", "glab"))
	require.NoError(t, os.Chmod(dir, 0o777|os.ModeSticky))
	mExec := withSystemd(t, d, glab)

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, dir+" is writable by group or others")
	assert.Empty(t, d.exchanges())
}

// TestLogin_DNF_TimerRefusesAConfigFileOthersCanWrite pins that the files in
// the configuration directory are checked, not only the directory: glab
// checks the mode of config.yml but not its owner.
func TestLogin_DNF_TimerRefusesAConfigFileOthersCanWrite(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, "/bin/sh")
	configDir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", configDir)
	file := filepath.Join(configDir, "aliases.yml")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.NoError(t, os.Chmod(file, 0o666))

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, file+" is writable by group or others")
	assert.Empty(t, d.exchanges())
}

// TestLogin_DNF_TimerChecksWhereAConfigFileSymlinkLeads pins that config.yml
// reached through a symlink is checked where it leads.
func TestLogin_DNF_TimerChecksWhereAConfigFileSymlinkLeads(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, "/bin/sh")
	shared := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(shared, "config.yml"), nil, 0o600))
	require.NoError(t, os.Chmod(shared, 0o777))
	configDir := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(shared, "config.yml"), filepath.Join(configDir, "config.yml")))
	t.Setenv("GLAB_CONFIG_DIR", configDir)

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "shared is writable by group or others")
	assert.Empty(t, d.exchanges())
}

func TestLogin_DNF_TimerRefusesAGlabAnotherUserOwns(t *testing.T) {
	d := newDNFTest(t)
	glab := writeGlab(t, filepath.Join(t.TempDir(), "glab"))
	mExec := withSystemd(t, d, glab)
	owner := distrustOwner(t, d, glab)

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, fmt.Sprintf("is owned by uid %d", owner))
	assert.Empty(t, d.exchanges())
}

// TestLogin_DNF_TimerRefusesAConfigDirectoryAnotherUserOwns runs a glab that
// root owns, so only the configuration directory can be refused: under sudo
// that keeps HOME, it is the invoking user's.
func TestLogin_DNF_TimerRefusesAConfigDirectoryAnotherUserOwns(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, "/bin/sh")
	configDir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", configDir)
	distrustOwner(t, d, configDir)

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "the refresh timer would run as root with "+configDir+", but ")
	assert.ErrorContains(t, err, "set GLAB_CONFIG_DIR to such a directory, or pass --no-refresh-timer")
}

func TestLogin_DNF_TimerPinsAnAbsoluteConfigDirectory(t *testing.T) {
	d := newDNFTest(t)
	glab := writeGlab(t, filepath.Join(t.TempDir(), "glab"))
	mExec := withSystemd(t, d, glab)
	expectTimerInstall(mExec)
	work := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(work, "cfg"), 0o700))
	t.Chdir(work)
	t.Setenv("GLAB_CONFIG_DIR", "cfg")

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	resolvedWork, err := filepath.EvalSymlinks(work)
	require.NoError(t, err)
	service := readFile(t, d.repo(t).serviceFile())
	assert.True(t,
		strings.Contains(service, `Environment="GLAB_CONFIG_DIR=`+filepath.Join(work, "cfg")+`"`) ||
			strings.Contains(service, `Environment="GLAB_CONFIG_DIR=`+filepath.Join(resolvedWork, "cfg")+`"`),
		service)
}

func TestLogin_DNF_RefreshDoesNotCheckWhoWroteTheRepoFile(t *testing.T) {
	d := newDNFTest(t)
	loginOnce(t, d)
	repo := d.repo(t)
	edited := strings.Replace(readFile(t, repo.repoFile()), dnfManagedMarker, "# edited by hand", 1)
	require.NoError(t, os.WriteFile(repo.repoFile(), []byte(edited), 0o644))

	_, err := d.exec("--dnf --refresh --registry " + d.repoURL)

	require.NoError(t, err)
	assert.Equal(t, edited, readFile(t, repo.repoFile()))
}

func TestLogin_DNF_RefreshRecreatesTheKeyDirectory(t *testing.T) {
	d := newDNFTest(t)
	loginOnce(t, d)
	require.NoError(t, os.RemoveAll(d.host.keysDir))

	_, err := d.exec("--dnf --refresh --registry " + d.repoURL)

	require.NoError(t, err)
	assertKeyFile(t, d.repo(t).keyFile(), rpmregistrytest.KeyAFingerprint)
}

// TestLogin_DNF_TimerChecksWhereAConfigSymlinkLeads pins that a configuration
// directory reached through a symlink is checked where it leads: the
// symlink's own mode bits say nothing about who can write the target.
func TestLogin_DNF_TimerChecksWhereAConfigSymlinkLeads(t *testing.T) {
	d := newDNFTest(t)
	mExec := withSystemd(t, d, "/bin/sh")
	shared := filepath.Join(t.TempDir(), "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.Chmod(shared, 0o777))
	link := filepath.Join(t.TempDir(), "glab-cli")
	require.NoError(t, os.Symlink(shared, link))
	t.Setenv("GLAB_CONFIG_DIR", link)

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "is writable by group or others")
	assert.Empty(t, d.exchanges())
}
