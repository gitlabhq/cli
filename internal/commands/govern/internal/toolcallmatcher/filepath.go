package toolcallmatcher

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// FilePathForms returns filePath as the agent sent it, followed by:
//
//   - the absolute path it names from cwd, after expanding a leading `~`;
//   - that path with symbolic links resolved, which for a path that does not
//     exist yet resolves its deepest existing folder, and for a dangling link
//     names the file that a write through it creates.
//
// So a rule anchored at an absolute path matches a relative path or a link.
// Forms use forward slashes, which the patterns are written for. A name typed
// in another case is matched by Compile instead.
func FilePathForms(filePath, cwd string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		dbg.Debugf("not expanding ~ in file paths: %v", err)
	}
	return filePathForms(filePath, cwd, home)
}

func filePathForms(filePath, cwd, home string) []string {
	// An empty path names no file, and joined to cwd it would match rules on
	// the working directory.
	if filePath == "" {
		return []string{filePath}
	}
	forms := []string{filePath}
	add := func(form string) {
		form = filepath.ToSlash(form)
		if !slices.Contains(forms, form) {
			forms = append(forms, form)
		}
	}

	// filepath.Join would clean the path, and a `..` after a link must climb
	// from the link's target, as it does on disk.
	joined := filePath
	if home != "" && (filePath == "~" || strings.HasPrefix(filePath, "~/") || strings.HasPrefix(filePath, "~"+string(filepath.Separator))) {
		joined = home + filePath[1:]
	}
	if !filepath.IsAbs(joined) && cwd != "" {
		// Windows opens a path rooted without a drive on the working
		// directory's drive, and a path such as C:foo under that drive's own
		// working directory. That is cwd when cwd is on that drive, and
		// otherwise one the hook inherits from the agent, which only Windows
		// knows.
		volume := filepath.VolumeName(joined)
		switch {
		case os.IsPathSeparator(joined[0]):
			joined = filepath.VolumeName(cwd) + joined
		case volume == "":
			joined = cwd + string(filepath.Separator) + joined
		case strings.EqualFold(volume, filepath.VolumeName(cwd)):
			joined = cwd + string(filepath.Separator) + joined[len(volume):]
		default:
			if abs, err := filepath.Abs(joined); err != nil {
				dbg.Debugf("not making a drive-relative file path absolute: %v", err)
			} else {
				joined = abs
			}
		}
	}
	cleaned := filepath.Clean(joined)
	add(cleaned)
	// The file system climbs a `..` from a link's target, while a tool that
	// cleans the path before opening it climbs from the link, so both resolve.
	toResolve := []string{joined}
	if cleaned != joined {
		toResolve = append(toResolve, cleaned)
	}
	for _, path := range toResolve {
		resolved, err := resolveSymlinks(path, maxDanglingLinks)
		if err != nil {
			dbg.Debugf("not resolving symbolic links in a file path: %v", err)
			continue
		}
		add(resolved)
	}
	return forms
}

// maxDanglingLinks is the most links Linux follows in a path, more than macOS
// follows, so any chain of dangling links a write can go through resolves.
const maxDanglingLinks = 40

// resolveSymlinks finds the deepest existing folder with one Lstat a level,
// because EvalSymlinks on each level would read every folder above it again.
// A dangling link resolves to the path it points to, which a write through
// it creates. It follows at most links dangling links.
func resolveSymlinks(filePath string, links int) (string, error) {
	existing := filePath
	var missing []string
	for {
		_, err := os.Lstat(existing)
		if err == nil {
			break
		}
		parent, name := splitPath(existing)
		if !errors.Is(err, fs.ErrNotExist) || parent == existing {
			return "", err
		}
		missing = slices.Insert(missing, 0, name)
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if errors.Is(err, fs.ErrNotExist) && links > 0 {
		if target, linkErr := os.Readlink(existing); linkErr == nil {
			if !filepath.IsAbs(target) {
				folder, _ := splitPath(existing)
				target = folder + string(filepath.Separator) + target
			}
			return resolveSymlinks(strings.Join(append([]string{target}, missing...), string(filepath.Separator)), links-1)
		}
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{resolved}, missing...)...), nil
}

// splitPath splits filePath before its last element. Unlike filepath.Dir, it
// does not clean the folder, so a `..` in it still climbs from a link's
// target.
func splitPath(filePath string) (string, string) {
	volume := len(filepath.VolumeName(filePath))
	i := len(filePath)
	for i > volume && !os.IsPathSeparator(filePath[i-1]) {
		i--
	}
	name := filePath[i:]
	for i > volume+1 && os.IsPathSeparator(filePath[i-1]) {
		i--
	}
	if i == 0 {
		return ".", name
	}
	return filePath[:i], name
}
