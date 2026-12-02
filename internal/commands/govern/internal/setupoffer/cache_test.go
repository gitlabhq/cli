//go:build !integration

package setupoffer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoState_Fresh(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	answered := RepoState{CheckedAt: now}
	unanswered := RepoState{CheckedAt: now, Unanswered: true}

	assert.True(t, answered.Fresh(now.Add(24*time.Hour-time.Minute)))
	assert.False(t, answered.Fresh(now.Add(24*time.Hour)))
	assert.True(t, unanswered.Fresh(now.Add(time.Hour-time.Minute)))
	assert.False(t, unanswered.Fresh(now.Add(time.Hour)))
	assert.False(t, RepoState{}.Fresh(now), "never checked")
	assert.False(t, RepoState{CheckedAt: now.Add(time.Minute)}.Fresh(now), "checked in the future, by a clock set back since")
}

func TestRepoState_AgentToldRecently(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)

	assert.True(t, RepoState{AgentToldAt: now.Add(-24*time.Hour + time.Minute)}.AgentToldRecently(now))
	assert.False(t, RepoState{AgentToldAt: now.Add(-24 * time.Hour)}.AgentToldRecently(now))
	assert.False(t, RepoState{}.AgentToldRecently(now), "never told")
	assert.False(t, RepoState{AgentToldAt: now.Add(time.Minute)}.AgentToldRecently(now), "told in the future")
}

func TestRepoState_Pending(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	told := now.Add(-time.Hour)
	last := RepoState{CheckedAt: now.Add(-24 * time.Hour), Governed: true, Project: "group/project", AgentToldAt: told}

	assert.Equal(t, RepoState{CheckedAt: now, Unanswered: true, AgentToldAt: told}, last.Pending(now))
}

func TestCache_WriteForgetsWhatNoLongerMatters(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	stale := now.Add(-24 * time.Hour)

	require.NoError(t, Cache{
		"/fresh":      {CheckedAt: now},
		"/agent-told": {CheckedAt: stale, AgentToldAt: now.Add(-time.Hour)},
		"/stale":      {CheckedAt: stale, Governed: true},
		"/future":     {CheckedAt: now.Add(time.Hour), Governed: true},
	}.Write(now))

	c := ReadCache()
	assert.Contains(t, c, "/fresh")
	assert.Contains(t, c, "/agent-told", "an agent line is still skipped for it")
	assert.NotContains(t, c, "/stale")
	assert.NotContains(t, c, "/future", "a clock set back does not keep it forever")
}

func TestReadCache_IgnoresAFileItCannotUse(t *testing.T) {
	for _, data := range []string{"null", "not json"} {
		t.Run(data, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("GLAB_CONFIG_DIR", dir)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "minder-prompt.json"), []byte(data), 0o600))

			assert.Equal(t, Cache{}, ReadCache())
		})
	}
}
