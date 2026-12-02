//go:build !integration

package setupoffer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/config"
)

func TestSnoozed(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	cfg := config.NewBlankConfig()

	assert.False(t, Snoozed(cfg, now), "never snoozed")

	require.NoError(t, Snooze(cfg, now))
	assert.True(t, Snoozed(cfg, now.Add(SnoozeFor-time.Minute)))
	assert.False(t, Snoozed(cfg, now.Add(SnoozeFor)))
	assert.False(t, Snoozed(cfg, now.Add(-time.Minute)), "snoozed in the future")

	require.NoError(t, cfg.Set("", SnoozedAtKey, "not a time"))
	assert.False(t, Snoozed(cfg, now))
}
