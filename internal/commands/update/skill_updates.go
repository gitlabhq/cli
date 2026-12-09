package update

import (
	"strings"

	"gitlab.com/gitlab-org/cli/internal/commands/skills/bundled"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/installed"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/skill"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

type SkillDiscoverer func() ([]installed.Skill, error)

type RemoteSkillGetter func(string) (skill.Skill, error)

// projectSkillsOnly drops skills outside the project. Where glab can't save
// its configuration, the home directory is usually read-only too, so
// `glab skills update` can't fix global skills.
func projectSkillsOnly(discover SkillDiscoverer) SkillDiscoverer {
	return func() ([]installed.Skill, error) {
		all, err := discover()
		if err != nil {
			return nil, err
		}
		var out []installed.Skill
		for _, s := range all {
			if s.Scope == installed.ScopeProject {
				out = append(out, s)
			}
		}
		return out, nil
	}
}

// bundledSkillUpdates lists installed bundled skills whose on-disk content
// does not match the version embedded in this binary.
func bundledSkillUpdates(cfg config.Config, discover SkillDiscoverer) []string {
	return skillUpdates(cfg, skill.SourceBundled, bundled.Get, discover)
}

// remoteSkillUpdates lists installed remote skills whose on-disk content
// does not match the current upstream. Each name triggers a gitlab.com
// request — gate on the 24h CheckUpdate cadence, not per command.
func remoteSkillUpdates(cfg config.Config, discover SkillDiscoverer, getRemote RemoteSkillGetter) []string {
	return skillUpdates(cfg, skill.SourceRemote, getRemote, discover)
}

// skillUpdates is best-effort: discovery or getter failures return nil
// rather than an error so a stale check can't disrupt the user's command.
// Surfaced via dbg.Debugf so the silent path is at least visible under
// GLAB_DEBUG=1.
func skillUpdates(cfg config.Config, source skill.Source, getSource func(string) (skill.Skill, error), discover SkillDiscoverer) []string {
	if !isSkillNotificationsEnabled(cfg) {
		return nil
	}
	all, err := discover()
	if err != nil {
		dbg.Debugf("skill update check (%s): discover failed: %s", source, err)
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, ins := range all {
		if ins.Source != source {
			continue
		}
		if _, ok := seen[ins.Name]; ok {
			continue
		}
		src, err := getSource(ins.Name)
		if err != nil {
			dbg.Debugf("skill update check (%s): fetch %q failed: %s", source, ins.Name, err)
			continue
		}
		if skill.ContentHash(src.Files) != ins.Hash {
			out = append(out, ins.Name)
			seen[ins.Name] = struct{}{}
		}
	}
	return out
}

// writeSkillUpdateBlock prints the agent-skill update nudge as its own
// block, matching the shape of writeHumanUpdateBlock and the post-upgrade
// banner: a colored header, an indented body listing the skills, and an
// indented `Run:` line. A leading blank line separates it from whatever
// preceded it on stderr.
func writeSkillUpdateBlock(io *iostreams.IOStreams, names []string) {
	if len(names) == 0 {
		return
	}
	c := io.Color()
	io.LogError("")
	io.LogError(c.Yellow("Agent skill updates available"))
	io.LogErrorf("  %s\n", strings.Join(names, ", "))
	io.LogErrorf("  Run: %s\n", skillUpdateCommand(names))
}

// skillUpdateCommand returns the command that updates the given stale skills.
func skillUpdateCommand(names []string) string {
	if len(names) > 1 {
		return "glab skills update --all"
	}
	return "glab skills update " + names[0]
}

// writeAgentSkillUpdateLine emits a single bracketed line for coding agents,
// in the style of writeAgentUpdateLine. It writes nothing for an empty list.
func writeAgentSkillUpdateLine(io *iostreams.IOStreams, names []string) {
	if len(names) == 0 {
		return
	}
	io.LogErrorf("[glab] Installed agent skills are out of date: %s. Suggested command: %s\n", strings.Join(names, ", "), skillUpdateCommand(names))
}

// dedupeNames concatenates the lists, keeping the first occurrence of each name.
func dedupeNames(lists ...[]string) []string {
	var out []string
	seen := map[string]struct{}{}
	for _, list := range lists {
		for _, n := range list {
			if _, ok := seen[n]; ok {
				continue
			}
			seen[n] = struct{}{}
			out = append(out, n)
		}
	}
	return out
}

func isSkillNotificationsEnabled(cfg config.Config) bool {
	// cfg.Get already consults GLAB_NOTIFY_SKILL_UPDATES via EnvKeyEquivalence.
	val, err := cfg.Get("", "notify_skill_updates")
	if err != nil || val == "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "false", "no", "n", "0":
		return false
	}
	return true
}
