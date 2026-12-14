//go:build !integration

package policy

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/verdict"
)

type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, a...))
}

func (l *logLines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

// limitedChecker returns a REST checker on the client-go mock whose gate adds
// no jitter, so tests can assert exact pause lengths.
func limitedChecker(t *testing.T, log Logf) (restChecker, *gitlabtesting.TestClient) {
	t.Helper()
	tc := gitlabtesting.NewTestClient(t)
	c := newRESTChecker(tc.Client, log)
	c.gate.jitter = func(time.Duration) time.Duration { return 0 }
	return c, tc
}

func tooManyRequests(header map[string]string) error {
	h := http.Header{}
	for k, v := range header {
		h.Set(k, v)
	}
	return &gitlab.ErrorResponse{
		StatusCode: http.StatusTooManyRequests,
		Response:   &http.Response{StatusCode: http.StatusTooManyRequests, Header: h},
	}
}

func allowed() *gitlab.PackageEvaluation {
	return &gitlab.PackageEvaluation{Outcome: gitlab.DependencyFirewallOutcomeAllowed}
}

// wireClient returns a client-go client whose requests go to rt instead of
// the network, so synctest can time them. It doesn't retry on its own.
func wireClient(t *testing.T, rt roundTripFunc) *gitlab.Client {
	t.Helper()
	client, err := gitlab.NewClient("", gitlab.WithBaseURL("https://gitlab.example.com/api/v4"),
		gitlab.WithHTTPClient(&http.Client{Transport: rt}), gitlab.WithCustomRetryMax(0))
	require.NoError(t, err)
	return client
}

// fallbackChecker returns a caching checker over rt with an allow fallback,
// whose gate adds no jitter.
func fallbackChecker(t *testing.T, rt roundTripFunc) *CachingChecker {
	t.Helper()
	c := newRESTChecker(wireClient(t, rt), nil)
	c.gate.jitter = func(time.Duration) time.Duration { return 0 }
	summary := &Summary{ProjectID: "group/proj", UnreachableFallback: "allow", ExpiresAt: time.Now().Add(time.Hour)}
	return NewCachingChecker(c, nil, WithUnreachableFallback(summary))
}

// stall never answers: it waits for the request's context to end.
func stall(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

func limitedResponse(r *http.Request, retryAfter string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Retry-After": {retryAfter}, "Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"message":"429 Too Many Requests"}`)),
		Request:    r,
	}
}

func withCheckTimeout(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), CheckTimeout)
	t.Cleanup(cancel)
	return ctx
}

func TestRateLimitPausesUntilRetryAfterThenContinues(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var log logLines
		c, tc := limitedChecker(t, log.logf)
		gomock.InOrder(
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(nil, nil, tooManyRequests(map[string]string{"Retry-After": "60", "RateLimit-Name": "dependency_firewall_evaluation"})),
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(&gitlab.PackageEvaluation{Outcome: gitlab.DependencyFirewallOutcomeBlocked, Reason: new("malware")}, nil, nil),
		)
		start := time.Now()

		res, err := c.Check(withCheckTimeout(t), restReq("npm", "left-pad", "1.3.0"))

		require.NoError(t, err)
		assert.Equal(t, verdict.Blocked, res.Verdict)
		assert.Equal(t, "malware", res.Reason)
		assert.Equal(t, 60*time.Second, time.Since(start))
		assert.Equal(t, []string{
			"warning: GitLab rate limited Dependency Firewall checks (limit dependency_firewall_evaluation), pausing them for 1m0s\n",
			"Dependency Firewall checks resumed after GitLab's rate limit.\n",
		}, log.all())
	})
}

func TestRateLimitPausesAreReportedToWithRateLimitPauses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		var pauses []RateLimitPause
		WithRateLimitPauses(func(p RateLimitPause) { pauses = append(pauses, p) })(&c)
		gomock.InOrder(
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(nil, nil, tooManyRequests(map[string]string{"Retry-After": "60", "RateLimit-Name": "dependency_firewall_evaluation"})),
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(allowed(), nil, nil),
		)
		start := time.Now()

		_, err := c.Check(withCheckTimeout(t), restReq("npm", "left-pad", "1.3.0"))

		require.NoError(t, err)
		assert.Equal(t, []RateLimitPause{{Start: start, Wait: time.Minute, Limit: "dependency_firewall_evaluation"}}, pauses)
	})
}

func TestRateLimitUsesRateLimitResetWithoutRetryAfter(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		reset := time.Now().Add(42 * time.Second).Unix()
		gomock.InOrder(
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(nil, nil, tooManyRequests(map[string]string{"RateLimit-Reset": fmt.Sprint(reset)})),
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(allowed(), nil, nil),
		)
		start := time.Now()

		_, err := c.Check(withCheckTimeout(t), restReq("npm", "left-pad", "1.3.0"))

		require.NoError(t, err)
		assert.Equal(t, 42*time.Second, time.Since(start))
	})
}

func TestRateLimitWithoutAWaitBacksOffExponentially(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		gomock.InOrder(
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(nil, nil, tooManyRequests(nil)).Times(3),
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(allowed(), nil, nil),
		)
		start := time.Now()

		_, err := c.Check(withCheckTimeout(t), restReq("npm", "left-pad", "1.3.0"))

		require.NoError(t, err)
		assert.Equal(t, (1+2+4)*time.Second, time.Since(start))
	})
}

func TestRateLimitProbeThatIsStillLimitedPausesAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var log logLines
		c, tc := limitedChecker(t, log.logf)
		limited := tooManyRequests(map[string]string{"Retry-After": "60"})
		gomock.InOrder(
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(nil, nil, limited).Times(2),
			tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
				Return(allowed(), nil, nil),
		)
		start := time.Now()

		_, err := c.Check(withCheckTimeout(t), restReq("npm", "left-pad", "1.3.0"))

		require.NoError(t, err)
		assert.Equal(t, 120*time.Second, time.Since(start))
		assert.Len(t, log.all(), 3, "a pause, a second pause, and the resume")
	})
}

// TestRateLimitPauseIsSharedAndOneCallGoesFirst covers the point of the gate:
// once one call is limited, the others send nothing until the pause ends, and
// then they wait for one call to find the limit lifted.
func TestRateLimitPauseIsSharedAndOneCallGoesFirst(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var log logLines
		c, tc := limitedChecker(t, log.logf)
		var calls atomic.Int32
		probeRelease := make(chan struct{})
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			DoAndReturn(func(any, *gitlab.EvaluatePackageOptions, ...gitlab.RequestOptionFunc) (*gitlab.PackageEvaluation, *gitlab.Response, error) {
				switch calls.Add(1) {
				case 1:
					return nil, nil, tooManyRequests(map[string]string{"Retry-After": "60"})
				case 2:
					<-probeRelease
				}
				return allowed(), nil, nil
			}).Times(5)
		ctx := withCheckTimeout(t)

		var wg sync.WaitGroup
		check := func(name string) {
			wg.Go(func() {
				_, err := c.Check(ctx, restReq("npm", name, "1.0.0"))
				assert.NoError(t, err)
			})
		}
		check("first")
		synctest.Wait()
		require.Equal(t, int32(1), calls.Load(), "the first call was limited")
		for _, name := range []string{"a", "b", "c"} {
			check(name)
		}
		synctest.Wait()
		assert.Equal(t, int32(1), calls.Load(), "no call is sent during the pause")

		time.Sleep(60 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(2), calls.Load(), "only the probe is sent when the pause ends")

		close(probeRelease)
		wg.Wait()
		assert.Equal(t, int32(5), calls.Load())
		assert.Len(t, log.all(), 2, "one pause line and one resume line for all four checks")
	})
}

// TestRateLimitAnswerSentBeforeThePauseDoesNotEndIt covers a call let in just
// before the limit hit whose answer comes back after another call's 429. It
// says nothing about whether the limit has reset, so one probe still goes
// first when the pause ends.
func TestRateLimitAnswerSentBeforeThePauseDoesNotEndIt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var log logLines
		c, tc := limitedChecker(t, log.logf)
		var calls atomic.Int32
		slowRelease, probeRelease := make(chan struct{}), make(chan struct{})
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			DoAndReturn(func(any, *gitlab.EvaluatePackageOptions, ...gitlab.RequestOptionFunc) (*gitlab.PackageEvaluation, *gitlab.Response, error) {
				switch calls.Add(1) {
				case 1:
					<-slowRelease
				case 2:
					return nil, nil, tooManyRequests(map[string]string{"Retry-After": "60"})
				case 3:
					<-probeRelease
				}
				return allowed(), nil, nil
			}).Times(5)
		ctx := withCheckTimeout(t)

		var wg sync.WaitGroup
		check := func(name string) {
			wg.Go(func() {
				_, err := c.Check(ctx, restReq("npm", name, "1.0.0"))
				assert.NoError(t, err)
			})
		}
		check("slow")
		synctest.Wait()
		check("limited")
		synctest.Wait()
		close(slowRelease)
		synctest.Wait()
		assert.Equal(t, []string{
			"warning: GitLab rate limited Dependency Firewall checks, pausing them for 1m0s\n",
		}, log.all(), "the slow call's answer does not resume the checks")

		check("a")
		check("b")
		time.Sleep(60 * time.Second)
		synctest.Wait()
		assert.Equal(t, int32(3), calls.Load(), "only the probe is sent when the pause ends")

		close(probeRelease)
		wg.Wait()
		assert.Equal(t, int32(5), calls.Load())
		assert.Len(t, log.all(), 2, "one pause line and one resume line")
	})
}

// TestRateLimitInFlight429sWithoutAWaitBackOffOnce covers calls already in
// flight that all get a 429 naming no wait: the backoff advances once for the
// pause, not once for each of them.
func TestRateLimitInFlight429sWithoutAWaitBackOffOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		var calls atomic.Int32
		release := make(chan struct{})
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			DoAndReturn(func(any, *gitlab.EvaluatePackageOptions, ...gitlab.RequestOptionFunc) (*gitlab.PackageEvaluation, *gitlab.Response, error) {
				switch calls.Add(1) {
				case 1, 2, 3:
					<-release
					return nil, nil, tooManyRequests(nil)
				case 4:
					return nil, nil, tooManyRequests(nil)
				}
				return allowed(), nil, nil
			}).Times(7)
		ctx := withCheckTimeout(t)

		var wg sync.WaitGroup
		for _, name := range []string{"a", "b", "c"} {
			wg.Go(func() {
				_, err := c.Check(ctx, restReq("npm", name, "1.0.0"))
				assert.NoError(t, err)
			})
		}
		synctest.Wait()
		start := time.Now()
		close(release)
		wg.Wait()

		assert.Equal(t, (1+2)*time.Second, time.Since(start), "a 1 s pause, then 2 s after the probe's 429")
		assert.Equal(t, int32(7), calls.Load())
	})
}

func TestRateLimitProbeWithoutAnAnswerHandsOverToTheNextCall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		var calls atomic.Int32
		probeRelease := make(chan struct{})
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			DoAndReturn(func(any, *gitlab.EvaluatePackageOptions, ...gitlab.RequestOptionFunc) (*gitlab.PackageEvaluation, *gitlab.Response, error) {
				switch calls.Add(1) {
				case 1:
					return nil, nil, tooManyRequests(map[string]string{"Retry-After": "60"})
				case 2:
					<-probeRelease
					return nil, nil, errors.New("connection reset by peer")
				}
				return allowed(), nil, nil
			}).Times(3)
		ctx := withCheckTimeout(t)

		var firstErr error
		var wg sync.WaitGroup
		wg.Go(func() { _, firstErr = c.Check(ctx, restReq("npm", "first", "1.0.0")) })
		time.Sleep(60 * time.Second)
		synctest.Wait()
		require.Equal(t, int32(2), calls.Load(), "the first check is probing")
		wg.Go(func() {
			_, err := c.Check(ctx, restReq("npm", "second", "1.0.0"))
			assert.NoError(t, err)
		})
		synctest.Wait()
		assert.Equal(t, int32(2), calls.Load(), "the second check waits for the probe")

		close(probeRelease)
		wg.Wait()
		require.Error(t, firstErr, "the probe's own failure is still its check's result")
		require.NotErrorIs(t, firstErr, errRateLimited)
		assert.Equal(t, int32(3), calls.Load(), "the second check probes next and gets its answer")
	})
}

func TestRateLimitPastTheDeadlineFailsAtOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			Return(nil, nil, tooManyRequests(map[string]string{"Retry-After": "60", "RateLimit-Name": "dependency_firewall_evaluation"}))
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		start := time.Now()

		_, err := c.Check(ctx, restReq("npm", "left-pad", "1.3.0"))

		require.ErrorIs(t, err, errRateLimited)
		require.EqualError(t, err, "dependency firewall evaluation failed: GitLab rate limited Dependency Firewall checks (limit dependency_firewall_evaluation), and the limit didn't reset in time for this check")
		assert.Zero(t, time.Since(start), "the check does not sleep into its deadline")
		assert.True(t, isUnreachable(ctx, err))
	})
}

func TestRateLimitPastTheDeadlineAppliesTheUnreachableFallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			Return(nil, nil, tooManyRequests(map[string]string{"Retry-After": "600"}))
		summary := &Summary{ProjectID: "group/proj", UnreachableFallback: "warn", ExpiresAt: time.Now().Add(time.Hour)}
		cache := NewCachingChecker(c, nil, WithUnreachableFallback(summary))

		res, err := cache.Check(withCheckTimeout(t), restReq("npm", "left-pad", "1.3.0"))

		require.NoError(t, err)
		assert.Equal(t, verdict.Warning, res.Verdict)
		assert.False(t, res.CheckFailed)
	})
}

func TestRateLimitPastTheDeadlineBlocksWithoutAFallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			Return(nil, nil, tooManyRequests(map[string]string{"Retry-After": "600"}))
		cache := NewCachingChecker(c, nil)

		res, err := cache.Check(withCheckTimeout(t), restReq("npm", "left-pad", "1.3.0"))

		require.NoError(t, err)
		assert.Equal(t, verdict.Blocked, res.Verdict)
		assert.True(t, res.CheckFailed)
		assert.Contains(t, res.Reason, "GitLab rate limited Dependency Firewall checks")
	})
}

// TestRateLimitKeepsTimeForTheCallAfterThePause covers a pause that ends
// before the deadline but leaves less than AttemptTimeout for the call.
func TestRateLimitKeepsTimeForTheCallAfterThePause(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		cache := fallbackChecker(t, func(r *http.Request) (*http.Response, error) {
			if hits.Add(1) == 1 {
				return limitedResponse(r, "60"), nil
			}
			return stall(r)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		start := time.Now()

		res, err := cache.Check(ctx, restReq("npm", "left-pad", "1.3.0"))

		require.NoError(t, err)
		assert.Equal(t, verdict.Allowed, res.Verdict)
		assert.False(t, res.CheckFailed)
		assert.Zero(t, time.Since(start), "the check doesn't sleep into a call it can't finish")
		assert.Equal(t, int32(1), hits.Load())
	})
}

// TestRateLimitStopsWaitingForTheProbeInTimeForItsOwnCall covers a check that
// starts while another call is testing the limit, with less than
// AttemptTimeout left once that call could answer.
func TestRateLimitStopsWaitingForTheProbeInTimeForItsOwnCall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		cache := fallbackChecker(t, func(r *http.Request) (*http.Response, error) {
			if hits.Add(1) == 1 {
				return limitedResponse(r, "60"), nil
			}
			return stall(r)
		})
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = cache.Check(withCheckTimeout(t), restReq("npm", "first", "1.0.0")) })
		time.Sleep(61 * time.Second)
		synctest.Wait()
		require.Equal(t, int32(2), hits.Load(), "the first check is probing")
		ctx, cancel := context.WithTimeout(t.Context(), AttemptTimeout+20*time.Second)
		defer cancel()
		start := time.Now()

		res, err := cache.Check(ctx, restReq("npm", "second", "1.0.0"))

		require.NoError(t, err)
		assert.Equal(t, verdict.Allowed, res.Verdict)
		assert.False(t, res.CheckFailed)
		assert.Equal(t, 20*time.Second, time.Since(start), "the check keeps AttemptTimeout for its own call")
		assert.Equal(t, int32(2), hits.Load())
		wg.Wait()
	})
}

// TestRateLimitDoesNotProbeWithoutTimeForTheCall covers a check that reaches
// the gate after the pause has ended, with no call testing the limit and less
// than AttemptTimeout left, as an alternate candidate in proxy.checkPolicy can.
func TestRateLimitDoesNotProbeWithoutTimeForTheCall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		cache := fallbackChecker(t, func(r *http.Request) (*http.Response, error) {
			if hits.Add(1) == 1 {
				return limitedResponse(r, "1"), nil
			}
			return stall(r)
		})
		short := func() context.Context {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			t.Cleanup(cancel)
			return ctx
		}
		_, err := cache.Check(short(), restReq("npm", "first", "1.0.0"))
		require.NoError(t, err)
		time.Sleep(2 * time.Second)
		start := time.Now()

		res, err := cache.Check(short(), restReq("npm", "second", "1.0.0"))

		require.NoError(t, err)
		assert.Equal(t, verdict.Allowed, res.Verdict)
		assert.False(t, res.CheckFailed)
		assert.Zero(t, time.Since(start))
		assert.Equal(t, int32(1), hits.Load(), "the second check sends no call it can't finish")
	})
}

func TestRateLimitCheckCancelledDuringThePauseReturnsCanceled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			Return(nil, nil, tooManyRequests(map[string]string{"Retry-After": "60"}))
		ctx, cancel := context.WithCancel(withCheckTimeout(t))
		time.AfterFunc(10*time.Second, cancel)

		_, err := c.Check(ctx, restReq("npm", "left-pad", "1.3.0"))

		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, errRateLimited)
	})
}

// TestRateLimitCheckPastItsOwnDeadlineReturnsItsDeadline covers a caller whose
// own deadline has passed, not only the time kept for its call.
func TestRateLimitCheckPastItsOwnDeadlineReturnsItsDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			Return(nil, nil, tooManyRequests(map[string]string{"Retry-After": "1"}))
		short, cancelShort := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancelShort()
		_, err := c.Check(short, restReq("npm", "first", "1.0.0"))
		require.ErrorIs(t, err, errRateLimited)
		time.Sleep(2 * time.Second)
		expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		_, err = c.Check(expired, restReq("npm", "second", "1.0.0"))

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, errRateLimited)
	})
}

func TestRateLimitCheckPastItsOwnDeadlineDuringAPauseReturnsItsDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c, tc := limitedChecker(t, nil)
		tc.MockSecurityDependencyFirewall.EXPECT().EvaluatePackage("group/proj", gomock.Any(), gomock.Any()).
			Return(nil, nil, tooManyRequests(map[string]string{"Retry-After": "60"}))
		short, cancelShort := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancelShort()
		_, err := c.Check(short, restReq("npm", "first", "1.0.0"))
		require.ErrorIs(t, err, errRateLimited)
		expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		_, err = c.Check(expired, restReq("npm", "second", "1.0.0"))

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, errRateLimited)
	})
}

func TestRESTCheckBoundsEachCallByAttemptTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := newRESTChecker(wireClient(t, stall), nil)
		start := time.Now()

		_, err := c.Check(withCheckTimeout(t), restReq("npm", "left-pad", "1.3.0"))

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, AttemptTimeout, time.Since(start))
	})
}

func TestRateLimitJitterIsUpToATenth(t *testing.T) {
	t.Parallel()
	g := newRateLimitGate(nil)
	for range 100 {
		j := g.jitter(time.Minute)
		assert.GreaterOrEqual(t, j, time.Duration(0))
		assert.LessOrEqual(t, j, 6*time.Second)
	}
}

// TestRateLimitClientDoesNotRetryA429Itself checks on the wire that the gate,
// not client-go, owns the 429: client-go's default policy would retry it.
func TestRateLimitClientDoesNotRetryA429Itself(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"message":"429 Too Many Requests"}`)
	}))
	t.Cleanup(server.Close)
	client, err := gitlab.NewClient("", gitlab.WithBaseURL(server.URL+"/api/v4"))
	require.NoError(t, err)
	c := newRESTChecker(client, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err = c.Check(ctx, restReq("npm", "left-pad", "1.3.0"))

	require.ErrorIs(t, err, errRateLimited)
	assert.Equal(t, int32(1), hits.Load())
}

func TestRetryUnansweredRetriesOnlyCallsWithoutAResponse(t *testing.T) {
	t.Parallel()
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	reset := &url.Error{Op: "Post", Err: &net.OpError{Op: "read", Net: "tcp", Err: os.NewSyscallError("read", connResetErrno)}}
	truncated := &url.Error{Op: "Post", Err: io.ErrUnexpectedEOF}
	untrusted := &url.Error{Op: "Post", Err: x509.UnknownAuthorityError{}}
	limited := &http.Response{StatusCode: http.StatusTooManyRequests}
	unavailable := &http.Response{StatusCode: http.StatusServiceUnavailable}

	retry, err := retryUnanswered(t.Context(), nil, refused)
	require.NoError(t, err)
	assert.True(t, retry, "connection refused")

	retry, err = retryUnanswered(t.Context(), nil, reset)
	require.NoError(t, err)
	assert.True(t, retry, "reset mid-request")

	retry, err = retryUnanswered(t.Context(), nil, truncated)
	require.NoError(t, err)
	assert.True(t, retry, "connection closed mid-response")

	retry, err = retryUnanswered(t.Context(), nil, untrusted)
	require.NoError(t, err)
	assert.False(t, retry, "untrusted certificate")

	retry, err = retryUnanswered(t.Context(), limited, nil)
	require.NoError(t, err)
	assert.False(t, retry, "429")

	retry, err = retryUnanswered(t.Context(), unavailable, nil)
	require.NoError(t, err)
	assert.False(t, retry, "503 on a POST")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	retry, err = retryUnanswered(canceled, nil, reset)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, retry)
}
