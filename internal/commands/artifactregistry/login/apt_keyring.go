package login

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/api/artifactregistry"
	"gitlab.com/gitlab-org/cli/internal/fsx"
)

// fingerprintRe matches an OpenPGP v4 fingerprint after normalizeFingerprint.
// S36 stores every signing key fingerprint in this form.
var fingerprintRe = regexp.MustCompile(`^[0-9A-F]{40}$`)

// normalizeFingerprint accepts a fingerprint the way gpg and the UI print it,
// in any case and with spaces between the groups.
func normalizeFingerprint(fingerprint string) (string, error) {
	normalized := strings.ToUpper(strings.Join(strings.Fields(fingerprint), ""))
	if !fingerprintRe.MatchString(normalized) {
		return "", fmt.Errorf("%q is not a 40-character hexadecimal OpenPGP fingerprint", fingerprint)
	}
	return normalized, nil
}

// expectedFingerprints returns --key-fingerprint when the user passed it, and
// otherwise the repository's selected keys from the Artifact Registry API.
func (o *options) expectedFingerprints(ctx context.Context, client *artifactregistry.RegistryClient) ([]string, string, error) {
	if len(o.keyFingerprints) > 0 {
		return o.keyFingerprints, "--key-fingerprint", nil
	}

	selected, err := client.SigningKeyFingerprints(ctx, o.apt.baseURL, o.apt.slug, o.apt.name)
	// The registry masks a denied read as a 404, so a 404 here is either a
	// missing repository or an identity without read_repository. A 403 comes
	// from a namespace condition, and its StatusError already says which.
	var statusErr *artifactregistry.StatusError
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
		return nil, "", fmt.Errorf("%w. Either the repository does not exist, or this identity lacks the read_repository permission that reading its signing key fingerprints needs. In the second case, pass the fingerprints the Artifact Registry UI shows with --key-fingerprint", err)
	}
	if err != nil {
		return nil, "", err
	}

	fingerprints := make([]string, 0, 2)
	for _, fingerprint := range selected.List() {
		normalized, err := normalizeFingerprint(fingerprint)
		if err != nil {
			return nil, "", fmt.Errorf("the Artifact Registry API returned a signing key fingerprint glab cannot check: %w", err)
		}
		if !slices.Contains(fingerprints, normalized) {
			fingerprints = append(fingerprints, normalized)
		}
	}
	return fingerprints, "the Artifact Registry API", nil
}

// installAptKeys downloads key.asc, checks it, and writes the keyring. Any
// failure leaves the existing keyring as it was. It follows no redirect: net/http
// keeps Authorization on a same-host or subdomain redirect, even to http.
func (o *options) installAptKeys(ctx context.Context, token string) error {
	noRedirect := *o.registryHTTPClient
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client := artifactregistry.NewRegistryClient(&noRedirect, token)

	keys, source, err := o.fetchAptKeys(ctx, client)
	// A rotation step can land between the fingerprint read and the key.asc
	// read, so one mismatch is retried before it is reported. Fingerprints from
	// --key-fingerprint do not change between reads.
	if _, mismatch := errors.AsType[*artifactregistry.KeyMismatchError](err); mismatch && len(o.keyFingerprints) == 0 {
		keys, source, err = o.fetchAptKeys(ctx, client)
	}
	if err != nil {
		return err
	}

	path := o.apt.keyringPath(o.aptRoot)
	if err := writeKeyring(path, keys.Armored); err != nil {
		return aptWriteError(err)
	}
	o.io.LogInfof("%s Wrote the public keys %s to %s, checked against the fingerprints from %s.\n",
		o.io.Color().GreenCheck(), strings.Join(keys.Fingerprints, ", "), path, source)
	return nil
}

// fetchAptKeys returns key.asc's keys only if they are exactly the expected
// ones. CheckPublicKeys reads every armored block, as apt does, and armors
// each checked key again, so the keyring holds only what was checked.
func (o *options) fetchAptKeys(ctx context.Context, client *artifactregistry.RegistryClient) (*artifactregistry.PublicKeys, string, error) {
	expected, source, err := o.expectedFingerprints(ctx, client)
	if err != nil {
		return nil, "", err
	}
	armored, err := client.PublicKeys(ctx, o.apt.url)
	if err != nil {
		return nil, "", err
	}
	keys, err := artifactregistry.CheckPublicKeys(armored, expected)
	if err == nil {
		return keys, source, nil
	}

	keyURL := o.apt.url.JoinPath("key.asc").Redacted()
	if _, mismatch := errors.AsType[*artifactregistry.KeyMismatchError](err); mismatch && len(o.keyFingerprints) > 0 {
		// A pinned key set fails every run of a rotation until the flags match
		// what key.asc serves, and the bare mismatch does not say so.
		return nil, "", fmt.Errorf("%s: %w. The fingerprints come from --key-fingerprint: pass one for each key key.asc serves, or leave the flag out to read them from the Artifact Registry API", keyURL, err)
	}
	return nil, "", fmt.Errorf("%s: %w", keyURL, err)
}

// writeKeyring writes a world-readable keyring, because apt verifies
// signatures as the unprivileged _apt user. MkdirAll applies root's umask, so
// a directory glab creates is set to 0755 after: under umask 077, _apt could
// not reach the keyring inside it.
func writeKeyring(path string, content []byte) error {
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			return fmt.Errorf("creating %s: %w", dir, err)
		}
	}
	if err := fsx.WriteWorldReadable(path, content); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}
