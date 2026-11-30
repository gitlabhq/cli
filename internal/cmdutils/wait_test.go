//go:build !integration

package cmdutils

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWait(t *testing.T) {
	t.Parallel()

	t.Run("returns after the duration", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, Wait(t.Context(), time.Millisecond))
	})

	t.Run("already canceled context", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.ErrorIs(t, Wait(ctx, time.Hour), context.Canceled)
	})

	t.Run("cancellation during a wait returns promptly", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(20 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		require.ErrorIs(t, Wait(ctx, time.Hour), context.Canceled)
		assert.Less(t, time.Since(start), 10*time.Second)
	})
}
