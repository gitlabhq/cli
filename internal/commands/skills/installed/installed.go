package installed

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"gitlab.com/gitlab-org/cli/internal/commands/skills/bundled"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/remote"
	"gitlab.com/gitlab-org/cli/internal/commands/skills/skill"
	"gitlab.com/gitlab-org/cli/internal/git"
)

// Duplicated from install.skillsRelDir rather than imported to keep this
// leaf data package free of a back-reference into the install command.
var skillsRelDir = filepath.Join(".agents", "skills")

type Scope string

const (
	ScopeProject Scope = "project"
	ScopeGlobal  Scope = "global"
)

type Skill struct {
	Name   string
	Dir    string
	Scope  Scope
	Source skill.Source
	Files  map[string][]byte
	Hash   string
}

// Discover looks for installed skills in the current project and user directories.
func Discover() ([]Skill, error) {
	return DiscoverIn(defaultLocations())
}

// DiscoverIn looks for installed known skills in the provided locations.
// Missing directories contribute no entries and are not errors.
func DiscoverIn(locations []Location) ([]Skill, error) {
	known, err := buildKnownNames()
	if err != nil {
		return nil, err
	}

	var out []Skill
	for _, loc := range locations {
		entries, err := readSkillDirs(loc.Dir)
		if err != nil {
			return nil, err
		}
		for _, dirName := range entries {
			src, ok := known[dirName]
			if !ok {
				continue
			}
			s, err := readInstalled(loc.Dir, dirName, loc.Scope, src)
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Scope < out[j].Scope
	})
	return out, nil
}

// Location identifies an installed skills directory and its scope.
type Location struct {
	Dir   string
	Scope Scope
}

func defaultLocations() []Location {
	var out []Location
	if root, err := git.ToplevelDir(); err == nil {
		out = append(out, Location{Dir: filepath.Join(root, skillsRelDir), Scope: ScopeProject})
	}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, Location{Dir: filepath.Join(home, skillsRelDir), Scope: ScopeGlobal})
	}
	return out
}

func readSkillDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading skills directory %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Reserved namespace for any future glab-managed bookkeeping —
		// don't classify it as a skill even if it appears.
		if e.Name() == ".glab" {
			continue
		}
		names = append(names, e.Name())
	}
	return names, nil
}

func readInstalled(parent, dirName string, scope Scope, source skill.Source) (Skill, error) {
	skillDir := filepath.Join(parent, dirName)
	files := map[string][]byte{}
	err := filepath.WalkDir(skillDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(skillDir, path)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// Canonicalize to forward slashes so the on-disk hash matches
		// what bundled.Get / remote.Get produce (both use embed/path).
		files[filepath.ToSlash(rel)] = content
		return nil
	})
	if err != nil {
		return Skill{}, fmt.Errorf("reading installed skill %s: %w", skillDir, err)
	}
	return Skill{
		Name:   dirName,
		Dir:    skillDir,
		Scope:  scope,
		Source: source,
		Files:  files,
		Hash:   skill.ContentHash(files),
	}, nil
}

// buildKnownNames returns name → source for every skill glab knows
// how to install. Used to skip user-authored directories that happen
// to live in .agents/skills/ but don't correspond to anything we ship.
func buildKnownNames() (map[string]skill.Source, error) {
	out := map[string]skill.Source{}
	bs, err := bundled.All()
	if err != nil {
		return nil, fmt.Errorf("loading bundled skills: %w", err)
	}
	for _, s := range bs {
		out[s.Name] = skill.SourceBundled
	}
	rs, err := remote.All()
	if err != nil {
		return nil, fmt.Errorf("loading remote skills: %w", err)
	}
	for _, s := range rs {
		// Bundled wins if a name somehow appears in both — bundled is
		// the cheaper source to verify against.
		if _, exists := out[s.Name]; !exists {
			out[s.Name] = skill.SourceRemote
		}
	}
	return out, nil
}
