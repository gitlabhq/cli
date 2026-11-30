package cmdutils

import (
	"context"
	"time"
)

// WaitFunc waits for d, or until ctx is done.
type WaitFunc func(ctx context.Context, d time.Duration) error

// Wait waits for d, or until ctx is done, in which case it returns ctx.Err().
func Wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
