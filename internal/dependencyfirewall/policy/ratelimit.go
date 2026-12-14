package policy

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"gitlab.com/gitlab-org/cli/internal/api"
)

// errRateLimited reports that GitLab rate limited the checks and the limit
// didn't reset in time for the check to send its call. isUnreachable counts it, so the project's
// unreachable fallback applies to it as it does to a 429.
var errRateLimited = errors.New("GitLab rate limited Dependency Firewall checks")

// maxRateLimitBackoff caps the wait after a 429 that names none. GitLab's
// evaluate limit has a one-minute window.
const maxRateLimitBackoff = time.Minute

// rateLimitGate pauses every evaluate call of the process while GitLab rate
// limits them. The evaluate limit is per project and shared by every job in
// the project, so calls that each slept through their own 429 would resume
// together and trip it again: after a pause one call goes first, and the
// rest wait for its answer.
type rateLimitGate struct {
	log     Logf
	jitter  func(time.Duration) time.Duration
	onPause func(RateLimitPause)

	mu    sync.Mutex
	until time.Time
	// limited holds from a 429 until GitLab next answers without one.
	limited bool
	// probe is closed when the call testing whether the limit has reset
	// returns; it is nil when no call is testing.
	probe chan struct{}
	// backoffs counts the 429s in a row that named no wait.
	backoffs int
	name     string
}

func newRateLimitGate(log Logf) *rateLimitGate {
	return &rateLimitGate{
		log:    log,
		jitter: func(wait time.Duration) time.Duration { return rand.N(wait/10 + 1) },
	}
}

// wait blocks while the checks are paused and returns once the caller may
// send its call. A true result makes the caller the probe, testing whether
// the limit has reset: it must report its outcome with limit, answered or
// unanswered.
//
// While the checks are paused, the caller keeps AttemptTimeout of ctx's
// deadline for its call. When the pause, or the probe's call, would eat into
// that, wait returns errRateLimited instead, at once where it can tell: a
// call left without the time to finish would fail with ctx's error, which the
// unreachable fallback doesn't cover.
func (g *rateLimitGate) wait(ctx context.Context) (bool, error) {
	paused := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		paused, cancel = context.WithDeadline(ctx, deadline.Add(-AttemptTimeout))
		defer cancel()
	}
	for {
		g.mu.Lock()
		name := g.name
		switch {
		case time.Now().Before(g.until):
			wait := time.Until(g.until)
			g.mu.Unlock()
			if deadline, ok := paused.Deadline(); ok && time.Now().Add(wait).After(deadline) {
				return false, pausedErr(ctx, context.DeadlineExceeded, name)
			}
			if err := sleep(paused, wait); err != nil {
				return false, pausedErr(ctx, err, name)
			}
		case g.probe != nil:
			probe := g.probe
			g.mu.Unlock()
			select {
			case <-probe:
			case <-paused.Done():
				return false, pausedErr(ctx, paused.Err(), name)
			}
		case g.limited:
			if paused.Err() != nil {
				g.mu.Unlock()
				return false, pausedErr(ctx, paused.Err(), name)
			}
			g.probe = make(chan struct{})
			g.mu.Unlock()
			return true, nil
		default:
			g.mu.Unlock()
			return false, nil
		}
	}
}

func rateLimited(name string) error {
	return fmt.Errorf("%w%s, and the limit didn't reset in time for this check", errRateLimited, limitName(name))
}

// pausedErr returns ctx's error when the caller gave up, and errRateLimited
// when only the time kept for the call ran out.
func pausedErr(ctx context.Context, err error, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return rateLimited(name)
	}
	return err
}

// RateLimitPause is one pause of the checks while GitLab rate limited them.
type RateLimitPause struct {
	Start time.Time
	Wait  time.Duration
	// Limit is the name GitLab gave the limit, if any.
	Limit string
}

// limit pauses the checks after a 429 and reports the pause to onPause, which
// runs without g.mu held so it can be slow.
func (g *rateLimitGate) limit(probe bool, resp *http.Response) {
	if pause, ok := g.pause(probe, resp); ok && g.onPause != nil {
		g.onPause(pause)
	}
}

// pause pauses the checks for as long as resp asks, or with exponential
// backoff when it doesn't say. The jitter spreads out the jobs of a project
// that would otherwise resume in the same second.
func (g *rateLimitGate) pause(probe bool, resp *http.Response) (RateLimitPause, bool) {
	var header http.Header
	if resp != nil {
		header = resp.Header
	}
	now := time.Now()

	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.release(probe)
	if g.stale(probe) {
		return RateLimitPause{}, false
	}

	wait, ok := api.RetryAfter(header, now)
	if !ok || wait <= 0 {
		wait = min(time.Second<<g.backoffs, maxRateLimitBackoff)
		if wait < maxRateLimitBackoff {
			g.backoffs++
		}
	}
	wait += g.jitter(wait)
	g.name = header.Get("RateLimit-Name")
	if until := now.Add(wait); until.After(g.until) {
		g.until = until
	}
	if g.log != nil {
		g.log("warning: %s%s, pausing them for %s\n", errRateLimited, limitName(g.name), g.until.Sub(now).Round(time.Second))
	}
	g.limited = true
	return RateLimitPause{Start: now, Wait: g.until.Sub(now), Limit: g.name}, true
}

// answered records that GitLab answered a call without a 429, which ends the
// pause for every waiting call.
func (g *rateLimitGate) answered(probe bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.release(probe)
	if g.stale(probe) {
		return
	}

	if g.limited && g.log != nil {
		g.log("Dependency Firewall checks resumed after GitLab's rate limit.\n")
	}
	g.limited, g.backoffs = false, 0
}

// unanswered records a call that got no answer, which says nothing about the
// limit: the next waiting call tests it instead.
func (g *rateLimitGate) unanswered(probe bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.release(probe)
}

// stale reports, with g.mu held, an outcome of a call sent before the checks
// were limited. While they are, wait lets only the probe through, so another
// call's 429 says no more than the one that started the pause, and its answer
// says nothing about whether the limit has reset.
func (g *rateLimitGate) stale(probe bool) bool { return g.limited && !probe }

// release is called with g.mu held.
func (g *rateLimitGate) release(probe bool) {
	if probe && g.probe != nil {
		close(g.probe)
		g.probe = nil
	}
}

func limitName(name string) string {
	if name == "" {
		return ""
	}
	return " (limit " + name + ")"
}

// sleep is cmdutils.Wait, which depguard keeps out of this package.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
