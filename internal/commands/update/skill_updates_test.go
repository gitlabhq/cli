//go:build !integration

package update

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/commands/skills/bundled"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/installed"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/skill"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func newSkillCheckConfig(t *testing.T, notifySetting string) config.Config {
	t.Helper()
	cfg := config.NewBlankConfig()
	if notifySetting != "" {
		require.NoError(t, cfg.Set("", "notify_skill_updates", notifySetting))
	}
	return cfg
}

// stubDiscovered returns a SkillDiscoverer providing a deterministic set
// of installed skills.
func stubDiscovered(skills []installed.Skill) SkillDiscoverer {
	return func() ([]installed.Skill, error) { return skills, nil }
}

func firstBundledName(t *testing.T) string {
	t.Helper()
	bs, err := bundled.All()
	require.NoError(t, err)
	require.NotEmpty(t, bs)
	return bs[0].Name
}

func bundledStale(name string) installed.Skill {
	stale := map[string][]byte{"SKILL.md": []byte("totally different")}
	return installed.Skill{
		Name:   name,
		Source: skill.SourceBundled,
		Files:  stale,
		Hash:   skill.ContentHash(stale),
	}
}

func TestBundledSkillUpdates_flagsDiverged(t *testing.T) {
	t.Parallel()

	name := firstBundledName(t)
	got := bundledSkillUpdates(newSkillCheckConfig(t, ""), stubDiscovered([]installed.Skill{bundledStale(name)}))
	assert.Equal(t, []string{name}, got)
}

func TestBundledSkillUpdates_ignoresUpToDate(t *testing.T) {
	t.Parallel()

	name := firstBundledName(t)
	bSkill, err := bundled.Get(name)
	require.NoError(t, err)

	got := bundledSkillUpdates(newSkillCheckConfig(t, ""), stubDiscovered([]installed.Skill{{
		Name:   name,
		Source: skill.SourceBundled,
		Files:  bSkill.Files,
		Hash:   skill.ContentHash(bSkill.Files),
	}}))
	assert.Empty(t, got)
}

func TestBundledSkillUpdates_ignoresRemoteSourceEntries(t *testing.T) {
	t.Parallel()

	got := bundledSkillUpdates(newSkillCheckConfig(t, ""), stubDiscovered([]installed.Skill{{
		Name:   "orbit",
		Source: skill.SourceRemote,
		Files:  map[string][]byte{"SKILL.md": []byte("x")},
		Hash:   skill.ContentHash(map[string][]byte{"SKILL.md": []byte("x")}),
	}}))
	assert.Empty(t, got, "remote-sourced skills should not appear in the bundled check")
}

func TestBundledSkillUpdates_configOptOut(t *testing.T) {
	t.Parallel()

	name := firstBundledName(t)
	got := bundledSkillUpdates(newSkillCheckConfig(t, "false"), stubDiscovered([]installed.Skill{bundledStale(name)}))
	assert.Empty(t, got)
}

func TestBundledSkillUpdates_envOptOut(t *testing.T) {
	t.Setenv("GLAB_NOTIFY_SKILL_UPDATES", "false")
	name := firstBundledName(t)

	got := bundledSkillUpdates(newSkillCheckConfig(t, ""), stubDiscovered([]installed.Skill{bundledStale(name)}))
	assert.Empty(t, got)
}

func TestBundledSkillUpdates_deduplicatesAcrossScopes(t *testing.T) {
	t.Parallel()

	name := firstBundledName(t)
	proj := bundledStale(name)
	proj.Scope = installed.ScopeProject
	global := bundledStale(name)
	global.Scope = installed.ScopeGlobal

	got := bundledSkillUpdates(newSkillCheckConfig(t, ""), stubDiscovered([]installed.Skill{proj, global}))
	assert.Equal(t, []string{name}, got, "same name in two scopes should only appear once")
}

func TestSkillUpdates_discoverErrorReturnsNil(t *testing.T) {
	t.Parallel()

	discoverErr := func() ([]installed.Skill, error) { return nil, errors.New("read error") }
	got := bundledSkillUpdates(newSkillCheckConfig(t, ""), discoverErr)
	assert.Nil(t, got)
}

func TestWriteSkillUpdateBlock_singularAndPlural(t *testing.T) {
	t.Parallel()

	ios, _, _, stderr := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(false))

	writeSkillUpdateBlock(ios, nil)
	assert.Empty(t, stderr.String())

	stderr.Reset()
	writeSkillUpdateBlock(ios, []string{"glab"})
	got := stderr.String()
	assert.Contains(t, got, "Agent skill updates available")
	assert.Contains(t, got, "  glab\n")
	assert.Contains(t, got, "  Run: glab skills update glab\n")

	stderr.Reset()
	writeSkillUpdateBlock(ios, []string{"glab", "glab-stack"})
	got = stderr.String()
	assert.Contains(t, got, "Agent skill updates available")
	assert.Contains(t, got, "  glab, glab-stack\n")
	assert.Contains(t, got, "  Run: glab skills update --all\n")
}

func TestWriteSkillUpdateBlock_leadingBlankLineSeparatesFromPriorOutput(t *testing.T) {
	t.Parallel()

	ios, _, _, stderr := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(false))
	writeSkillUpdateBlock(ios, []string{"glab"})
	assert.True(t, strings.HasPrefix(stderr.String(), "\n"),
		"block should begin with a blank line so it doesn't cram against preceding stderr output")
}

func TestWriteAgentSkillUpdateLine(t *testing.T) {
	ios, _, _, stderr := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(false))

	writeAgentSkillUpdateLine(ios, nil)
	assert.Empty(t, stderr.String())

	writeAgentSkillUpdateLine(ios, []string{"glab"})
	assert.Equal(t, "[glab] Installed agent skills are out of date: glab. Suggested command: glab skills update glab\n", stderr.String())

	stderr.Reset()
	writeAgentSkillUpdateLine(ios, []string{"glab", "glab-stack"})
	assert.Equal(t, "[glab] Installed agent skills are out of date: glab, glab-stack. Suggested command: glab skills update --all\n", stderr.String())
}

func TestDedupeNames(t *testing.T) {
	assert.Empty(t, dedupeNames())
	assert.Empty(t, dedupeNames(nil, nil))
	assert.Equal(t, []string{"b", "a", "c"}, dedupeNames([]string{"b", "a"}, []string{"a", "c", "b"}))
}

func TestProjectSkillsOnly(t *testing.T) {
	t.Parallel()

	discover := projectSkillsOnly(stubDiscovered([]installed.Skill{
		{Name: "a", Scope: installed.ScopeProject},
		{Name: "b", Scope: installed.ScopeGlobal},
	}))
	got, err := discover()
	require.NoError(t, err)
	assert.Equal(t, []installed.Skill{{Name: "a", Scope: installed.ScopeProject}}, got)

	_, err = projectSkillsOnly(func() ([]installed.Skill, error) { return nil, errors.New("boom") })()
	require.EqualError(t, err, "boom")
}
