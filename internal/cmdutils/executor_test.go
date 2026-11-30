//go:build !integration

package cmdutils

import (
	"bytes"
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ Executor = (*factoryExecutor)(nil)

func TestFactoryExecutor_DeadlineStopsCommandWhoseChildHoldsOutput(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX shell")
	}
	e := &factoryExecutor{}
	tests := map[string]func(ctx context.Context) error{
		"ExecWithCombinedOutput": func(ctx context.Context) error {
			_, err := e.ExecWithCombinedOutput(ctx, "sh", []string{"-c", "sleep 15; true"}, nil)
			return err
		},
		"ExecWithIO": func(ctx context.Context) error {
			var out bytes.Buffer
			return e.ExecWithIO(ctx, "sh", []string{"-c", "sleep 15; true"}, nil, nil, &out, &out)
		},
	}
	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			start := time.Now()
			err := run(ctx)

			require.Error(t, err)
			assert.Less(t, time.Since(start), 5*time.Second)
		})
	}
}
