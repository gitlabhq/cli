package artifactcentral

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

const (
	ciJobIDEnv     = "CI_JOB_ID"
	tempFilePrefix = ".tmp-"
	staleTempAge   = time.Minute
)

// CacheReuseMargin is how long before it expires a token stops being reusable:
// TokenCache refuses to store or return a token that expires within it.
const CacheReuseMargin = tokenExpiryMargin

var cacheEntryNameRe = regexp.MustCompile(`^[0-9a-f]{64}\.json$`)

// IsCIServerHost reports whether host is the CI_SERVER_URL instance, by the
// check TokenFromEnv applies. A TokenCache entry only ever holds a token for
// that instance.
func IsCIServerHost(host string, cfg config.Config, userAgent string) bool {
	bare, err := NewBareClient(host, cfg, userAgent)
	if err != nil {
		dbg.Debugf("%s is not the %s instance: %v", host, ciServerURLEnv, err)
		return false
	}
	if err := checkCIServer(bare, sameServerIgnoringScheme); err != nil {
		dbg.Debugf("%s is not the %s instance: %v", host, ciServerURLEnv, err)
		return false
	}
	return true
}

// JobID returns the ID of the CI/CD job glab runs in, and an empty string
// outside a job.
func JobID() string {
	return os.Getenv(ciJobIDEnv)
}

// DefaultTokenCacheDir returns the per-user directory TokenCache entries live
// in. It ignores XDG_CACHE_HOME, because a pipeline can point that into the
// project directory, which a job's cache or artifacts then upload.
func DefaultTokenCacheDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving home directory: %w", err)
	}
	return filepath.Join(home, ".cache", "glab-cli", "artifact-registry-tokens"), nil
}

// TokenCache stores the token a job's login minted, so the Docker credential
// helper can reuse it instead of exchanging a new one.
type TokenCache struct {
	dir string
}

// NewTokenCache returns a TokenCache that keeps its entries in dir.
func NewTokenCache(dir string) *TokenCache {
	return &TokenCache{dir: dir}
}

type cacheEntry struct {
	Registry         string    `json:"registry"`
	JobID            string    `json:"job_id"`
	Token            string    `json:"token"`
	ExpiresAt        time.Time `json:"expires_at"`
	BuildAttribution bool      `json:"build_attribution"`
}

func (c *TokenCache) path(registry, jobID string) string {
	sum := sha256.Sum256([]byte(registry + "\x00" + jobID))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:])+".json")
}

// Put stores r for registry and jobID, replacing an earlier entry. It also
// removes expired and unreadable entries.
func (c *TokenCache) Put(registry, jobID string, r *ExchangeResult) (err error) {
	if r.ExpiresAt.IsZero() {
		return errors.New("the token carries no expiry")
	}
	if !r.ExpiresAt.After(time.Now().Add(CacheReuseMargin)) {
		return fmt.Errorf("the token expires within %s, too soon to reuse", CacheReuseMargin)
	}
	data, err := json.Marshal(cacheEntry{Registry: registry, JobID: jobID, Token: r.Token, ExpiresAt: r.ExpiresAt, BuildAttribution: r.BuildAttribution}) //nolint:forbidigo // the entry is written to a 0600 file, not to a stream
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(c.dir, 0o700); err != nil {
		return err
	}
	c.sweep(time.Now())

	tmp, err := os.CreateTemp(c.dir, tempFilePrefix+"*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.Remove(tmp.Name()))
		}
	}()
	if _, err = tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if closeErr := tmp.Close(); closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), c.path(registry, jobID))
}

// GetAttributed returns the token stored for registry and jobID when it stays
// valid for more than CacheReuseMargin after now, and false otherwise. It also
// removes expired and unreadable entries.
func (c *TokenCache) GetAttributed(registry, jobID string, now time.Time) (*ExchangeResult, bool) {
	c.sweep(now)

	path := c.path(registry, jobID)
	entry, err := readCacheEntry(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			dbg.Debugf("cached token at %s is ignored: %v", path, err)
		}
		return nil, false
	}
	if entry.Registry != registry || entry.JobID != jobID || !entry.ExpiresAt.After(now.Add(CacheReuseMargin)) {
		return nil, false
	}
	return &ExchangeResult{Token: entry.Token, BuildAttribution: entry.BuildAttribution, ExpiresAt: entry.ExpiresAt}, true
}

// Delete removes the entry for registry and jobID, if there is one.
func (c *TokenCache) Delete(registry, jobID string) error {
	if err := os.Remove(c.path(registry, jobID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (c *TokenCache) sweep(now time.Time) {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			dbg.Debugf("token cache directory %s is not swept: %v", c.dir, err)
		}
		return
	}
	for _, e := range entries {
		path := filepath.Join(c.dir, e.Name())
		if strings.HasPrefix(e.Name(), tempFilePrefix) {
			if info, err := e.Info(); err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > staleTempAge {
				removeCacheFile(path)
			}
			continue
		}
		if !cacheEntryNameRe.MatchString(e.Name()) {
			continue
		}
		entry, err := readCacheEntry(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			dbg.Debugf("token cache file %s is unreadable and removed: %v", path, err)
		}
		if err != nil || !entry.ExpiresAt.After(now) {
			removeCacheFile(path)
		}
	}
}

func removeCacheFile(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		dbg.Debugf("token cache file %s is not removed: %v", path, err)
	}
}

func readCacheEntry(path string) (*cacheEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entry cacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return nil, fmt.Errorf("unreadable cache entry: %w", err)
	}
	return &entry, nil
}
