//go:build !integration

package cisummary

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/cilog"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/verdict"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestCISummaryNoLogPrintsNoActivity(t *testing.T) {
	t.Chdir(t.TempDir())
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")
	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "no Dependency Firewall activity recorded")
	assert.Empty(t, out.ErrBuf.String())
}

func TestCISummaryRendersBlockedAndExitsNonZero(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".gitlab", "df"), 0o755))
	log := `{"schemaVersion":1,"session":{"command":"npm install foo"},"entries":[` +
		`{"package":"foo","version":"1.2.3","verdict":"blocked","reason":"known malware","status":403}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitlab", "df", "ci-log.json"), []byte(log), 0o644))

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	// The command must render the entry AND fail with the blocked exit code
	// so CI jobs surface policy violations as job failures.
	require.Error(t, err)
	var withCode *cmdutils.ExitError
	require.ErrorAs(t, err, &withCode, "expected *cmdutils.ExitError, got %T", err)
	assert.Equal(t, verdict.BlockedExitCode, withCode.Code)
	assert.Contains(t, out.ErrBuf.String(), "foo")
	assert.Contains(t, out.ErrBuf.String(), "known malware")
}

func TestCISummaryRendersWarningWithoutError(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".gitlab", "df"), 0o755))
	log := `{"schemaVersion":1,"session":{"command":"pip install foo"},"entries":[` +
		`{"package":"foo","version":"1.2.3","verdict":"warning","reason":"license"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitlab", "df", "ci-log.json"), []byte(log), 0o644))

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	// Warnings alone must not fail the command.
	require.NoError(t, err)
	assert.Contains(t, out.OutBuf.String(), "foo")
}

// Not parallel: it changes directory and sets the CI log directory variable.
func TestCISummaryReadsTheJobProxyLogFromAnotherDirectory(t *testing.T) {
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".gitlab", "df"), 0o755))
	log := `{"schemaVersion":1,"session":{"command":"dependency-firewall job-proxy"},"entries":[` +
		`{"package":"left-pad","version":"1.3.0","verdict":"blocked","reason":"malicious","status":403}]}`
	require.NoError(t, os.WriteFile(filepath.Join(project, ".gitlab", "df", "ci-log.json"), []byte(log), 0o644))
	sub := filepath.Join(project, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	t.Chdir(sub)
	t.Setenv(cilog.DirEnv, project)

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	var withCode *cmdutils.ExitError
	require.ErrorAs(t, err, &withCode)
	assert.Equal(t, verdict.BlockedExitCode, withCode.Code)
	assert.Contains(t, out.ErrBuf.String(), "left-pad")
}

// Not parallel: it changes directory and sets the CI log directory variable.
func TestCISummaryReportsTheJobProxysRateLimitPauses(t *testing.T) {
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".gitlab", "df"), 0o755))
	log := `{"schemaVersion":1,"session":{"command":"dependency-firewall job-proxy"},"entries":[` +
		`{"package":"left-pad","version":"1.3.0","verdict":"warning","reason":"license"}],"rateLimitPauses":[` +
		`{"start":"2026-12-10T14:00:00Z","seconds":63,"limit":"dependency_firewall_evaluation"},` +
		`{"start":"2026-12-10T14:01:05Z","seconds":61,"limit":"dependency_firewall_evaluation"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(project, ".gitlab", "df", "ci-log.json"), []byte(log), 0o644))
	t.Chdir(t.TempDir())
	t.Setenv(cilog.DirEnv, project)

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	require.NoError(t, err, "pauses alone don't fail the job")
	assert.Contains(t, out.ErrBuf.String(), "warning: GitLab rate limited Dependency Firewall checks during this job (limit dependency_firewall_evaluation), pausing them 2 times for 2m4s in total.")
}

func TestCISummaryWithOnlyPausesReportsThemAsActivity(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".gitlab", "df"), 0o755))
	log := `{"schemaVersion":1,"session":{"command":"dependency-firewall job-proxy"},"rateLimitPauses":[` +
		`{"start":"2026-12-10T14:00:00Z","seconds":63,"limit":"dependency_firewall_evaluation"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitlab", "df", "ci-log.json"), []byte(log), 0o644))

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	require.NoError(t, err)
	all := out.OutBuf.String() + out.ErrBuf.String()
	assert.NotContains(t, all, "no Dependency Firewall activity recorded")
	assert.Contains(t, all, "pausing them once for 1m3s in total.")
}

func TestCISummaryWithoutPausesPrintsNoPauseNotice(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".gitlab", "df"), 0o755))
	log := `{"schemaVersion":1,"session":{"command":"pip install foo"},"entries":[` +
		`{"package":"foo","version":"1.2.3","verdict":"warning","reason":"license"}]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitlab", "df", "ci-log.json"), []byte(log), 0o644))

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	require.NoError(t, err)
	assert.NotContains(t, out.ErrBuf.String(), "rate limited")
}

func TestPausesNotice(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		pauses []cilog.Pause
		want   string
	}{
		{
			name:   "one pause without a limit name",
			pauses: []cilog.Pause{{Start: "2026-12-10T14:00:00Z", Seconds: 8}},
			want:   "warning: GitLab rate limited Dependency Firewall checks during this job, pausing them once for 8s in total. Package downloads waited during each pause. A check that couldn't wait for the limit to reset used the project's unreachable fallback, or was blocked without one; an allow fallback let its package download without a policy check.",
		},
		{
			name: "two limits",
			pauses: []cilog.Pause{
				{Start: "2026-12-10T14:00:00Z", Seconds: 60, Limit: "a"},
				{Start: "2026-12-10T14:02:00Z", Seconds: 60, Limit: "b"},
				{Start: "2026-12-10T14:04:00Z", Seconds: 60, Limit: "a"},
			},
			want: "warning: GitLab rate limited Dependency Firewall checks during this job (limits a, b), pausing them 3 times for 3m0s in total. Package downloads waited during each pause. A check that couldn't wait for the limit to reset used the project's unreachable fallback, or was blocked without one; an allow fallback let its package download without a policy check.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, pausesNotice(tt.pauses))
		})
	}
}

// Not parallel: it changes directory and sets the CI log directory variable.
func TestCISummaryPrintsTheJobProxyWarningsOnce(t *testing.T) {
	const log = `{"schemaVersion":1,"session":{"command":"dependency-firewall job-proxy"},"proxyWarnings":[` +
		`"warning: dependency firewall request to registry registry.npmjs.org:443 failed: Proxy Authentication Required"]}`
	project, sub := t.TempDir(), t.TempDir()
	for _, dir := range []string{project, sub} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".gitlab", "df"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitlab", "df", "ci-log.json"), []byte(log), 0o644))
	}
	t.Chdir(sub)
	t.Setenv(cilog.DirEnv, project)

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	require.NoError(t, err, "a warning must not fail the job")
	all := out.OutBuf.String() + out.ErrBuf.String()
	assert.Equal(t, 1, strings.Count(all, "registry.npmjs.org:443 failed: Proxy Authentication Required"), "a warning both CI logs hold is printed once")
	assert.NotContains(t, all, "no Dependency Firewall activity recorded")
}

// Not parallel: it changes directory and sets the CI log directory variable.
func TestCISummaryKeepsTheBlockedExitCodeWithProxyWarnings(t *testing.T) {
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".gitlab", "df"), 0o755))
	log := `{"schemaVersion":1,"session":{"command":"dependency-firewall job-proxy"},"entries":[` +
		`{"package":"left-pad","version":"1.3.0","verdict":"blocked","reason":"malicious","status":403}],` +
		`"proxyWarnings":["warning: could not reach registry.npmjs.org:443"]}`
	require.NoError(t, os.WriteFile(filepath.Join(project, ".gitlab", "df", "ci-log.json"), []byte(log), 0o644))
	sub := filepath.Join(project, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	t.Chdir(sub)
	t.Setenv(cilog.DirEnv, project)

	exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
	out, err := exec("")

	var withCode *cmdutils.ExitError
	require.ErrorAs(t, err, &withCode)
	assert.Equal(t, verdict.BlockedExitCode, withCode.Code)
	assert.Contains(t, out.ErrBuf.String(), "could not reach registry.npmjs.org:443")
}
