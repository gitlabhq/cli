//go:build !integration

package main

import (
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	goversion "github.com/hashicorp/go-version"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func Test_sendTelemetryData_instanceVersion(t *testing.T) {
	base := []string{"command_and_subcommand", "label", "property"}
	all := []string{"architecture", "cli_version", "coding_agent", "command_and_subcommand", "label", "platform", "property"}

	tests := []struct {
		name          string
		versionStatus int
		versionBody   string
		wantSent      bool
		wantKeys      []string
	}{
		{name: "older than the event", versionStatus: http.StatusOK, versionBody: `{"version":"17.11.3-ee"}`},
		{name: "first release with the event", versionStatus: http.StatusOK, versionBody: `{"version":"18.0.0-ee"}`, wantSent: true, wantKeys: base},
		{name: "event without client properties", versionStatus: http.StatusOK, versionBody: `{"version":"18.11.2-ee"}`, wantSent: true, wantKeys: base},
		{name: "first release with client properties", versionStatus: http.StatusOK, versionBody: `{"version":"19.4.0-ee"}`, wantSent: true, wantKeys: all},
		{name: "last release that rejects undeclared properties", versionStatus: http.StatusOK, versionBody: `{"version":"19.6.3-ee"}`, wantSent: true, wantKeys: all},
		{name: "first release that accepts any property", versionStatus: http.StatusOK, versionBody: `{"version":"19.7.0-ee"}`, wantSent: true, wantKeys: all},
		{name: "unreadable version", versionStatus: http.StatusOK, versionBody: `{"version":"main"}`, wantSent: true, wantKeys: base},
		{name: "version lookup fails", versionStatus: http.StatusForbidden, versionBody: `{"message":"403 Forbidden"}`, wantSent: true, wantKeys: base},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateCache(t)
			f, sent, _ := instanceTelemetryServer(t, tt.versionStatus, tt.versionBody, cmdtest.WithBuildInfo(api.BuildInfo{
				Version:     "v1.2.3",
				CodingAgent: "claude-code",
			}))

			root := &cobra.Command{Use: "glab"}
			mr := &cobra.Command{Use: "mr"}
			view := &cobra.Command{Use: "view"}
			root.AddCommand(mr)
			mr.AddCommand(view)

			sendTelemetryData(f, view)

			events := sent()
			if !tt.wantSent {
				assert.Empty(t, events)
				return
			}
			require.Len(t, events, 1)
			assert.Equal(t, tt.wantKeys, slices.Sorted(maps.Keys(events[0].AdditionalProperties)))
		})
	}
}

// isolateCache gives the test its own home directory, where the version cache
// lives, and returns it.
func isolateCache(t *testing.T) string {
	t.Helper()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows
	return home
}

func Test_sendTelemetryData_gitlabCom(t *testing.T) {
	isolateCache(t)
	f, sent, versionRequests := gitlabComTelemetryServer(t, cmdtest.WithBuildInfo(api.BuildInfo{
		Version:     "v1.2.3",
		CodingAgent: "claude-code",
	}))
	cmd := &cobra.Command{Use: "version"}
	(&cobra.Command{Use: "glab"}).AddCommand(cmd)

	sendTelemetryData(f, cmd)

	events := sent()
	require.Len(t, events, 1)
	assert.Equal(t,
		[]string{"architecture", "cli_version", "coding_agent", "command_and_subcommand", "label", "platform", "property"},
		slices.Sorted(maps.Keys(events[0].AdditionalProperties)))
	assert.Zero(t, versionRequests())
}

func Test_sendTelemetryData_cachesInHomeCacheDir(t *testing.T) {
	// The config directory can be read-only, so the cache must not be there.
	configDir := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", configDir)
	home := isolateCache(t)
	f, _, _ := instanceTelemetryServer(t, http.StatusOK, `{"version":"19.4.0-ee"}`)
	cmd := &cobra.Command{Use: "version"}
	(&cobra.Command{Use: "glab"}).AddCommand(cmd)

	sendTelemetryData(f, cmd)

	assert.FileExists(t, filepath.Join(home, ".cache", "glab-cli", "instance_versions.json"))
	assert.NoFileExists(t, filepath.Join(configDir, "instance_versions.json"))
}

func Test_sendTelemetryData_cachesInstanceVersion(t *testing.T) {
	isolateCache(t)
	f, sent, versionRequests := instanceTelemetryServer(t, http.StatusOK, `{"version":"19.4.0-ee"}`)
	cmd := &cobra.Command{Use: "version"}
	(&cobra.Command{Use: "glab"}).AddCommand(cmd)

	sendTelemetryData(f, cmd)
	sendTelemetryData(f, cmd)
	assert.Len(t, sent(), 2)
	assert.Equal(t, 1, versionRequests())

	// An expired entry is looked up again.
	path := instanceVersionCachePath()
	cache := readInstanceVersions(path)
	for host, entry := range cache {
		entry.CheckedAt = time.Now().Add(-instanceVersionTTL - time.Minute)
		cache[host] = entry
	}
	require.NoError(t, writeInstanceVersions(path, cache))

	sendTelemetryData(f, cmd)
	assert.Equal(t, 2, versionRequests())
}

func Test_sendTelemetryData_cachesFailedLookup(t *testing.T) {
	tests := []struct {
		name          string
		versionStatus int
	}{
		{name: "unauthorized", versionStatus: http.StatusUnauthorized},
		{name: "server error", versionStatus: http.StatusInternalServerError},
		{name: "no answer", versionStatus: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateCache(t)
			f, sent, versionRequests := instanceTelemetryServer(t, tt.versionStatus, `{}`)
			cmd := &cobra.Command{Use: "version"}
			(&cobra.Command{Use: "glab"}).AddCommand(cmd)

			sendTelemetryData(f, cmd)
			// Not an exact count: the transport retries a GET on a closed connection.
			afterFirst := versionRequests()
			sendTelemetryData(f, cmd)

			events := sent()
			require.Len(t, events, 2)
			for _, event := range events {
				assert.Equal(t, []string{"command_and_subcommand", "label", "property"}, slices.Sorted(maps.Keys(event.AdditionalProperties)))
			}
			assert.Equal(t, afterFirst, versionRequests(), "a failed lookup is cached")
		})
	}
}

// cacheInstanceVersion stores an entry for f's host, as a previous command would.
func cacheInstanceVersion(t *testing.T, f cmdutils.Factory, version string, checkedAt time.Time) {
	t.Helper()

	client, err := f.GitLabClient()
	require.NoError(t, err)
	cache := map[string]instanceVersionEntry{client.BaseURL().Host: {Version: version, CheckedAt: checkedAt}}
	require.NoError(t, writeInstanceVersions(instanceVersionCachePath(), cache))
}

func Test_sendTelemetryData_unwritableCacheSkipsLookup(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the user can't write to")
	}
	home := isolateCache(t)
	require.NoError(t, os.Chmod(home, 0o500))
	t.Cleanup(func() { _ = os.Chmod(home, 0o700) })
	f, sent, versionRequests := instanceTelemetryServer(t, http.StatusOK, `{"version":"19.6.0-ee"}`)
	cmd := &cobra.Command{Use: "version"}
	(&cobra.Command{Use: "glab"}).AddCommand(cmd)

	sendTelemetryData(f, cmd)
	sendTelemetryData(f, cmd)

	assert.Zero(t, versionRequests())
	events := sent()
	require.Len(t, events, 2)
	assert.Equal(t, []string{"command_and_subcommand", "label", "property"}, slices.Sorted(maps.Keys(events[0].AdditionalProperties)))
}

func Test_sendTelemetryData_failedRefreshKeepsLastVersion(t *testing.T) {
	isolateCache(t)
	f, sent, versionRequests := instanceTelemetryServer(t, http.StatusInternalServerError, `{}`)
	cacheInstanceVersion(t, f, "18.11.2-ee", time.Now().Add(-instanceVersionTTL-time.Minute))
	cmd := &cobra.Command{Use: "version"}
	(&cobra.Command{Use: "glab"}).AddCommand(cmd)

	sendTelemetryData(f, cmd)
	sendTelemetryData(f, cmd)

	assert.Equal(t, 1, versionRequests())
	events := sent()
	require.Len(t, events, 2)
	assert.Equal(t, []string{"command_and_subcommand", "label", "property"}, slices.Sorted(maps.Keys(events[0].AdditionalProperties)))
	for _, entry := range readInstanceVersions(instanceVersionCachePath()) {
		assert.Equal(t, "18.11.2-ee", entry.Version)
		assert.WithinDuration(t, time.Now(), entry.CheckedAt, time.Minute)
	}
}

func Test_sendTelemetryData_futureCheckedAtExpires(t *testing.T) {
	isolateCache(t)
	f, sent, versionRequests := instanceTelemetryServer(t, http.StatusOK, `{"version":"19.6.0-ee"}`)
	cacheInstanceVersion(t, f, "18.11.2-ee", time.Now().Add(48*time.Hour))
	cmd := &cobra.Command{Use: "version"}
	(&cobra.Command{Use: "glab"}).AddCommand(cmd)

	sendTelemetryData(f, cmd)

	assert.Equal(t, 1, versionRequests())
	events := sent()
	require.Len(t, events, 1)
	assert.Contains(t, events[0].AdditionalProperties, "cli_version")
}

func Test_sendTelemetryData_corruptCache(t *testing.T) {
	isolateCache(t)
	f, sent, versionRequests := instanceTelemetryServer(t, http.StatusOK, `{"version":"19.6.0-ee"}`)
	path := instanceVersionCachePath()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))
	cmd := &cobra.Command{Use: "version"}
	(&cobra.Command{Use: "glab"}).AddCommand(cmd)

	sendTelemetryData(f, cmd)

	assert.Equal(t, 1, versionRequests())
	assert.Len(t, sent(), 1)
	assert.NotEmpty(t, readInstanceVersions(path))
}

func Test_telemetryPropertyMinVersion_coversEveryProperty(t *testing.T) {
	// A property without a minimum version is never sent to a release before 19.7.
	f, _ := telemetryServer(t, cmdtest.WithBuildInfo(api.BuildInfo{CodingAgent: "claude-code"}))
	_, event, ok := buildTelemetryEvent(f, "api", "", "api")
	require.True(t, ok)

	cmd := &cobra.Command{Use: "api"}
	cmd.Flags().StringP("method", "X", "GET", "")
	require.NoError(t, cmd.Flags().Parse([]string{"projects"}))
	maps.Copy(event.AdditionalProperties, apiEventProperties(cmd))

	for key := range event.AdditionalProperties {
		assert.Contains(t, telemetryPropertyMinVersion, key)
	}
}

func Test_filterForInstance_unmappedProperty(t *testing.T) {
	tests := []struct {
		release string
		want    bool
	}{
		{release: "19.6.3", want: false},
		{release: "19.7.0", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.release, func(t *testing.T) {
			event := &trackEventOptions{AdditionalProperties: map[string]string{"label": "mr", "new_property": "x"}}

			require.True(t, filterForInstance(event, goversion.Must(goversion.NewVersion(tt.release))))
			assert.Equal(t, "mr", event.AdditionalProperties["label"])
			_, sent := event.AdditionalProperties["new_property"]
			assert.Equal(t, tt.want, sent)
		})
	}
}

func Test_parseInstanceVersion(t *testing.T) {
	assert.Equal(t, "19.4.0", parseInstanceVersion("19.4.0-ee").String())
	assert.Equal(t, "18.11.2", parseInstanceVersion("18.11.2").String())
	assert.Nil(t, parseInstanceVersion(""))
	assert.Nil(t, parseInstanceVersion("main"))
}
