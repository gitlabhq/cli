//go:build !integration

package agentsession

import (
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBounded_RecoversAPanic(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	t.Setenv("GLAB_DEBUG", "true")

	_, err := Bounded(t.Context(), func() (int, error) { panic("boom") })
	require.EqualError(t, err, "unexpected error: boom", "the stack is already logged")
	assert.Contains(t, logged.String(), "panic: boom")
	assert.Contains(t, logged.String(), "goroutine", "the stack is logged for debugging")

	t.Setenv("GLAB_DEBUG", "")
	t.Setenv("DEBUG", "")
	_, err = Bounded(t.Context(), func() (int, error) { panic("boom") })
	require.EqualError(t, err, "unexpected error: boom (GLAB_DEBUG=1 logs where it happened)", "a command run by hand says how to see the stack")
}

func TestBounded_ReturnsAtTheDeadline(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := Bounded(ctx, func() (int, error) {
		<-release
		return 1, nil
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second, "a call that ignores the context does not hold up the caller")
}
