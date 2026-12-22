//go:build !integration && unix

package pm

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBundleJobAppConfigIsNoMoreReadableThanTheOriginal(t *testing.T) {
	tests := []struct {
		name                string
		dirMode, configMode fs.FileMode
		wantDir, wantConfig fs.FileMode
	}{
		{name: "readable original", dirMode: 0o755, configMode: 0o644, wantDir: 0o755, wantConfig: 0o644},
		{name: "private original", dirMode: 0o700, configMode: 0o600, wantDir: 0o700, wantConfig: 0o600},
		{name: "world-writable original, as in the ruby image", dirMode: 0o777 | fs.ModeSticky, configMode: 0o666, wantDir: 0o755, wantConfig: 0o644},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newBundleProject(t, "")
			require.NoError(t, os.Chmod(p.config, tt.configMode))
			require.NoError(t, os.Chmod(filepath.Dir(p.config), tt.dirMode))

			appDir, err := BundleJobAppConfig(t.TempDir(), p.root, p.caPath, nil, t.Errorf)
			require.NoError(t, err)

			modeOf := func(path string) fs.FileMode {
				info, err := os.Stat(path)
				require.NoError(t, err)
				return info.Mode() & (fs.ModePerm | fs.ModeSticky)
			}
			assert.Equal(t, tt.wantDir, modeOf(appDir))
			assert.Equal(t, tt.wantConfig, modeOf(filepath.Join(appDir, "config")))
			assert.Equal(t, fs.FileMode(0o644), modeOf(generatedCACert(t, appDir)), "the CA bundle holds only certificates")
			assert.Equal(t, fs.FileMode(0o711), modeOf(filepath.Dir(appDir)), "other users must reach the copy without listing its directory")
		})
	}
}

func TestBundleSetupSkipsUnreadableEntriesOfALocalCADirectory(t *testing.T) {
	p := newBundleProject(t, "")
	certs := filepath.Join(p.root, "corp-certs")
	require.NoError(t, os.MkdirAll(filepath.Join(certs, "sub"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(certs, "corp.pem"), p.userPEM, 0o600))
	require.NoError(t, os.Symlink(filepath.Join(certs, "missing.pem"), filepath.Join(certs, "dangling.0")))
	require.NoError(t, os.Symlink(filepath.Join(certs, "sub"), filepath.Join(certs, "subdir.0")))
	require.NoError(t, os.WriteFile(p.config, []byte("---\nBUNDLE_SSL_CA_CERT: \""+certs+"\"\n"), 0o600))

	res, errOut := bundleSetup(t, p.caPath)
	t.Cleanup(res.stop)

	assert.Empty(t, errOut.String())
	caPEM, err := os.ReadFile(generatedCACert(t, lookupEnv(res.env, "BUNDLE_APP_CONFIG")))
	require.NoError(t, err)
	assert.Equal(t, slices.Concat(p.userPEM, p.proxyPEM), caPEM, "an entry that can't be read must not drop the directory's other certificates")
}

func TestCopyEntryRemovesAPartialCopy(t *testing.T) {
	t.Parallel()
	src, dst := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(src, "plugin", "a"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(src, "plugin", "a", "first"), []byte("x"), 0o600))
	require.NoError(t, syscall.Mkfifo(filepath.Join(src, "plugin", "fifo"), 0o600))

	err := copyEntry(filepath.Join(src, "plugin"), filepath.Join(dst, "plugin"))

	require.Error(t, err)
	assert.NoDirExists(t, filepath.Join(dst, "plugin"), "a failed copy must not leave a partial tree in the user's directory")
}

func TestBundleSetupWritesBackThroughASymlinkedConfig(t *testing.T) {
	p := newBundleProject(t, "")
	original, err := os.ReadFile(p.config)
	require.NoError(t, err)
	target := filepath.Join(p.root, "shared-bundle-config")
	require.NoError(t, os.Rename(p.config, target))
	require.NoError(t, os.Symlink(target, p.config))
	res, _ := bundleSetup(t, p.caPath)
	appConfig := lookupEnv(res.env, "BUNDLE_APP_CONFIG")
	require.NotEmpty(t, appConfig)
	generated, err := os.ReadFile(filepath.Join(appConfig, "config"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(appConfig, "config"), append(generated, "BUNDLE_PATH: \"vendor/bundle\"\n"...), 0o600))

	res.stop()

	info, err := os.Lstat(p.config)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink, "the user's symlinked config must stay a symlink")
	after, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, string(original)+"BUNDLE_PATH: \"vendor/bundle\"\n", string(after))
}
