//go:build !integration

package login

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/test"
)

// assertJobLogin checks what every login with a token from the job does:
// write that token and install no timer, saying why.
func assertJobLogin(t *testing.T, d *dnfTest, out *test.CmdOut) {
	t.Helper()
	assert.Equal(t, d.token, readFile(t, d.repo(t).varFile()))
	assert.FileExists(t, d.repo(t).repoFile())
	assert.Contains(t, out.OutBuf.String(), "Nothing refreshes the token: it came from this CI/CD job's credentials, which a timer running outside the job does not have.")
	assertNoUnits(t, d)
}

func TestLogin_DNF_PresentsTheIDToken(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	// No expectations: a token from the job installs no timer.
	_, exec := withSystemdExec(t, d)

	out, err := exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	headers := d.exchangeHeaders()
	require.Len(t, headers, 1)
	assert.Equal(t, "Bearer "+testIDToken, headers[0].Get("Authorization"))
	assert.Empty(t, headers[0].Get("Private-Token"))
	assert.Equal(t, 3600, d.exchanges()[0].ExpiresIn)
	assertJobLogin(t, d, out)
	assert.Contains(t, out.OutBuf.String(), "Token expires at "+d.expiresAt.Format(time.RFC3339)+".")
	assert.Empty(t, out.Stderr())
	assert.NotContains(t, out.OutBuf.String(), testIDToken)
}

// TestLogin_DNF_JobCredentialsNeedNoStoredCredential pins that a login that
// has the job's ID token never builds the client for the stored credential,
// which fails for an OAuth2 entry that holds no token.
func TestLogin_DNF_JobCredentialsNeedNoStoredCredential(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	host := apiHost(t, d.gitlab)
	require.NoError(t, d.cfg.Set(host, "token", ""))
	require.NoError(t, d.cfg.Set(host, "is_oauth2", "true"))
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	_, exec := withSystemdExec(t, d)

	out, err := exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	headers := d.exchangeHeaders()
	require.Len(t, headers, 1)
	assert.Equal(t, "Bearer "+testIDToken, headers[0].Get("Authorization"))
	assertJobLogin(t, d, out)
	assert.NotContains(t, out.Stderr(), "OAuth2")
}

func TestLogin_DNF_JobTokenIgnoresDuration(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)

	out, err := d.exec("--dnf --registry " + d.repoURL + " --duration 2h")
	require.NoError(t, err)

	require.Len(t, d.exchanges(), 1)
	assert.Equal(t, 3600, d.exchanges()[0].ExpiresIn)
	assert.Contains(t, out.Stderr(), "--duration is ignored for --dnf logins")
}

func TestLogin_DNF_JobTokenOnAHostWithoutSystemdSaysItCameFromTheJob(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)

	out, err := d.exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Contains(t, out.OutBuf.String(), "Nothing refreshes the token: it came from this CI/CD job's credentials")
	assert.NotContains(t, out.Stderr(), "not running systemd")
	assert.NoDirExists(t, d.host.unitDir)
}

func TestLogin_DNF_UsesTheTokenFromTheEnvironment(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.TokenEnv, d.token)
	_, exec := withSystemdExec(t, d)

	out, err := exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Empty(t, d.exchanges())
	assertJobLogin(t, d, out)
}

func TestLogin_DNF_FallsBackToTheCIJobToken(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	d.rejectIDToken = true
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	t.Setenv("CI_JOB_TOKEN", "job-token-for-tests")
	_, exec := withSystemdExec(t, d)

	out, err := exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	headers := d.exchangeHeaders()
	require.Len(t, headers, 2)
	assert.Equal(t, "job-token-for-tests", headers[1].Get("Job-Token"))
	assert.Empty(t, headers[1].Get("Private-Token"))
	assert.Contains(t, out.Stderr(), "Using CI_JOB_TOKEN")
	assertJobLogin(t, d, out)
}

func TestLogin_DNF_RequiredBuildAttributionWithAnIDToken(t *testing.T) {
	d := newDNFTest(t)
	d.withBuildAttribution(t)
	d.asJob(t)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	_, exec := withSystemdExec(t, d)

	out, err := exec("--dnf --require-build-attribution --registry " + d.repoURL)
	require.NoError(t, err)

	headers := d.exchangeHeaders()
	require.Len(t, headers, 1)
	assert.Equal(t, "Bearer "+testIDToken, headers[0].Get("Authorization"))
	assertJobLogin(t, d, out)
}

// TestLogin_DNF_FailedIDTokenExchangeIsNotAboutTheStoredCredential pins that
// only a failed exchange of the stored credential gets the hint to store one.
func TestLogin_DNF_FailedIDTokenExchangeIsNotAboutTheStoredCredential(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	d.rejectIDToken = true
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)

	_, err := d.exec("--dnf --require-build-attribution --registry " + d.repoURL)

	require.ErrorContains(t, err, "failed to get Artifact Central token: build attribution is required: ID token exchange failed")
	assert.NotContains(t, err.Error(), "--dnf reads only the token stored")
	assert.NoFileExists(t, d.repo(t).varFile())
}

func TestLogin_DNF_JobTokenKeepsAnInstalledTimer(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.TokenEnv, d.token)
	_, exec := withSystemdExec(t, d)
	installTimerUnits(t, d)

	out, err := exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Contains(t, out.Stderr(), "glab-dnf-rpm-internal.timer stays, and its next run replaces this token with one that has no build attribution. Pass --no-refresh-timer to remove it.")
	assert.FileExists(t, d.repo(t).serviceFile())
	assert.FileExists(t, d.repo(t).timerFile())
}

func TestLogin_DNF_RequiredBuildAttributionRefusesAnInstalledTimer(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	_, exec := withSystemdExec(t, d)
	installTimerUnits(t, d)

	_, err := exec("--dnf --require-build-attribution --registry " + d.repoURL)

	require.ErrorContains(t, err, "build attribution is required, but glab-dnf-rpm-internal.timer would replace this token with one that has none. Pass --no-refresh-timer to remove it")
	assert.Empty(t, d.exchanges(), "refused before a token is minted")
	assert.NoFileExists(t, d.repo(t).repoFile())
	assert.FileExists(t, d.repo(t).timerFile())
}

func TestLogin_DNF_RequiredBuildAttributionWithNoRefreshTimerRemovesTheTimer(t *testing.T) {
	d := newDNFTest(t)
	d.withBuildAttribution(t)
	d.asJob(t)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	mExec, exec := withSystemdExec(t, d)
	installTimerUnits(t, d)
	gomock.InOrder(
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"disable", "--now", "glab-dnf-rpm-internal.timer"}, nil).Return(nil, nil),
		mExec.EXPECT().ExecWithCombinedOutput(gomock.Any(), "systemctl", []string{"daemon-reload"}, nil).Return(nil, nil),
	)

	out, err := exec("--dnf --require-build-attribution --no-refresh-timer --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Contains(t, out.OutBuf.String(), "Removed glab-dnf-rpm-internal.timer.")
	assertNoUnits(t, d)
}

// TestLogin_DNF_JobTokenSkipsTheTimerPathCheck pins that a login that
// installs no timer is not refused for what the timer would run.
func TestLogin_DNF_JobTokenSkipsTheTimerPathCheck(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.TokenEnv, d.token)
	glab, _ := writeUnsafeGlab(t)
	mExec := withSystemd(t, d, glab)

	out, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	assertJobLogin(t, d, out)
}

// A token in ARTIFACT_CENTRAL_TOKEN with a space is unusable, so the login
// falls back to the stored credential, and the timer it then installs is
// checked after the exchange.
const unusableEnvToken = "not usable"

func TestLogin_DNF_TimerPathCheckFollowsAFallbackToTheStoredCredential(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.TokenEnv, unusableEnvToken)
	glab, dir := writeUnsafeGlab(t)
	mExec := withSystemd(t, d, glab)

	_, err := d.rebuild(t, cmdtest.WithExecutor(mExec))("--dnf --registry " + d.repoURL)

	require.ErrorContains(t, err, "the refresh timer would run as root with "+glab+", but "+dir+" is writable by group or others")
	headers := d.exchangeHeaders()
	require.Len(t, headers, 1)
	assert.Equal(t, storedToken, headers[0].Get("Private-Token"))
	assert.NoFileExists(t, d.repo(t).repoFile())
	assert.NoFileExists(t, d.repo(t).varFile())
}

func TestLogin_DNF_FallbackToTheStoredCredentialInstallsTheTimer(t *testing.T) {
	d := newDNFTest(t)
	d.asJob(t)
	t.Setenv(artifactcentral.TokenEnv, unusableEnvToken)
	mExec, exec := withSystemdExec(t, d)
	expectTimerInstall(mExec)

	out, err := exec("--dnf --registry " + d.repoURL)
	require.NoError(t, err)

	assert.Equal(t, int(artifactcentral.MaxDuration.Seconds()), d.exchanges()[0].ExpiresIn)
	assert.Contains(t, out.OutBuf.String(), "Installed glab-dnf-rpm-internal.timer")
	assert.NotContains(t, out.OutBuf.String(), "Nothing refreshes the token")
}

// TestLogin_DNF_RefreshIgnoresTheJobsCredentials pins that the refresh
// exchanges the stored credential, as the timer does, even when run in a job.
func TestLogin_DNF_RefreshIgnoresTheJobsCredentials(t *testing.T) {
	d := newDNFTest(t)
	loginOnce(t, d)
	d.asJob(t)
	t.Setenv(artifactcentral.IDTokenEnv, testIDToken)
	t.Setenv(artifactcentral.TokenEnv, "template-token")

	_, err := d.exec("--dnf --refresh --registry " + d.repoURL)
	require.NoError(t, err)

	headers := d.exchangeHeaders()
	require.Len(t, headers, 2)
	assert.Equal(t, storedToken, headers[1].Get("Private-Token"))
	assert.Empty(t, headers[1].Get("Authorization"))
	assert.Equal(t, d.token, readFile(t, d.repo(t).varFile()))
}
