// Package agentsession finds the Claude Code session that a glab process
// runs in, for commands that Claude Code runs as hooks and MCP headers
// helpers.
//
// Claude Code passes a hook the session ID, but not a headers helper. So the
// SessionStart hook records the ID in a file named for the Claude Code
// process, and the helper finds the file by walking up its own process tree.
package agentsession

import (
	"context"
	"fmt"
	"runtime/debug"
	"time"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// DefaultBudget leaves about 2 seconds of Claude Code's 10 second headers
// helper timeout.
const DefaultBudget = 8 * time.Second

// Bounded runs fn and returns its result, or ctx's error once ctx is done.
// It bounds calls that take no context, such as reading glab's credentials
// from the keyring; fn may keep running after Bounded returns. A panic in fn
// is returned as an error, as a panic in its goroutine would end the process
// before a headers helper prints its headers.
func Bounded[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- result{err: recovered(r)}
			}
		}()
		v, err := fn()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// recovered turns the value of a recovered panic into an error. The stack is
// logged to standard error with GLAB_DEBUG set, and otherwise the error says
// so: a command run by hand no longer crashes with the stack.
func recovered(r any) error {
	if dbg.Enabled() {
		dbg.Debugf("panic: %v\n%s", r, debug.Stack())
		return fmt.Errorf("unexpected error: %v", r)
	}
	return fmt.Errorf("unexpected error: %v (GLAB_DEBUG=1 logs where it happened)", r)
}
