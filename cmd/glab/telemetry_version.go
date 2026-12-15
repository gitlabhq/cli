package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	goversion "github.com/hashicorp/go-version"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

var (
	// telemetryEventMinVersion is the first GitLab release that defines gitlab_cli_command_used.
	telemetryEventMinVersion = goversion.Must(goversion.NewVersion("18.0"))
	// telemetryClientMinVersion is the first GitLab release that declares the
	// client and endpoint properties, such as cli_version and api_endpoint:
	// https://gitlab.com/gitlab-org/gitlab/-/merge_requests/253241
	telemetryClientMinVersion = goversion.Must(goversion.NewVersion("19.4"))
	// telemetryAnyPropertyMinVersion is the first GitLab release that drops
	// undeclared properties without reporting an error:
	// https://gitlab.com/gitlab-org/gitlab/-/merge_requests/275778
	telemetryAnyPropertyMinVersion = goversion.Must(goversion.NewVersion("19.7"))
)

// telemetryPropertyMinVersion is the first GitLab release whose event
// definition declares each property. Releases before 19.7 report an error for
// every undeclared property on every command (gitlab-org/cli#8710), so they
// only get the properties their release declares. 19.7 and later get every
// property, so this map needs no new entries.
var telemetryPropertyMinVersion = map[string]*goversion.Version{
	"label":                  telemetryEventMinVersion,
	"property":               telemetryEventMinVersion,
	"command_and_subcommand": telemetryEventMinVersion,
	"cli_version":            telemetryClientMinVersion,
	"platform":               telemetryClientMinVersion,
	"architecture":           telemetryClientMinVersion,
	"coding_agent":           telemetryClientMinVersion,
	"api_endpoint":           telemetryClientMinVersion,
	"http_method":            telemetryClientMinVersion,
}

const instanceVersionTTL = 24 * time.Hour

type instanceVersionEntry struct {
	// Version is empty until a lookup succeeds. A failed refresh keeps the
	// last version. Either way, the next lookup waits for the TTL.
	Version   string    `json:"version,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// instanceVersionCachePath is in ~/.cache/glab-cli on every platform.
func instanceVersionCachePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		dbg.Debug("Could not find the home directory for the GitLab version cache: ", err.Error())
		return filepath.Join(config.ConfigDir(), "instance_versions.json")
	}
	return filepath.Join(home, ".cache", "glab-cli", "instance_versions.json")
}

// instanceVersion returns the GitLab release of the client's host, or nil when
// it isn't known. The result is cached per host for instanceVersionTTL. A failed
// lookup keeps the last known release. When the cache can't be written, there is
// no lookup, so it doesn't repeat on every command.
func instanceVersion(client *gitlab.Client, options ...gitlab.RequestOptionFunc) *goversion.Version {
	host := client.BaseURL().Host
	path := instanceVersionCachePath()
	cache := readInstanceVersions(path)

	entry, ok := cache[host]
	// A CheckedAt in the future, from a wrong clock, would never expire.
	if age := time.Since(entry.CheckedAt); !ok || age < 0 || age > instanceVersionTTL {
		entry.CheckedAt = time.Now()
		cache[host] = entry
		if err := writeInstanceVersions(path, cache); err != nil {
			dbg.Debug("Skipping the GitLab version lookup, because it can't be cached: ", err.Error())
			return parseInstanceVersion(entry.Version)
		}
		if m, _, err := client.Metadata.GetMetadata(options...); err != nil {
			dbg.Debug("Could not get the GitLab version for telemetry: ", err.Error())
		} else {
			entry.Version = m.Version
			cache[host] = entry
			if err := writeInstanceVersions(path, cache); err != nil {
				dbg.Debug("Could not cache the GitLab version for telemetry: ", err.Error())
			}
		}
	}

	return parseInstanceVersion(entry.Version)
}

func parseInstanceVersion(s string) *goversion.Version {
	if s == "" {
		return nil
	}
	v, err := goversion.NewVersion(s)
	if err != nil {
		dbg.Debug("Could not parse the GitLab version for telemetry: ", err.Error())
		return nil
	}
	// go-version thinks "19.4.0-ee" is a prerelease, so return the core version.
	return v.Core()
}

func readInstanceVersions(path string) map[string]instanceVersionEntry {
	cache := map[string]instanceVersionEntry{}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			dbg.Debug("Could not read the GitLab version cache: ", err.Error())
		}
		return cache
	}
	if err := json.Unmarshal(data, &cache); err != nil {
		dbg.Debug("Ignoring the unreadable GitLab version cache: ", err.Error())
		return map[string]instanceVersionEntry{}
	}
	return cache
}

// writeInstanceVersions renames a temporary file into place, so concurrent
// glab processes never read a partial file.
func writeInstanceVersions(path string, cache map[string]instanceVersionEntry) (err error) {
	data, err := json.Marshal(cache) //nolint:forbidigo // writing a cache file, not stdout
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".instance_versions-*")
	if err != nil {
		return err
	}
	defer func() {
		// A successful rename leaves nothing to remove.
		if rmErr := os.Remove(tmp.Name()); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// filterForInstance removes the properties that the instance's release
// doesn't declare. An unknown release gets the properties every release with
// the event declares. It reports false when the release predates the event.
func filterForInstance(event *trackEventOptions, release *goversion.Version) bool {
	if release == nil {
		release = telemetryEventMinVersion
	}
	if release.LessThan(telemetryEventMinVersion) {
		dbg.Debug("Telemetry skipped: the GitLab instance predates the event")
		return false
	}
	if !release.LessThan(telemetryAnyPropertyMinVersion) {
		return true
	}
	for key := range event.AdditionalProperties {
		minVersion, ok := telemetryPropertyMinVersion[key]
		if !ok || release.LessThan(minVersion) {
			delete(event.AdditionalProperties, key)
		}
	}
	return true
}
