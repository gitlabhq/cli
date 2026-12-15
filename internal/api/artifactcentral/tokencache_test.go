//go:build !integration

package artifactcentral

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestCache(t *testing.T) (*TokenCache, string) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "tokens")
	return NewTokenCache(dir), dir
}

func cacheFiles(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestTokenCache_RoundTrip(t *testing.T) {
	cache, _ := newTestCache(t)
	now := time.Now()

	require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: now.Add(time.Hour)}))

	got, ok := cache.GetAttributed("registry.example.com", "42", now)
	require.True(t, ok)
	assert.Equal(t, "secret-token", got.Token)
}

func TestTokenCache_PutReplacesAnEntry(t *testing.T) {
	cache, dir := newTestCache(t)
	now := time.Now()

	require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "first", ExpiresAt: now.Add(time.Hour)}))
	require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "second", ExpiresAt: now.Add(time.Hour)}))

	got, ok := cache.GetAttributed("registry.example.com", "42", now)
	require.True(t, ok)
	assert.Equal(t, "second", got.Token)
	assert.Len(t, cacheFiles(t, dir), 1)
}

func TestTokenCache_GetAttributedHitsWhilePutReplacesTheEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses to rename over a file another handle has open")
	}
	cache, _ := newTestCache(t)
	now := time.Now()
	put := func() error {
		return cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: now.Add(time.Hour), BuildAttribution: true})
	}
	require.NoError(t, put())

	putDone := make(chan error, 1)
	go func() {
		for range 200 {
			if err := put(); err != nil {
				putDone <- err
				return
			}
		}
		putDone <- nil
	}()

	var putErr error
	misses := 0
	for finished := false; !finished; {
		select {
		case putErr = <-putDone:
			finished = true
		default:
		}
		if _, ok := cache.GetAttributed("registry.example.com", "42", now); !ok {
			misses++
		}
	}

	require.NoError(t, putErr)
	assert.Zero(t, misses, "a read between two Puts must still hit")
}

func TestTokenCache_PutLeavesNoTempFileWhenTheRenameFails(t *testing.T) {
	cache, dir := newTestCache(t)
	entry := cache.path("registry.example.com", "42")
	require.NoError(t, os.MkdirAll(entry, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(entry, "occupied"), []byte("x"), 0o600))

	err := cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: time.Now().Add(time.Hour)})

	require.Error(t, err)
	assert.Equal(t, []string{filepath.Base(entry)}, cacheFiles(t, dir))
}

func TestTokenCache_PutRejectsATokenWithoutExpiry(t *testing.T) {
	cache, dir := newTestCache(t)

	require.Error(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token"}))

	_, err := os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestTokenCache_PutRejectsATokenThatExpiresWithinTheMargin(t *testing.T) {
	t.Run("inside the margin", func(t *testing.T) {
		cache, dir := newTestCache(t)

		err := cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: time.Now().Add(30 * time.Second)})

		require.ErrorContains(t, err, "too soon to reuse")
		_, statErr := os.Stat(dir)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("beyond the margin", func(t *testing.T) {
		cache, _ := newTestCache(t)

		require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: time.Now().Add(2 * CacheReuseMargin)}))

		got, ok := cache.GetAttributed("registry.example.com", "42", time.Now())
		require.True(t, ok)
		assert.Equal(t, "secret-token", got.Token)
	})
}

func TestTokenCache_Modes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX modes")
	}

	cache, dir := newTestCache(t)
	require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: time.Now().Add(time.Hour)}))

	dirInfo, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), dirInfo.Mode().Perm())

	files := cacheFiles(t, dir)
	require.Len(t, files, 1)
	fileInfo, err := os.Stat(filepath.Join(dir, files[0]))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fileInfo.Mode().Perm())
}

func TestTokenCache_GetAttributed(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name           string
		attributed     bool
		wantAttributed bool
	}{
		{name: "an attributed entry", attributed: true, wantAttributed: true},
		{name: "an unattributed entry"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cache, _ := newTestCache(t)
			require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: now.Add(time.Hour), BuildAttribution: tc.attributed}))

			got, ok := cache.GetAttributed("registry.example.com", "42", now)
			require.True(t, ok)
			assert.Equal(t, "secret-token", got.Token)
			assert.Equal(t, tc.wantAttributed, got.BuildAttribution)
			assert.WithinDuration(t, now.Add(time.Hour), got.ExpiresAt, time.Second)
		})
	}

	t.Run("a miss reports no attribution", func(t *testing.T) {
		cache, _ := newTestCache(t)

		got, ok := cache.GetAttributed("registry.example.com", "42", now)

		assert.False(t, ok)
		assert.Nil(t, got)
	})
}

func TestTokenCache_PutTightensAnExistingDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX modes")
	}

	cache, dir := newTestCache(t)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Chmod(dir, 0o755))

	require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: time.Now().Add(time.Hour)}))

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestTokenCache_SweepsStaleTempFiles(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name string
		act  func(t *testing.T, cache *TokenCache)
	}{
		{name: "on Put", act: func(t *testing.T, cache *TokenCache) {
			t.Helper()
			require.NoError(t, cache.Put("fresh.example.com", "1", &ExchangeResult{Token: "fresh", ExpiresAt: now.Add(time.Hour)}))
		}},
		{name: "on Get", act: func(t *testing.T, cache *TokenCache) {
			t.Helper()
			_, ok := cache.GetAttributed("nothing.example.com", "1", now)
			assert.False(t, ok)
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cache, dir := newTestCache(t)
			require.NoError(t, os.MkdirAll(dir, 0o700))
			stale := filepath.Join(dir, ".tmp-stale")
			fresh := filepath.Join(dir, ".tmp-fresh")
			for _, path := range []string{stale, fresh} {
				require.NoError(t, os.WriteFile(path, []byte("partial"), 0o600))
			}
			require.NoError(t, os.Chtimes(stale, now.Add(-2*time.Minute), now.Add(-2*time.Minute)))

			tc.act(t, cache)

			assert.NoFileExists(t, stale)
			assert.FileExists(t, fresh)
		})
	}
}

func TestTokenCache_NoTempFileIsLeftBehind(t *testing.T) {
	cache, dir := newTestCache(t)

	require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: time.Now().Add(time.Hour)}))

	assert.Equal(t, []string{filepath.Base(cache.path("registry.example.com", "42"))}, cacheFiles(t, dir))
}

func TestTokenCache_Expiry(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name      string
		expiresAt time.Time
		wantHit   bool
	}{
		{name: "an hour away", expiresAt: now.Add(time.Hour), wantHit: true},
		{name: "just beyond the margin", expiresAt: now.Add(CacheReuseMargin + time.Second), wantHit: true},
		{name: "exactly at the margin", expiresAt: now.Add(CacheReuseMargin)},
		{name: "inside the margin", expiresAt: now.Add(30 * time.Second)},
		{name: "expired", expiresAt: now.Add(-time.Second)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cache, dir := newTestCache(t)
			require.NoError(t, os.MkdirAll(dir, 0o700))
			writeCacheFile(t, cache, "registry.example.com", "42", cacheEntry{Registry: "registry.example.com", JobID: "42", Token: "secret-token", ExpiresAt: tc.expiresAt})

			got, ok := cache.GetAttributed("registry.example.com", "42", now)

			assert.Equal(t, tc.wantHit, ok)
			if tc.wantHit {
				assert.Equal(t, "secret-token", got.Token)
				return
			}
			assert.Nil(t, got)
		})
	}
}

func TestTokenCache_DifferentKeysMiss(t *testing.T) {
	cache, _ := newTestCache(t)
	now := time.Now()
	require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: now.Add(time.Hour)}))

	_, otherJob := cache.GetAttributed("registry.example.com", "43", now)
	_, otherRegistry := cache.GetAttributed("other.example.com", "42", now)

	assert.False(t, otherJob)
	assert.False(t, otherRegistry)
}

func TestTokenCache_NothingStoredMisses(t *testing.T) {
	cache, _ := newTestCache(t)

	_, ok := cache.GetAttributed("registry.example.com", "42", time.Now())

	assert.False(t, ok)
}

func TestTokenCache_MismatchedContentMisses(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name  string
		entry cacheEntry
	}{
		{name: "registry", entry: cacheEntry{Registry: "other.example.com", JobID: "42", Token: "secret-token", ExpiresAt: now.Add(time.Hour)}},
		{name: "job", entry: cacheEntry{Registry: "registry.example.com", JobID: "43", Token: "secret-token", ExpiresAt: now.Add(time.Hour)}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cache, dir := newTestCache(t)
			require.NoError(t, os.MkdirAll(dir, 0o700))
			writeCacheFile(t, cache, "registry.example.com", "42", tc.entry)

			_, ok := cache.GetAttributed("registry.example.com", "42", now)

			assert.False(t, ok)
		})
	}
}

func writeCacheFile(t *testing.T, cache *TokenCache, registry, jobID string, entry cacheEntry) {
	t.Helper()

	data, err := json.Marshal(entry)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cache.path(registry, jobID), data, 0o600))
}

func TestTokenCache_SweepsExpiredAndCorruptEntries(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name string
		act  func(t *testing.T, cache *TokenCache)
	}{
		{name: "on Put", act: func(t *testing.T, cache *TokenCache) {
			t.Helper()
			require.NoError(t, cache.Put("fresh.example.com", "1", &ExchangeResult{Token: "fresh", ExpiresAt: now.Add(time.Hour)}))
		}},
		{name: "on Get", act: func(t *testing.T, cache *TokenCache) {
			t.Helper()
			_, ok := cache.GetAttributed("nothing.example.com", "1", now)
			assert.False(t, ok)
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cache, dir := newTestCache(t)
			require.NoError(t, os.MkdirAll(dir, 0o700))
			writeCacheFile(t, cache, "expired.example.com", "1", cacheEntry{Registry: "expired.example.com", JobID: "1", Token: "old", ExpiresAt: now.Add(-time.Hour)})
			writeCacheFile(t, cache, "valid.example.com", "1", cacheEntry{Registry: "valid.example.com", JobID: "1", Token: "valid", ExpiresAt: now.Add(time.Hour)})
			require.NoError(t, os.WriteFile(cache.path("corrupt.example.com", "1"), []byte("{not json"), 0o600))
			foreign := filepath.Join(dir, "notes.txt")
			require.NoError(t, os.WriteFile(foreign, []byte("keep"), 0o600))

			tc.act(t, cache)

			assert.NoFileExists(t, cache.path("expired.example.com", "1"))
			assert.NoFileExists(t, cache.path("corrupt.example.com", "1"))
			assert.FileExists(t, cache.path("valid.example.com", "1"))
			assert.FileExists(t, foreign)
		})
	}
}

func TestTokenCache_Delete(t *testing.T) {
	cache, _ := newTestCache(t)
	now := time.Now()
	require.NoError(t, cache.Put("registry.example.com", "42", &ExchangeResult{Token: "secret-token", ExpiresAt: now.Add(time.Hour)}))

	require.NoError(t, cache.Delete("registry.example.com", "42"))
	require.NoError(t, cache.Delete("registry.example.com", "42"), "deleting an absent entry is not an error")

	_, ok := cache.GetAttributed("registry.example.com", "42", now)
	assert.False(t, ok)
}

func TestDefaultTokenCacheDir(t *testing.T) {
	home := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CACHE_HOME", xdg)

	dir, err := DefaultTokenCacheDir()

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".cache", "glab-cli", "artifact-registry-tokens"), dir)
	assert.NotContains(t, dir, xdg)
}

func TestJobID(t *testing.T) {
	t.Setenv(ciJobIDEnv, "")
	assert.Empty(t, JobID())

	t.Setenv(ciJobIDEnv, "1234")
	assert.Equal(t, "1234", JobID())
}

func TestIsCIServerHost(t *testing.T) {
	f := newFakeExchange(t, http.StatusCreated, http.StatusCreated)

	t.Run("the CI_SERVER_URL host", func(t *testing.T) {
		assert.True(t, IsCIServerHost(f.Host, f.cfg, "glab-test"))
	})

	t.Run("another host", func(t *testing.T) {
		t.Setenv("CI_SERVER_URL", "http://gitlab.other.example.com")

		assert.False(t, IsCIServerHost(f.Host, f.cfg, "glab-test"))
	})

	t.Run("CI_SERVER_URL unset", func(t *testing.T) {
		t.Setenv("CI_SERVER_URL", "")

		assert.False(t, IsCIServerHost(f.Host, f.cfg, "glab-test"))
	})
}
