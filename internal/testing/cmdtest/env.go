package cmdtest

import (
	"os"
	"testing"
)

// UnsetEnv unsets key for the rest of the test. tb.Setenv records the old
// value, so the cleanup restores it.
func UnsetEnv(tb testing.TB, key string) {
	tb.Helper()
	tb.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		tb.Fatal(err)
	}
}
