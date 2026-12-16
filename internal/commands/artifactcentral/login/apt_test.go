//go:build !integration

package login

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

const aptRegistry = "https://ar.example.com/acme/debian/apt-internal"

// aptExec wires the command to a token exchange that returns wantToken and to
// a registry that serves one selected key, with a temporary directory standing
// in for / and goos for runtime.GOOS. The directory holds an empty etc/apt, as
// a host with apt installed does.
func aptExec(t *testing.T, wantToken, goos string, opts ...cmdtest.FactoryOption) (cmdtest.CmdExecFunc, string, func() int32) {
	t.Helper()

	key := testKey(t, 0)
	return aptExecWith(t, wantToken, goos, &fakeRegistry{
		primary: fingerprintOf(key),
		keyASC:  armorKeys(t, key),
	}, opts...)
}

func aptExecWith(t *testing.T, wantToken, goos string, registry *fakeRegistry, opts ...cmdtest.FactoryOption) (cmdtest.CmdExecFunc, string, func() int32) {
	t.Helper()

	registry.token = wantToken
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc", "apt"), 0o755))
	srv, count := tokenServer(t, wantToken, &wireRequest{})
	exec := tokenexchangetest.NewTestExec(t, srv, func(f cmdutils.Factory) *cobra.Command {
		return newCmd(f, goos, defaultDNFHost(), aptHost{
			aptRoot:            root,
			executable:         func() (string, error) { return "/usr/bin/glab", nil },
			rootOnlyWritable:   rootOwned,
			registryHTTPClient: registry.client(t),
		})
	}, append([]cmdtest.FactoryOption{aptTerminal(t)}, opts...)...)
	return exec, root, count.Load
}

// aptTerminal makes the login print its setup text. It clears INVOCATION_ID
// because a CI runner that systemd started passes it on to the tests.
func aptTerminal(t *testing.T) cmdtest.FactoryOption {
	t.Helper()
	t.Setenv("INVOCATION_ID", "")
	return func(f *cmdtest.Factory) { f.IOStub.IsaTTY = true }
}

// rootOwned stands in for rootOnlyWritable, because the test's temporary
// directories belong to whoever runs the tests.
func rootOwned(string, bool) (string, error) { return "", nil }

func aptToken(t *testing.T) string {
	t.Helper()

	return tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour).Truncate(time.Second)),
	})
}

func authConfPath(root string) string {
	return filepath.Join(root, "etc", "apt", "auth.conf.d", "apt-internal.conf")
}

func TestLogin_Apt_WritesAuthConf(t *testing.T) {
	token := aptToken(t)
	exec, root, count := aptExec(t, token, "linux")

	out, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)
	assert.EqualValues(t, 1, count())

	got, err := os.ReadFile(authConfPath(root))
	require.NoError(t, err)
	assert.Equal(t, "machine ar.example.com/acme/debian/apt-internal/\nlogin token\npassword "+token+"\n", string(got))

	info, err := os.Stat(authConfPath(root))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	assert.Contains(t, out.ErrBuf.String()+out.OutBuf.String(), authConfPath(root))
}

func TestLogin_Apt_EnvironmentTokenWithoutAnExpiry(t *testing.T) {
	clearJobEnv(t)
	const token = "opaque-template-token_123"
	t.Setenv(artifactcentral.TokenEnv, token)
	t.Setenv("CI_SERVER_URL", "https://"+glinstance.DefaultHostname)
	exec, root, count := aptExec(t, token, "linux")

	out, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	assert.EqualValues(t, 0, count())
	got, err := os.ReadFile(authConfPath(root))
	require.NoError(t, err)
	assert.Contains(t, string(got), "password "+token+"\n")
	assert.Contains(t, out.OutBuf.String()+out.ErrBuf.String(), authConfPath(root))
	assert.NotContains(t, out.OutBuf.String()+out.ErrBuf.String(), "expires at")
	assert.NotContains(t, out.OutBuf.String()+out.ErrBuf.String(), "0001-01-01")
}

func TestLogin_Apt_JobTokenSuggestsNoTimer(t *testing.T) {
	clearJobEnv(t)
	const token = "opaque-template-token_123"
	t.Setenv(artifactcentral.TokenEnv, token)
	t.Setenv("CI_SERVER_URL", "https://"+glinstance.DefaultHostname)
	exec, _, _ := aptExec(t, token, "linux")

	out, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	stdout := out.OutBuf.String()
	assert.Contains(t, stdout, "Types: deb\n")
	assert.Contains(t, stdout, "No refresh timer is suggested: the token came from this CI/CD job's credentials, which a timer running outside the job does not have.")
	assert.NotContains(t, stdout, "# /etc/systemd/system/glab-apt-apt-internal.timer\n")
}

func TestLogin_Apt_PrintsTheSourcesEntry(t *testing.T) {
	exec, _, _ := aptExec(t, aptToken(t), "linux")

	out, err := exec("--apt --registry " + aptRegistry + "/")
	require.NoError(t, err)

	stdout := out.OutBuf.String()
	assert.Contains(t, stdout, "/etc/apt/sources.list.d/apt-internal.sources")
	assert.Contains(t, stdout, "URIs: "+aptRegistry+"\n", "the trailing slash must not reach the .sources entry")
	assert.Contains(t, stdout, "Signed-By: /etc/apt/keyrings/apt-internal.asc\n")
	assert.NotContains(t, stdout, "curl", "glab installs the keys itself")
}

func TestLogin_Apt_RewritesAnExistingFile(t *testing.T) {
	exec, root, _ := aptExec(t, aptToken(t), "linux")
	path := authConfPath(root)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("machine old\nlogin token\npassword stale\n"), 0o644))

	_, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(got), "stale")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "a rewrite must tighten a file another tool left readable")
}

// TestLogin_Apt_KeepsAPathPrefixInTheMachine also pins the prefix on both
// registry routes: fakeRegistry matches the exact path.
func TestLogin_Apt_KeepsAPathPrefixInTheMachine(t *testing.T) {
	key := testKey(t, 0)
	registry := &fakeRegistry{prefix: "/prefix", primary: fingerprintOf(key), keyASC: armorKeys(t, key)}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	_, err := exec("--apt --registry https://ar.example.com:8443/prefix/acme/debian/apt-internal")
	require.NoError(t, err)
	assert.EqualValues(t, 1, registry.apiCalls.Load())
	assert.EqualValues(t, 1, registry.keyCalls.Load())

	got, err := os.ReadFile(authConfPath(root))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(got), "machine ar.example.com:8443/prefix/acme/debian/apt-internal/\n"), string(got))
}

func TestLogin_Apt_RejectsAURLThatIsNotADebianRepository(t *testing.T) {
	for _, registry := range []string{
		"https://ar.example.com",
		"https://ar.example.com/acme/npm/apt-internal",
		"https://ar.example.com/debian/apt-internal",
		"https://ar.example.com/acme/debian/apt-internal?x=1",
		"https://ar.example.com/acme/debian/apt-internal#frag",
		"https://ar.example.com/acme/debian/.hidden",
		"https://ar.example.com/acme/debian/apt%20internal",
		"https://ar.example.com/acme/debian/apt-internal/key.asc",
	} {
		t.Run(registry, func(t *testing.T) {
			exec, root, count := aptExec(t, aptToken(t), "linux")

			_, err := exec("--apt --registry " + registry)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid --registry")
			assert.EqualValues(t, 0, count(), "a bad --registry must fail before the exchange")

			_, statErr := os.Stat(filepath.Dir(authConfPath(root)))
			assert.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
}

func TestLogin_Apt_RejectsASchemeOtherThanHTTPS(t *testing.T) {
	for _, scheme := range []string{"http", "ftp", "tor+https"} {
		t.Run(scheme, func(t *testing.T) {
			exec, root, count := aptExec(t, aptToken(t), "linux")

			_, err := exec("--apt --registry " + scheme + "://ar.example.com/acme/debian/apt-internal")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid --registry: must use https, because glab writes the auth.conf entry without a scheme")
			assert.EqualValues(t, 0, count(), "a bad --registry must fail before the exchange")

			_, statErr := os.Stat(filepath.Dir(authConfPath(root)))
			assert.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
}

func TestLogin_Apt_LinuxOnly(t *testing.T) {
	exec, root, count := aptExec(t, aptToken(t), "darwin")

	_, err := exec("--apt --registry " + aptRegistry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Linux only")
	assert.EqualValues(t, 0, count(), "an unsupported platform must fail before the exchange")

	_, statErr := os.Stat(filepath.Dir(authConfPath(root)))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

// TestLogin_Apt_BadRegistryReportedBeforeThePlatform pins the order in
// validateApt: the user hears about the flag they can fix first.
func TestLogin_Apt_BadRegistryReportedBeforeThePlatform(t *testing.T) {
	exec, _, _ := aptExec(t, aptToken(t), "darwin")

	_, err := exec("--apt --registry https://ar.example.com")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --registry")
	assert.NotContains(t, err.Error(), "Linux only")
}

func TestLogin_Apt_TokenWithALineBreakIsRefused(t *testing.T) {
	valid := aptToken(t)
	cut := strings.LastIndex(valid, ".") + 3
	crafted := valid[:cut] + "\n" + valid[cut:]
	exec, root, count := aptExec(t, crafted, "linux")

	_, err := exec("--apt --registry " + aptRegistry)
	require.Error(t, err)
	assert.EqualValues(t, 1, count())

	_, statErr := os.Stat(authConfPath(root))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "a token carrying a line break would add a line to auth.conf")
}

func TestLogin_Apt_PermissionErrorNamesRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write a read-only directory")
	}
	exec, root, count := aptExec(t, aptToken(t), "linux")
	dir := filepath.Join(root, "etc", "apt")
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	_, err := exec("--apt --registry " + aptRegistry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "run this command as root")
	assert.EqualValues(t, 0, count(), "a login that cannot write must fail before the exchange")
}

func TestLogin_Apt_HostWithoutAptFailsBeforeTheExchange(t *testing.T) {
	exec, root, count := aptExec(t, aptToken(t), "linux")
	require.NoError(t, os.Remove(filepath.Join(root, "etc", "apt")))

	_, err := exec("--apt --registry " + aptRegistry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--apt needs apt")
	assert.EqualValues(t, 0, count())

	_, statErr := os.Stat(filepath.Join(root, "etc", "apt"))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "a host without apt must not get an /etc/apt")
}

// TestLogin_Apt_ChecksWriteAccessToTheDirectoryItWrites stubs the access check,
// so it runs the same as root, which can write anywhere, and as any other user.
func TestLogin_Apt_ChecksWriteAccessToTheDirectoryItWrites(t *testing.T) {
	for name, tc := range map[string]struct {
		makeAuthConfD bool
		wantDir       []string
	}{
		"auth.conf.d exists":  {makeAuthConfD: true, wantDir: []string{"etc", "apt", "auth.conf.d"}},
		"auth.conf.d missing": {wantDir: []string{"etc", "apt"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "etc", "apt"), 0o755))
			if tc.makeAuthConfD {
				require.NoError(t, os.Mkdir(filepath.Dir(authConfPath(root)), 0o755))
			}
			var checked string
			o := &options{
				registry: aptRegistry,
				writer:   writerForFlag("apt"),
				goos:     "linux",
				aptHost:  aptHost{aptRoot: root},
				duration: 15 * time.Minute,
				aptWritable: func(dir string) error {
					checked = dir
					return fs.ErrPermission
				},
			}

			err := o.validate()
			require.ErrorIs(t, err, fs.ErrPermission)
			assert.Contains(t, err.Error(), "run this command as root")
			assert.Equal(t, filepath.Join(append([]string{root}, tc.wantDir...)...), checked)
		})
	}
}

// TestAptWriteError covers the permission hint where
// TestLogin_Apt_PermissionErrorNamesRoot cannot reach it: CI runs as root.
func TestAptWriteError(t *testing.T) {
	denied := aptWriteError(fmt.Errorf("creating x: %w", fs.ErrPermission))
	require.ErrorIs(t, denied, fs.ErrPermission)
	assert.Contains(t, denied.Error(), "run this command as root")

	other := fmt.Errorf("creating x: %w", fs.ErrExist)
	assert.Same(t, other, aptWriteError(other))
}

func TestDefaultAptHost_SetsEveryHook(t *testing.T) {
	host := defaultAptHost()

	assert.Equal(t, "/", host.aptRoot)
	assert.NotNil(t, host.executable, "printAptUnits calls it without a nil check")
	assert.NotNil(t, host.rootOnlyWritable, "warnAptUntrusted calls it without a nil check")
}
