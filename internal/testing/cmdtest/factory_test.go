//go:build !integration

package cmdtest

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFactoryWait_StructLiteralReturnsAtOnce(t *testing.T) {
	f := &Factory{}

	require.NoError(t, f.Wait()(t.Context(), time.Hour))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, f.Wait()(ctx, time.Hour), context.Canceled)
}

func TestNewTestFactoryWithoutExecutorFailsWithHint(t *testing.T) {
	t.Parallel()
	executor := NewTestFactory(nil).Executor()
	var out bytes.Buffer

	_, err := executor.LookPath("git")
	require.ErrorContains(t, err, "cmdtest.WithExecutor")
	require.ErrorContains(t, executor.Exec(t.Context(), "git", nil, nil), "cmdtest.WithExecutor")
	_, err = executor.ExecWithCombinedOutput(t.Context(), "git", nil, nil)
	require.ErrorContains(t, err, "cmdtest.WithExecutor")
	require.ErrorContains(t, executor.ExecWithIO(t.Context(), "git", nil, nil, nil, &out, &out), "cmdtest.WithExecutor")
}
