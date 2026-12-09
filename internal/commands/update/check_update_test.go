//go:build !integration

package update

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/installed"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/skill"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func newTestCheckUpdateCmd(opts ...CheckUpdateOption) cmdtest.CmdFunc {
	return func(f cmdutils.Factory) *cobra.Command {
		defaults := []CheckUpdateOption{
			WithInstallMethodDetector(func() InstallMethod { return InstallMethod{Name: installMethodUnknown} }),
			WithSkillDiscoverer(stubDiscovered(nil)),
		}
		return NewCheckUpdateCmd(f, append(defaults, opts...)...)
	}
}

func TestNewCheckUpdateCmd(t *testing.T) {
	// NOTE: we need to force disable colors, otherwise we'd need ANSI sequences in our test output assertions.
	t.Setenv("NO_COLOR", "true")

	tests := []struct {
		name          string
		version       string
		codingAgent   string
		installMethod InstallMethod
		stdErr        string
	}{
		{
			name:    "same version",
			version: "v1.11.1",
			stdErr:  "You are using the latest version of glab\n",
		},
		{
			name:          "older version, human, homebrew",
			version:       "v1.11.0",
			installMethod: InstallMethod{Name: installMethodHomebrew, UpgradeCommand: homebrewUpgradeCommand},
			stdErr: "\nA new version of glab is available\n" +
				"  v1.11.0 → v1.11.1\n" +
				"  Run: brew upgrade glab\n" +
				"  Release notes: https://gitlab.com/gitlab-org/cli/-/releases/v1.11.1\n",
		},
		{
			name:          "older version, human, unknown install method",
			version:       "v1.11.0",
			installMethod: InstallMethod{Name: installMethodUnknown},
			stdErr: "\nA new version of glab is available\n" +
				"  v1.11.0 → v1.11.1\n" +
				"  Release notes: https://gitlab.com/gitlab-org/cli/-/releases/v1.11.1\n",
		},
		{
			name:          "older version, agent, homebrew",
			version:       "v1.11.0",
			codingAgent:   "claude-code",
			installMethod: InstallMethod{Name: installMethodHomebrew, UpgradeCommand: homebrewUpgradeCommand},
			stdErr:        "[glab] Update available: v1.11.0 → v1.11.1 (installed via homebrew). Suggested upgrade command: `brew upgrade glab`. Release notes: https://gitlab.com/gitlab-org/cli/-/releases/v1.11.1\n",
		},
		{
			name:          "older version, agent, unknown install method",
			version:       "v1.11.0",
			codingAgent:   "claude-code",
			installMethod: InstallMethod{Name: installMethodUnknown},
			stdErr:        "[glab] Update available: v1.11.0 → v1.11.1. Release notes: https://gitlab.com/gitlab-org/cli/-/releases/v1.11.1\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testClient := gitlabtesting.NewTestClient(t)

			// Mock ListReleases
			testClient.MockReleases.EXPECT().
				ListReleases("gitlab-org/cli", gomock.Any()).
				DoAndReturn(func(pid any, opts *gitlab.ListReleasesOptions, options ...gitlab.RequestOptionFunc) ([]*gitlab.Release, *gitlab.Response, error) {
					// Verify pagination options
					assert.Equal(t, int64(1), opts.Page)
					assert.Equal(t, int64(1), opts.PerPage)
					return []*gitlab.Release{
						{
							TagName:    "v1.11.1",
							Name:       "v1.11.1",
							ReleasedAt: new(time.Date(2020, 11, 3, 5, 39, 4, 0, time.UTC)),
						},
					}, nil, nil
				})

			exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(
				WithInstallMethodDetector(func() InstallMethod { return tc.installMethod }),
			), true,
				cmdtest.WithBuildInfo(api.BuildInfo{Version: tc.version, CodingAgent: tc.codingAgent}),
				cmdtest.WithGitLabComClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client))),
			)
			output, err := exec("")

			require.NoError(t, err)
			assert.Empty(t, output.String())
			assert.Equal(t, tc.stdErr, output.Stderr())
		})
	}
}

func TestNewCheckUpdateCmd_error(t *testing.T) {
	t.Parallel()
	testClient := gitlabtesting.NewTestClient(t)

	// Mock ListReleases - returns 404
	notFoundResp := &gitlab.Response{
		Response: &http.Response{StatusCode: http.StatusNotFound},
	}
	testClient.MockReleases.EXPECT().
		ListReleases("gitlab-org/cli", gomock.Any()).
		Return(nil, notFoundResp, errors.New("404 Not Found"))

	exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(), true,
		cmdtest.WithBuildInfo(api.BuildInfo{Version: "1.11.0"}),
		cmdtest.WithGitLabComClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client))),
	)
	output, err := exec("")

	require.Error(t, err)
	assert.Equal(t, `failed checking for glab updates: 404 Not Found`, err.Error())
	assert.Empty(t, output.String())
	assert.Empty(t, output.Stderr())
}

func TestCheckUpdate_GitLabDown(t *testing.T) {
	t.Parallel()
	testClient := gitlabtesting.NewTestClient(t)

	// gitlab.com answers with its HTML maintenance page during an incident, which the
	// API client hands back verbatim inside the error.
	htmlPage := "<!DOCTYPE html>\n<html>\n<head><title>503 Server Unavailable</title></head><body>...</body></html>"
	errResp := &gitlab.ErrorResponse{
		StatusCode: http.StatusServiceUnavailable,
		Message:    "failed to parse unknown error format: " + htmlPage,
		Response:   &http.Response{StatusCode: http.StatusServiceUnavailable},
	}
	testClient.MockReleases.EXPECT().
		ListReleases("gitlab-org/cli", gomock.Any()).
		Return(nil, &gitlab.Response{Response: errResp.Response}, errResp)

	exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(), true,
		cmdtest.WithBuildInfo(api.BuildInfo{Version: "1.11.0"}),
		cmdtest.WithGitLabComClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client))),
	)
	output, err := exec("")

	require.Error(t, err)
	assert.Equal(t, "failed checking for glab updates: gitlab.com responded with HTTP 503", err.Error())
	assert.NotContains(t, err.Error(), "<html>")
	assert.Empty(t, output.String())
	assert.Empty(t, output.Stderr())
}

func TestNewCheckUpdateCmd_no_release(t *testing.T) {
	t.Parallel()
	testClient := gitlabtesting.NewTestClient(t)

	// Mock ListReleases - returns empty list
	testClient.MockReleases.EXPECT().
		ListReleases("gitlab-org/cli", gomock.Any()).
		Return([]*gitlab.Release{}, nil, nil)

	exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(), true,
		cmdtest.WithBuildInfo(api.BuildInfo{Version: "1.11.0"}),
		cmdtest.WithGitLabComClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client))),
	)
	output, err := exec("")

	require.Error(t, err)
	assert.Equal(t, "no release found for glab", err.Error())
	assert.Empty(t, output.String())
	assert.Empty(t, output.Stderr())
}

func TestCheckUpdate_usesInjectedSkillDiscoverer(t *testing.T) {
	t.Parallel()
	testClient := gitlabtesting.NewTestClient(t)

	testClient.MockReleases.EXPECT().
		ListReleases("gitlab-org/cli", gomock.Any()).
		Return([]*gitlab.Release{{TagName: "v1.11.1", Name: "v1.11.1"}}, nil, nil)

	discoverCalled := false
	exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(
		WithSkillDiscoverer(func() ([]installed.Skill, error) {
			discoverCalled = true
			return nil, nil
		}),
	), true,
		cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1"}),
		cmdtest.WithGitLabComClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client))),
	)
	_, err := exec("")

	require.NoError(t, err)
	assert.True(t, discoverCalled)
}

func TestNewCheckUpdateCmd_skillNotificationsDisabled(t *testing.T) {
	t.Setenv("GLAB_NOTIFY_SKILL_UPDATES", "false")
	testClient := gitlabtesting.NewTestClient(t)
	testClient.MockReleases.EXPECT().ListReleases("gitlab-org/cli", gomock.Any()).
		Return([]*gitlab.Release{{TagName: "v1.11.1", Name: "v1.11.1"}}, nil, nil)
	exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(WithSkillDiscoverer(func() ([]installed.Skill, error) {
		t.Error("disabled notifications must skip installed skill discovery")
		return nil, nil
	})), false,
		cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1"}),
		cmdtest.WithGitLabComClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client))),
	)

	output, err := exec("")
	require.NoError(t, err)
	assert.Equal(t, "You are using the latest version of glab\n", output.Stderr())
}

func TestCheckUpdate_throttleSkipsSkillDiscovery(t *testing.T) {
	t.Setenv("GLAB_CHECK_UPDATE", "false")
	cfg := config.NewBlankConfig()
	require.NoError(t, cfg.Set("", "last_update_check_timestamp", time.Now().Format(time.RFC3339)))
	f := cmdtest.NewTestFactory(nil, cmdtest.WithConfig(cfg))
	opts := resolveCheckUpdateOptions(WithSkillDiscoverer(func() ([]installed.Skill, error) {
		t.Error("throttled update checks must skip installed skill discovery")
		return nil, nil
	}))

	require.NoError(t, checkUpdate(f, true, false, opts))
}

func Test_isOlderVersion(t *testing.T) {
	t.Parallel()

	type args struct {
		latestVersion  string
		currentVersion string
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{
			name: "latest is newer",
			args: args{"v1.10.0", "v1.9.1"},
			want: true,
		},
		{
			name: "latest is current",
			args: args{"v1.9.2", "v1.9.2"},
			want: false,
		},
		{
			name: "latest is older",
			args: args{"v1.9.0", "v1.9.2-pre.1"},
			want: false,
		},
		{
			name: "current is prerelease",
			args: args{"v1.9.0", "v1.9.0-pre.1"},
			want: true,
		},
		{
			name: "latest is older (against prerelease)",
			args: args{"v1.9.0", "v1.10.0-pre.1"},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isOlderVersion(tt.args.latestVersion, tt.args.currentVersion); got != tt.want {
				t.Errorf("isOlderVersion(%s, %s) = %v, want %v",
					tt.args.latestVersion, tt.args.currentVersion, got, tt.want)
			}
		})
	}
}

func TestShouldSkipUpdate_NoRun(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		previousCommand string
	}{
		{
			name:            "when previous command is check-update",
			previousCommand: "check-update",
		},
		{
			name:            "when previous command is an alias for check-update",
			previousCommand: "update",
		},
		{
			name:            "when previous command is completion",
			previousCommand: "completion",
		},
		{
			name:            "when previous command is git-credential",
			previousCommand: "git-credential",
		},
		{
			name:            "when previous command is version",
			previousCommand: "version",
		},
		{
			name:            "when previous command is -v",
			previousCommand: "-v",
		},
		{
			name:            "when previous command is --version",
			previousCommand: "--version",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.True(t, ShouldSkipUpdate(tt.previousCommand))
		})
	}
}

func Test_isEnvForcingUpdate(t *testing.T) {
	tests := []struct {
		name        string
		envVarKey   string
		envVarVal   string
		forceUpdate bool
	}{
		{
			name:        "when the GLAB_CHECK_UPDATE value is true",
			envVarKey:   "GLAB_CHECK_UPDATE",
			envVarVal:   "true",
			forceUpdate: true,
		},
		{
			name:        "when the GLAB_CHECK_UPDATE value is yes",
			envVarKey:   "GLAB_CHECK_UPDATE",
			envVarVal:   "yes",
			forceUpdate: true,
		},
		{
			name:        "when the GLAB_CHECK_UPDATE value is 1",
			envVarKey:   "GLAB_CHECK_UPDATE",
			envVarVal:   "1",
			forceUpdate: true,
		},
		{
			name:        "when GLAB_CHECK_UPDATE is not set",
			forceUpdate: false,
		},
		{
			name:        "when the GLAB_CHECK_UPDATE value is false",
			envVarKey:   "GLAB_CHECK_UPDATE",
			envVarVal:   "false",
			forceUpdate: false,
		},
		{
			name:        "when the GLAB_CHECK_UPDATE value is not a valid option",
			envVarKey:   "GLAB_CHECK_UPDATE",
			envVarVal:   "value-not-supported",
			forceUpdate: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envVarKey != "" {
				t.Setenv(tt.envVarKey, tt.envVarVal)
			} else {
				cmdtest.UnsetEnv(t, "GLAB_CHECK_UPDATE")
			}

			assert.Equal(t, tt.forceUpdate, isEnvForcingUpdate())
		})
	}
}

func Test_checkLastUpdate(t *testing.T) {
	tests := []struct {
		name           string
		lastUpdate     string
		expectedResult bool
		expectError    bool
		envVarKey      string
		envVarVal      string
	}{
		{
			name:           "first time check",
			lastUpdate:     "",
			expectedResult: true,
			expectError:    false,
		},
		{
			name:           "should skip if we checked within the last 24h",
			lastUpdate:     time.Now().Add(-12 * time.Hour).Format(time.RFC3339), // 12h ago
			expectedResult: false,
			expectError:    false,
		},
		{
			name:           "should not skip if we checked more than 24h ago",
			lastUpdate:     time.Now().Add(-48 * time.Hour).Format(time.RFC3339), // 2 days ago
			expectedResult: true,
			expectError:    false,
		},
		{
			name:           "should return error due to invalid timestamp format",
			lastUpdate:     "invalid-timestamp",
			expectedResult: false,
			expectError:    true,
		},
		{
			name:           "should not skip because of GLAB_CHECK_UPDATE=true and last check was 12h ago",
			lastUpdate:     time.Now().Add(-12 * time.Hour).Format(time.RFC3339), // 12h ago
			envVarKey:      "GLAB_CHECK_UPDATE",
			envVarVal:      "true",
			expectedResult: true,
			expectError:    false,
		},
		{
			name:           "should not skip because of GLAB_CHECK_UPDATE=true and last check was 2 days ago",
			lastUpdate:     time.Now().Add(-48 * time.Hour).Format(time.RFC3339), // 2 days ago
			envVarKey:      "GLAB_CHECK_UPDATE",
			envVarVal:      "true",
			expectedResult: true,
			expectError:    false,
		},
		{
			name:           "should not skip because of GLAB_CHECK_UPDATE=false and last check was 12h ago",
			lastUpdate:     time.Now().Add(-12 * time.Hour).Format(time.RFC3339), // 12h ago
			envVarKey:      "GLAB_CHECK_UPDATE",
			envVarVal:      "false",
			expectedResult: false,
			expectError:    false,
		},
		{
			name:           "should not skip because of GLAB_CHECK_UPDATE=false and last check was 2 days ago",
			lastUpdate:     time.Now().Add(-48 * time.Hour).Format(time.RFC3339), // 2 days ago
			envVarKey:      "GLAB_CHECK_UPDATE",
			envVarVal:      "false",
			expectedResult: true,
			expectError:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.envVarKey != "" {
				t.Setenv(tt.envVarKey, tt.envVarVal)
			} else {
				cmdtest.UnsetEnv(t, "GLAB_CHECK_UPDATE")
			}

			dir := t.TempDir()
			f := cmdtest.NewTestFactory(nil,
				func(f *cmdtest.Factory) {
					f.ConfigStub = func() config.Config {
						if tt.lastUpdate != "" {
							return config.NewFromStringInDir(fmt.Sprintf("last_update_check_timestamp: %s", tt.lastUpdate), dir)
						}
						return config.NewBlankConfigInDir(dir)
					}
				},
			)

			result, _, err := checkLastUpdate(f, false, false)

			if tt.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}

			// For first time check, verify timestamp was set
			if tt.name == "first time check" {
				data, err := os.ReadFile(filepath.Join(dir, "config.yml"))
				require.NoError(t, err)
				cfg := config.NewFromString(string(data))
				timestamp, err := cfg.Get("", "last_update_check_timestamp")

				require.NoError(t, err)
				assert.NotEmpty(t, timestamp)

				// Verify the timestamp is in correct format
				_, err = time.Parse(time.RFC3339, timestamp)
				assert.NoError(t, err)
			}
		})
	}
}

func TestPrintUpdateError(t *testing.T) {
	t.Parallel()

	cmd := &cobra.Command{}

	type args struct {
		err   error
		cmd   *cobra.Command
		debug bool
	}
	tests := []struct {
		name    string
		args    args
		wantOut string
	}{
		{
			name: "generic error",
			args: args{
				err:   errors.New("the app exploded"),
				cmd:   cmd,
				debug: false,
			},
			wantOut: "ERROR: the app exploded\n\n",
		},
		{
			name: "DNS error",
			args: args{
				err: fmt.Errorf("DNS error: %w", &net.DNSError{
					Name: "https://gitlab.com/api/v4",
				}),
				cmd:   cmd,
				debug: false,
			},
			wantOut: "x error connecting to https://gitlab.com/api/v4\n\n",
		},
		{
			name: "DNS error with debug",
			args: args{
				err: fmt.Errorf("DNS error: %w", &net.DNSError{
					Name: "https://gitlab.com/api/v4",
				}),
				cmd:   cmd,
				debug: true,
			},
			wantOut: "x error connecting to https://gitlab.com/api/v4\nx lookup https://gitlab.com/api/v4: \n\n",
		},
		{
			name: "Cobra flag error",
			args: args{
				err:   &cmdutils.FlagError{Err: errors.New("unknown flag --foo")},
				cmd:   cmd,
				debug: false,
			},
			wantOut: "ERROR: unknown flag --foo\n\n",
		},
		{
			name: "unknown Cobra command error",
			args: args{
				err:   errors.New("unknown command foo"),
				cmd:   cmd,
				debug: false,
			},
			wantOut: "ERROR: unknown command foo\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			streams, _, _, out := cmdtest.TestIOStreams()
			PrintUpdateError(streams, tt.args.err, tt.args.cmd, tt.args.debug)
			if gotOut := out.String(); gotOut != tt.wantOut {
				t.Errorf("PrintUpdateError() = %q, want %q", gotOut, tt.wantOut)
			}
		})
	}
}

// failingWriteConfig simulates a read-only config directory.
type failingWriteConfig struct {
	config.Config
}

func (failingWriteConfig) Write() error { return errors.New("read-only file system") }

func mockLatestRelease(t *testing.T) cmdtest.FactoryOption {
	t.Helper()
	return mockReleaseResult(t, []*gitlab.Release{{TagName: "v1.11.1", Name: "v1.11.1"}}, nil)
}

func mockReleaseResult(t *testing.T, releases []*gitlab.Release, err error) cmdtest.FactoryOption {
	t.Helper()
	testClient := gitlabtesting.NewTestClient(t)
	testClient.MockReleases.EXPECT().
		ListReleases("gitlab-org/cli", gomock.Any()).
		Return(releases, nil, err)
	return cmdtest.WithGitLabComClient(cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(testClient.Client)))
}

// remoteGetter returns a remote skill getter that serves the same upstream files for every skill.
func remoteGetter(files map[string][]byte) RemoteSkillGetter {
	return func(name string) (skill.Skill, error) {
		return skill.Skill{Name: name, Source: skill.SourceRemote, Files: files}, nil
	}
}

func remoteStale(name string) installed.Skill {
	files := map[string][]byte{"SKILL.md": []byte("stale remote")}
	return installed.Skill{Name: name, Source: skill.SourceRemote, Files: files, Hash: skill.ContentHash(files)}
}

func TestCheckUpdate_agentSkillLine(t *testing.T) {
	name := firstBundledName(t)
	line := "[glab] Installed agent skills are out of date: " + name + ". Suggested command: glab skills update " + name + "\n"

	t.Run("agent gets the line", func(t *testing.T) {
		discover := stubDiscovered([]installed.Skill{bundledStale(name)})
		exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(WithSkillDiscoverer(discover)), false,
			mockLatestRelease(t),
			cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))
		output, err := exec("")
		require.NoError(t, err)
		assert.Equal(t, "You are using the latest version of glab\n"+line, output.Stderr())
	})

	t.Run("human gets no agent line", func(t *testing.T) {
		discover := stubDiscovered([]installed.Skill{bundledStale(name)})
		exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(WithSkillDiscoverer(discover)), false,
			mockLatestRelease(t),
			cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1"}))
		output, err := exec("")
		require.NoError(t, err)
		assert.Equal(t, "You are using the latest version of glab\n", output.Stderr())
	})

	t.Run("bundled and remote are combined and de-duplicated", func(t *testing.T) {
		discover := stubDiscovered([]installed.Skill{bundledStale(name), remoteStale("orbit"), remoteStale(name)})
		ios, _, _, stderr := cmdtest.TestIOStreams()
		f := cmdtest.NewTestFactory(ios,
			mockLatestRelease(t),
			cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))
		require.NoError(t, checkUpdate(f, false, true, resolveCheckUpdateOptions(
			WithSkillDiscoverer(discover),
			WithRemoteSkillGetter(remoteGetter(map[string][]byte{"SKILL.md": []byte("upstream")})),
		)))
		assert.Equal(t,
			"You are using the latest version of glab\n"+
				"[glab] Installed agent skills are out of date: "+name+", orbit. Suggested command: glab skills update --all\n",
			stderr.String())
	})

	t.Run("agent scans installed skills once per check", func(t *testing.T) {
		calls := 0
		discover := func() ([]installed.Skill, error) {
			calls++
			return []installed.Skill{bundledStale(name), remoteStale("orbit")}, nil
		}
		ios, _, _, stderr := cmdtest.TestIOStreams()
		f := cmdtest.NewTestFactory(ios,
			mockLatestRelease(t),
			cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))
		require.NoError(t, checkUpdate(f, true, true, resolveCheckUpdateOptions(
			WithSkillDiscoverer(discover),
			WithRemoteSkillGetter(remoteGetter(map[string][]byte{"SKILL.md": []byte("upstream")})),
		)))
		assert.Equal(t, 1, calls)
		assert.Contains(t, stderr.String(), "out of date: "+name+", orbit.")
	})

	t.Run("notify_skill_updates=false suppresses the line", func(t *testing.T) {
		discover := stubDiscovered([]installed.Skill{bundledStale(name)})
		cfg := config.NewBlankConfig()
		require.NoError(t, cfg.Set("", "notify_skill_updates", "false"))
		exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(WithSkillDiscoverer(discover)), false,
			mockLatestRelease(t),
			cmdtest.WithConfig(cfg),
			cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))
		output, err := exec("")
		require.NoError(t, err)
		assert.Equal(t, "You are using the latest version of glab\n", output.Stderr())
	})
}

func TestCheckUpdate_agentSkillLine_releaseFailure(t *testing.T) {
	name := firstBundledName(t)
	line := "[glab] Installed agent skills are out of date: " + name + ". Suggested command: glab skills update " + name + "\n"

	tests := []struct {
		name     string
		releases []*gitlab.Release
		err      error
		wantErr  string
	}{
		{name: "release fetch fails", err: errors.New("boom"), wantErr: "failed checking for glab updates: boom"},
		{name: "empty release list", releases: []*gitlab.Release{}, wantErr: "no release found for glab"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			discover := stubDiscovered([]installed.Skill{bundledStale(name)})
			exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(WithSkillDiscoverer(discover)), false,
				mockReleaseResult(t, tc.releases, tc.err),
				cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))
			output, err := exec("")
			require.Error(t, err)
			assert.Equal(t, tc.wantErr, err.Error())
			assert.Equal(t, line, output.Stderr())
		})
	}
}

func TestCheckUpdate_skipsRemoteSkillsOnReleaseFailure(t *testing.T) {
	name := firstBundledName(t)

	tests := []struct {
		name       string
		agent      string
		wantStderr string
	}{
		{name: "human", wantStderr: ""},
		{
			name:       "agent still gets bundled skills",
			agent:      "claude-code",
			wantStderr: "[glab] Installed agent skills are out of date: " + name + ". Suggested command: glab skills update " + name + "\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			discover := stubDiscovered([]installed.Skill{bundledStale(name), remoteStale("orbit")})
			ios, _, _, stderr := cmdtest.TestIOStreams()
			f := cmdtest.NewTestFactory(ios,
				mockReleaseResult(t, nil, errors.New("boom")),
				cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: tc.agent}))

			err := checkUpdate(f, false, true, resolveCheckUpdateOptions(
				WithSkillDiscoverer(discover),
				WithRemoteSkillGetter(func(name string) (skill.Skill, error) {
					t.Errorf("remote skill lookup for %q must not run after a release failure", name)
					return skill.Skill{}, errors.New("unexpected")
				}),
			))
			require.EqualError(t, err, "failed checking for glab updates: boom")
			assert.Equal(t, tc.wantStderr, stderr.String())
		})
	}
}

func TestCheckUpdate_withinThrottleWindow(t *testing.T) {
	cmdtest.UnsetEnv(t, "GLAB_CHECK_UPDATE")
	name := firstBundledName(t)
	// A recent timestamp means the throttle is closed; no release mock is set,
	// so any release lookup would fail the test.
	cfg := config.NewFromStringInDir("last_update_check_timestamp: "+time.Now().Add(-time.Hour).Format(time.RFC3339), t.TempDir())
	discover := stubDiscovered([]installed.Skill{bundledStale(name)})
	ios, _, _, stderr := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(ios,
		cmdtest.WithConfig(cfg),
		cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))

	require.NoError(t, checkUpdate(f, true, false, resolveCheckUpdateOptions(WithSkillDiscoverer(discover))))
	assert.Empty(t, stderr.String())
}

func TestCheckUpdate_timestampWriteFailure(t *testing.T) {
	cmdtest.UnsetEnv(t, "GLAB_CHECK_UPDATE")
	name := firstBundledName(t)
	line := "[glab] Installed agent skills are out of date: " + name + ". Suggested command: glab skills update " + name + "\n"

	t.Run("automatic agent check makes no network calls and reports only project skills", func(t *testing.T) {
		tests := []struct {
			name       string
			scope      installed.Scope
			wantStderr string
		}{
			{name: "project skill", scope: installed.ScopeProject, wantStderr: line},
			{name: "global skill", scope: installed.ScopeGlobal, wantStderr: ""},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				stale := bundledStale(name)
				stale.Scope = tc.scope
				orbit := remoteStale("orbit")
				orbit.Scope = installed.ScopeProject
				ios, _, _, stderr := cmdtest.TestIOStreams()
				f := cmdtest.NewTestFactory(ios,
					cmdtest.WithConfig(failingWriteConfig{config.NewBlankConfig()}),
					cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))
				f.GitLabComClientStub = func() (*api.Client, error) {
					t.Error("release fetch must be skipped when the timestamp can't be saved")
					return nil, errors.New("unexpected")
				}
				err := checkUpdate(f, true, false, resolveCheckUpdateOptions(
					WithSkillDiscoverer(stubDiscovered([]installed.Skill{stale, orbit})),
					WithRemoteSkillGetter(func(n string) (skill.Skill, error) {
						t.Errorf("remote skill lookup for %q must be skipped when the timestamp can't be saved", n)
						return skill.Skill{}, errors.New("unexpected")
					}),
				))
				require.NoError(t, err)
				assert.Equal(t, tc.wantStderr, stderr.String())
			})
		}
	})

	t.Run("explicit check still looks up the release", func(t *testing.T) {
		project := bundledStale(name)
		project.Scope = installed.ScopeProject
		global := remoteStale("orbit")
		global.Scope = installed.ScopeGlobal
		discover := stubDiscovered([]installed.Skill{project, global})
		exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(WithSkillDiscoverer(discover), WithRemoteSkillGetter(func(n string) (skill.Skill, error) {
			t.Errorf("remote skill lookup for global skill %q must be skipped when the timestamp can't be saved", n)
			return skill.Skill{}, errors.New("unexpected")
		})), false,
			mockLatestRelease(t),
			cmdtest.WithConfig(failingWriteConfig{config.NewBlankConfig()}),
			cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))
		output, err := exec("")
		require.NoError(t, err)
		assert.Equal(t,
			"You are using the latest version of glab\n"+
				"[glab] Installed agent skills are out of date: "+name+". Suggested command: glab skills update "+name+"\n",
			output.Stderr())
	})

	t.Run("GLAB_CHECK_UPDATE still looks up the release", func(t *testing.T) {
		t.Setenv("GLAB_CHECK_UPDATE", "true")
		project := bundledStale(name)
		project.Scope = installed.ScopeProject
		global := remoteStale("orbit")
		global.Scope = installed.ScopeGlobal
		ios, _, _, stderr := cmdtest.TestIOStreams()
		f := cmdtest.NewTestFactory(ios,
			mockLatestRelease(t),
			cmdtest.WithConfig(failingWriteConfig{config.NewBlankConfig()}),
			cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1", CodingAgent: "claude-code"}))
		err := checkUpdate(f, false, false, resolveCheckUpdateOptions(
			WithSkillDiscoverer(stubDiscovered([]installed.Skill{project, global})),
			WithRemoteSkillGetter(func(n string) (skill.Skill, error) {
				t.Errorf("remote skill lookup for global skill %q must be skipped when the timestamp can't be saved", n)
				return skill.Skill{}, errors.New("unexpected")
			}),
		))
		require.NoError(t, err)
		assert.Equal(t, "You are using the latest version of glab\n"+line, stderr.String())
	})

	t.Run("human still gets the error", func(t *testing.T) {
		discover := stubDiscovered(nil)
		cfg := failingWriteConfig{config.NewBlankConfig()}
		exec := cmdtest.SetupCmdForTest(t, newTestCheckUpdateCmd(WithSkillDiscoverer(discover)), false,
			cmdtest.WithConfig(cfg),
			cmdtest.WithBuildInfo(api.BuildInfo{Version: "v1.11.1"}))
		_, err := exec("")
		require.Error(t, err)
		assert.Equal(t, "read-only file system", err.Error())
	})
}
