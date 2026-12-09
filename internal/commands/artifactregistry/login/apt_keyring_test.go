//go:build !integration

package login

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

// testKeys holds keys generated once per test binary: generation dominates
// the run time of the tests that need a key. Like the registry's keys, they
// have no subkey, which CheckPublicKeys refuses.
var testKeys = sync.OnceValues(func() ([]*openpgp.Entity, error) {
	keys := make([]*openpgp.Entity, 3)
	for i := range keys {
		key, err := openpgp.NewEntity(fmt.Sprintf("test key %d", i), "", "", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
		if err != nil {
			return nil, err
		}
		key.Subkeys = nil
		keys[i] = key
	}
	return keys, nil
})

func testKey(t *testing.T, i int) *openpgp.Entity {
	t.Helper()

	keys, err := testKeys()
	require.NoError(t, err)
	return keys[i]
}

func fingerprintOf(key *openpgp.Entity) string {
	return strings.ToUpper(hex.EncodeToString(key.PrimaryKey.Fingerprint))
}

// armorKeys armors each key in a public key block of its own, the way the
// registry serves key.asc.
func armorKeys(t *testing.T, keys ...*openpgp.Entity) []byte {
	t.Helper()

	var buf bytes.Buffer
	for _, key := range keys {
		w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
		require.NoError(t, err)
		require.NoError(t, key.Serialize(w))
		require.NoError(t, w.Close())
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// fakeRegistry answers the two Artifact Registry routes --apt reads, on any
// host, and answers 401 to a request that does not carry token.
type fakeRegistry struct {
	// token is the exchanged token. aptExecWith sets it to the exchange's.
	token string
	// prefix is the path the registry is served under, such as "/prefix".
	prefix             string
	primary, secondary string
	// apiStatus, when set, answers the repository read instead of a body.
	apiStatus int
	// apiBody is the body sent with apiStatus.
	apiBody string
	keyASC  []byte
	// laterKeyASC, when set, answers every key.asc read after the first.
	laterKeyASC []byte
	// redirect, when set, answers both routes with a redirect to movedPath on
	// the same host over http, which net/http would send Authorization to.
	redirect bool
	apiCalls atomic.Int32
	keyCalls atomic.Int32
	followed atomic.Int32
}

const movedPath = "/moved"

func (r *fakeRegistry) client(t *testing.T) *http.Client {
	t.Helper()

	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		r.serve(t, rec, req)
		return rec.Result(), nil
	})}
}

func (r *fakeRegistry) serve(t *testing.T, w http.ResponseWriter, req *http.Request) {
	t.Helper()

	switch {
	case req.URL.Path == movedPath:
		r.followed.Add(1)
	case r.redirect:
		http.Redirect(w, req, "http://"+req.URL.Host+movedPath, http.StatusFound)
	case req.URL.Path == r.prefix+"/api/v1/acme/repositories/apt-internal":
		r.apiCalls.Add(1)
		if !assert.Equal(t, "Bearer "+r.token, req.Header.Get("Authorization"), "the management API takes the token as Bearer") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.apiStatus != 0 {
			w.WriteHeader(r.apiStatus)
			_, _ = w.Write([]byte(r.apiBody))
			return
		}
		secondary := "null"
		if r.secondary != "" {
			secondary = `"` + r.secondary + `"`
		}
		_, _ = fmt.Fprintf(w, `{"format":"debian","settings":{"signing_key_fingerprint":%q,"secondary_signing_key_fingerprint":%s}}`, r.primary, secondary)
	case req.URL.Path == r.prefix+"/acme/debian/apt-internal/key.asc":
		user, password, ok := req.BasicAuth()
		if !assert.True(t, ok && user == "token" && password == r.token, "client routes take the token as the HTTP Basic password") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.keyCalls.Add(1) > 1 && r.laterKeyASC != nil {
			_, _ = w.Write(r.laterKeyASC)
			return
		}
		_, _ = w.Write(r.keyASC)
	default:
		t.Errorf("unexpected registry request %s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusNotFound)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func keyringPath(root string) string {
	return filepath.Join(root, "etc", "apt", "keyrings", "apt-internal.asc")
}

func readKeyringFingerprints(t *testing.T, root string) []string {
	t.Helper()

	content, err := os.ReadFile(keyringPath(root))
	require.NoError(t, err)

	var fingerprints []string
	for block := range strings.SplitAfterSeq(string(content), "-----END "+openpgp.PublicKeyType+"-----") {
		if strings.TrimSpace(block) == "" {
			continue
		}
		entities, err := openpgp.ReadArmoredKeyRing(strings.NewReader(block))
		require.NoError(t, err)
		for _, entity := range entities {
			fingerprints = append(fingerprints, fingerprintOf(entity))
		}
	}
	return fingerprints
}

func TestLogin_Apt_WritesTheCheckedKeyring(t *testing.T) {
	key := testKey(t, 0)
	registry := &fakeRegistry{primary: fingerprintOf(key), keyASC: armorKeys(t, key)}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	out, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	assert.Equal(t, []string{fingerprintOf(key)}, readKeyringFingerprints(t, root))
	info, err := os.Stat(keyringPath(root))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "apt reads the keyring as the _apt user")
	assert.Contains(t, out.OutBuf.String(), "checked against the fingerprints from the Artifact Registry API")
	assert.EqualValues(t, 1, registry.apiCalls.Load())
}

// TestLogin_Apt_TrustsBothKeysDuringARotation serves each key in a block of its
// own, as the registry does: a parser that reads only the first block fails
// every run of a rotation.
func TestLogin_Apt_TrustsBothKeysDuringARotation(t *testing.T) {
	a, b := testKey(t, 0), testKey(t, 1)
	registry := &fakeRegistry{primary: fingerprintOf(a), secondary: fingerprintOf(b), keyASC: armorKeys(t, a, b)}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	_, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	assert.Equal(t, []string{fingerprintOf(a), fingerprintOf(b)}, readKeyringFingerprints(t, root))
}

// TestLogin_Apt_SameKeyTwiceInTheAPI covers a repository whose primary and
// secondary are the same key, which key.asc serves once.
func TestLogin_Apt_SameKeyTwiceInTheAPI(t *testing.T) {
	key := testKey(t, 0)
	registry := &fakeRegistry{primary: fingerprintOf(key), secondary: strings.ToLower(fingerprintOf(key)), keyASC: armorKeys(t, key)}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	_, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	assert.Equal(t, []string{fingerprintOf(key)}, readKeyringFingerprints(t, root))
}

// TestLogin_Apt_RetriesOneMismatch covers a rotation step that lands between
// the fingerprint read and the key.asc read.
func TestLogin_Apt_RetriesOneMismatch(t *testing.T) {
	a, b := testKey(t, 0), testKey(t, 1)
	registry := &fakeRegistry{primary: fingerprintOf(a), secondary: fingerprintOf(b), keyASC: armorKeys(t, a), laterKeyASC: armorKeys(t, a, b)}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	_, err := exec("--apt --registry " + aptRegistry)
	require.NoError(t, err)

	assert.Equal(t, []string{fingerprintOf(a), fingerprintOf(b)}, readKeyringFingerprints(t, root))
	assert.EqualValues(t, 2, registry.apiCalls.Load())
	assert.EqualValues(t, 2, registry.keyCalls.Load())
}

func TestLogin_Apt_RefusesAKeyringThatDoesNotMatch(t *testing.T) {
	a, b, c := testKey(t, 0), testKey(t, 1), testKey(t, 2)
	for _, tc := range []struct {
		name     string
		registry *fakeRegistry
		wantErr  string
	}{
		{
			name:     "an unexpected key",
			registry: &fakeRegistry{primary: fingerprintOf(a), keyASC: armorKeys(t, a, c)},
			wantErr:  "serves keys " + fingerprintOf(a) + ", " + fingerprintOf(c),
		},
		{
			name:     "a missing key",
			registry: &fakeRegistry{primary: fingerprintOf(a), secondary: fingerprintOf(b), keyASC: armorKeys(t, a)},
			wantErr:  "selects " + fingerprintOf(a) + ", " + fingerprintOf(b),
		},
		{
			name:     "a different key",
			registry: &fakeRegistry{primary: fingerprintOf(a), keyASC: armorKeys(t, c)},
			wantErr:  "serves keys " + fingerprintOf(c),
		},
		{
			name:     "an unexpected key in a block appended to key.asc",
			registry: &fakeRegistry{primary: fingerprintOf(a), keyASC: append(armorKeys(t, a), armorKeys(t, c)...)},
			wantErr:  "serves keys " + fingerprintOf(a) + ", " + fingerprintOf(c),
		},
		{
			name:     "a key served twice",
			registry: &fakeRegistry{primary: fingerprintOf(a), secondary: fingerprintOf(a), keyASC: armorKeys(t, a, a)},
			wantErr:  "served twice",
		},
		{
			name:     "not a key",
			registry: &fakeRegistry{primary: fingerprintOf(a), keyASC: []byte("<html>sign in</html>")},
			wantErr:  "malformed OpenPGP public key",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec, root, _ := aptExecWith(t, aptToken(t), "linux", tc.registry)
			old := []byte("the keyring from the last run")
			require.NoError(t, os.MkdirAll(filepath.Dir(keyringPath(root)), 0o755))
			require.NoError(t, os.WriteFile(keyringPath(root), old, 0o644))

			out, err := exec("--apt --registry " + aptRegistry)
			require.NoError(t, err, "a failed key check with a keyring in place is a warning")
			stderr := out.ErrBuf.String()
			assert.Contains(t, stderr, tc.wantErr)
			assert.Contains(t, stderr, aptRegistry+"/key.asc: ")
			assert.Contains(t, stderr, "glab wrote the apt credential but did not change")
			assert.Contains(t, stderr, "apt keeps trusting the keys already in it")

			got, err := os.ReadFile(keyringPath(root))
			require.NoError(t, err)
			assert.Equal(t, old, got, "a failed check must leave the keyring as it was")
			_, err = os.Stat(authConfPath(root))
			assert.NoError(t, err, "the credential is refreshed even when the key check fails")
		})
	}
}

// TestLogin_Apt_MaskedNotFoundNamesReadRepository pins the hint to the 404:
// the registry masks a read it denies, so a missing read_repository looks
// like a missing repository.
func TestLogin_Apt_MaskedNotFoundNamesReadRepository(t *testing.T) {
	key := testKey(t, 0)
	registry := &fakeRegistry{apiStatus: http.StatusNotFound, keyASC: armorKeys(t, key)}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	_, err := exec("--apt --registry " + aptRegistry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read_repository")
	assert.Contains(t, err.Error(), "--key-fingerprint")

	_, statErr := os.Stat(keyringPath(root))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

// TestLogin_Apt_KeyFailureFailsOnlyWithoutAKeyring covers a failure that
// repeats on every timer run. With a keyring in place, failing would make
// systemd restart the service, and exchange a token, every 30 seconds.
func TestLogin_Apt_KeyFailureFailsOnlyWithoutAKeyring(t *testing.T) {
	key := testKey(t, 0)
	for _, tc := range []struct {
		name        string
		haveKeyring bool
	}{
		{name: "first run", haveKeyring: false},
		{name: "keyring in place", haveKeyring: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := &fakeRegistry{apiStatus: http.StatusNotFound, keyASC: armorKeys(t, key)}
			exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)
			old := []byte("the keyring from the last run")
			if tc.haveKeyring {
				require.NoError(t, os.MkdirAll(filepath.Dir(keyringPath(root)), 0o755))
				require.NoError(t, os.WriteFile(keyringPath(root), old, 0o644))
			}

			out, err := exec("--apt --registry " + aptRegistry)

			_, statErr := os.Stat(authConfPath(root))
			require.NoError(t, statErr, "the credential is refreshed either way")
			if !tc.haveKeyring {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "read_repository")
				return
			}
			require.NoError(t, err)
			assert.Contains(t, out.ErrBuf.String(), "read_repository")
			got, err := os.ReadFile(keyringPath(root))
			require.NoError(t, err)
			assert.Equal(t, old, got)
		})
	}
}

// TestLogin_Apt_ForbiddenShowsTheConditionNotAPermissionHint guards a blocked
// namespace from being reported as a missing permission the caller has.
func TestLogin_Apt_ForbiddenShowsTheConditionNotAPermissionHint(t *testing.T) {
	key := testKey(t, 0)
	registry := &fakeRegistry{
		apiStatus: http.StatusForbidden,
		apiBody:   `{"error":{"code":"namespace_blocked","message":"the namespace is blocked"}}`,
		keyASC:    armorKeys(t, key),
	}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	_, err := exec("--apt --registry " + aptRegistry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "namespace_blocked")
	assert.Contains(t, err.Error(), "the namespace is blocked")
	assert.NotContains(t, err.Error(), "read_repository")

	_, statErr := os.Stat(keyringPath(root))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestLogin_Apt_PinnedMismatchSaysWhatToChange(t *testing.T) {
	a, b := testKey(t, 0), testKey(t, 1)
	registry := &fakeRegistry{apiStatus: http.StatusInternalServerError, keyASC: armorKeys(t, a, b)}
	exec, _, _ := aptExecWith(t, aptToken(t), "linux", registry)

	_, err := exec("--apt --registry " + aptRegistry + " --key-fingerprint " + fingerprintOf(a))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "serves keys "+fingerprintOf(a)+", "+fingerprintOf(b))
	assert.Contains(t, err.Error(), "The fingerprints come from --key-fingerprint")
	assert.EqualValues(t, 1, registry.keyCalls.Load(), "pinned fingerprints do not change, so a mismatch is not retried")
}

// TestNewRegistryAPIClient_RefusesUnverifiedTLS guards the key download from
// inheriting the GitLab host's skip_tls_verify: on an unverified connection,
// anyone on the path could answer both the fingerprints and key.asc.
func TestNewRegistryAPIClient_RefusesUnverifiedTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	hostname := strings.TrimPrefix(server.URL, "https://")
	cfg := config.NewFromString(fmt.Sprintf("---\nhosts:\n  %s:\n    skip_tls_verify: \"true\"\n", hostname))

	client, err := newRegistryAPIClient(cfg, "test-agent", nil)(hostname)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	require.NoError(t, err)
	resp, err := client.HTTPClient().Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "skip_tls_verify must not reach the registry client")
	assert.Contains(t, err.Error(), "certificate")
}

func TestNewRegistryAPIClientWritesHTTPDebugOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	var output bytes.Buffer
	hostname := strings.TrimPrefix(server.URL, "http://")
	client, err := newRegistryAPIClient(config.NewBlankConfig(), "test-agent", &output)(hostname)
	require.NoError(t, err)
	resp, err := client.HTTPClient().Get(server.URL)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	assert.Contains(t, output.String(), "REQUEST:")
	assert.Contains(t, output.String(), "RESPONSE:")
}

// TestLogin_Apt_RunRefusesUnverifiedTLS leaves registryHTTPClient nil, so run
// builds the registry client the way NewCmd wires it.
func TestLogin_Apt_RunRefusesUnverifiedTLS(t *testing.T) {
	key := testKey(t, 0)
	token := aptToken(t)
	registry := &fakeRegistry{token: token, primary: fingerprintOf(key), keyASC: armorKeys(t, key)}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		registry.serve(t, w, r)
	}))
	t.Cleanup(server.Close)

	const hostname = "gitlab.example.com"
	cfg := config.NewFromString(fmt.Sprintf("---\nhosts:\n  %s:\n    skip_tls_verify: \"true\"\n", hostname))
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "etc", "apt"), 0o755))
	srv, _ := tokenServer(t, token, &wireRequest{})
	exec := tokenexchangetest.NewTestExec(t, srv, func(f cmdutils.Factory) *cobra.Command {
		return newCmd(f, "linux", defaultDNFHost(), aptHost{
			aptRoot:          root,
			executable:       func() (string, error) { return "/usr/bin/glab", nil },
			rootOnlyWritable: rootOwned,
		})
	}, cmdtest.WithConfig(cfg), cmdtest.WithDefaultHostname(hostname))

	_, err := exec("--apt --registry " + server.URL + "/acme/debian/apt-internal")
	require.Error(t, err, "skip_tls_verify must not reach the registry client")
	assert.Contains(t, err.Error(), "certificate")
	assert.Zero(t, registry.apiCalls.Load()+registry.keyCalls.Load())

	_, statErr := os.Stat(keyringPath(root))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestLogin_Apt_DoesNotFollowRedirects(t *testing.T) {
	key := testKey(t, 0)
	for name, flags := range map[string]string{
		"the API": "",
		"key.asc": " --key-fingerprint " + fingerprintOf(key),
	} {
		t.Run(name, func(t *testing.T) {
			registry := &fakeRegistry{primary: fingerprintOf(key), keyASC: armorKeys(t, key), redirect: true}
			exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

			_, err := exec("--apt --registry " + aptRegistry + flags)
			require.ErrorContains(t, err, "302 Found")
			assert.Zero(t, registry.followed.Load(), "the token must not follow a redirect")

			_, statErr := os.Stat(keyringPath(root))
			assert.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
}

func TestLogin_Apt_NoFingerprintWritesNoKeyring(t *testing.T) {
	key := testKey(t, 0)
	registry := &fakeRegistry{primary: "", keyASC: armorKeys(t, key)}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	_, err := exec("--apt --registry " + aptRegistry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no signing key fingerprint")

	_, statErr := os.Stat(keyringPath(root))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestLogin_Apt_KeyFingerprintSkipsTheAPI(t *testing.T) {
	key := testKey(t, 0)
	registry := &fakeRegistry{apiStatus: http.StatusInternalServerError, keyASC: armorKeys(t, key)}
	exec, root, _ := aptExecWith(t, aptToken(t), "linux", registry)

	// Lowercase and split in two, the way gpg groups a fingerprint, then
	// repeated in the form the UI shows, which must count as the same key.
	fingerprint := strings.ToLower(fingerprintOf(key))
	grouped := fingerprint[:20] + " " + fingerprint[20:]
	out, err := exec(fmt.Sprintf("--apt --registry %s --key-fingerprint %q --key-fingerprint %s", aptRegistry, grouped, fingerprintOf(key)))
	require.NoError(t, err)

	assert.EqualValues(t, 0, registry.apiCalls.Load())
	assert.Equal(t, []string{fingerprintOf(key)}, readKeyringFingerprints(t, root))
	assert.Contains(t, out.OutBuf.String(), "checked against the fingerprints from --key-fingerprint")
	assert.Contains(t, out.OutBuf.String(), "--key-fingerprint "+fingerprintOf(key)+"\n", "the timer must check against the same fingerprint")
	assert.Equal(t, 1, strings.Count(out.OutBuf.String(), "--key-fingerprint "+fingerprintOf(key)), "the timer gets each fingerprint once")
}

func TestLogin_Apt_InvalidKeyFingerprint(t *testing.T) {
	exec, root, count := aptExec(t, aptToken(t), "linux")

	_, err := exec("--apt --registry " + aptRegistry + " --key-fingerprint 0123")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --key-fingerprint")
	assert.EqualValues(t, 0, count(), "a bad --key-fingerprint must fail before the exchange")

	_, statErr := os.Stat(authConfPath(root))
	assert.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestLogin_KeyFingerprintIgnoredOutsideApt(t *testing.T) {
	setHome(t, t.TempDir())
	srv, _ := tokenServer(t, aptToken(t), &wireRequest{})
	exec := newWriterTestExec(t, srv)

	out, err := exec("--npm --registry https://ar.example.com --key-fingerprint " + fingerprintOf(testKey(t, 0)))
	require.NoError(t, err)
	assert.Contains(t, out.ErrBuf.String(), "--key-fingerprint is ignored outside --apt logins")
}

func TestNormalizeFingerprint(t *testing.T) {
	const want = "0123456789ABCDEF0123456789ABCDEF01234567"
	for _, in := range []string{want, strings.ToLower(want), "0123 4567 89AB CDEF 0123  4567 89AB CDEF 0123 4567"} {
		got, err := normalizeFingerprint(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got)
	}
	for _, in := range []string{"", "0123", want + "00", strings.Replace(want, "0", "G", 1)} {
		_, err := normalizeFingerprint(in)
		assert.Error(t, err, in)
	}
}
