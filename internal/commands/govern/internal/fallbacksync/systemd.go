package fallbacksync

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// systemdUnitFile is the service's unit file or one of its drop-ins.
type systemdUnitFile struct {
	path string
	data []byte
}

// OverrideError reports a path from which systemd can also take the job's
// settings, other than its unit file in ~/.config/systemd/user and the unit's
// own drop-ins, which are all that glab reads.
type OverrideError struct {
	Path string
	Unit string
	// Shared reports that Path applies to other services too, as service.d
	// and the drop-in directories of a prefix of the service's name do.
	Shared bool
}

func (e *OverrideError) Error() string {
	return fmt.Sprintf("%s can change the job, and glab reads only %s and its own drop-ins", e.Path, e.Unit)
}

// systemdServiceFiles returns the service's unit file in ~/.config/systemd/user,
// where glab writes it, then the regular .conf files of its own .d directory in
// name order, skipping hidden ones. It returns an *OverrideError if any path of
// systemdOtherServicePaths exists, and reads or checks nothing else.
func systemdServiceFiles(home string) ([]systemdUnitFile, error) {
	unit := filepath.Join(systemdDir(home), systemdServiceName)
	data, err := os.ReadFile(unit)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotInstalled
	}
	if err != nil {
		return nil, err
	}
	for _, path := range systemdOtherServicePaths(home) {
		_, err := os.Lstat(path)
		switch {
		case err == nil:
			base := filepath.Base(path)
			return nil, &OverrideError{Path: path, Unit: unit, Shared: base != systemdServiceName && base != systemdServiceName+".d"}
		// ENOTDIR: a parent such as user.control is a file, so systemd finds nothing there either.
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		default:
			return nil, err
		}
	}
	files := []systemdUnitFile{{unit, data}}
	dropIns := unit + ".d"
	entries, err := os.ReadDir(dropIns)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, de := range entries {
		name := de.Name()
		if !strings.HasSuffix(name, ".conf") || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(dropIns, name)
		// Like systemd, skip a directory, a dangling link, or a link to /dev/null.
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
			continue
		}
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		files = append(files, systemdUnitFile{path, data})
	}
	return files, nil
}

// systemdOtherServicePaths returns the other unit and drop-in paths under
// ~/.config/systemd/user and user.control that systemd applies to the service:
// the service in user.control, and in both, the drop-in directories of each
// prefix of its name that ends in a dash, and of every service.
func systemdOtherServicePaths(home string) []string {
	control := filepath.Join(home, ".config", "systemd", "user.control")
	paths := []string{filepath.Join(control, systemdServiceName), filepath.Join(control, systemdServiceName+".d")}
	base := strings.TrimSuffix(systemdServiceName, ".service")
	for _, dir := range []string{control, systemdDir(home)} {
		for i := len(base) - 1; i > 0; i-- {
			if base[i-1] == '-' {
				paths = append(paths, filepath.Join(dir, base[:i]+".service.d"))
			}
		}
		paths = append(paths, filepath.Join(dir, "service.d"))
	}
	return paths
}

// systemdSetting is a key=value line of a [Service] section.
type systemdSetting struct{ key, value string }

// systemdServiceSettings returns the settings of the [Service] sections of
// files, in order. It skips blank and comment lines, and refuses continued
// lines and any other line that is not a section header or a setting.
func systemdServiceSettings(files []systemdUnitFile) ([]systemdSetting, error) {
	var settings []systemdSetting
	for _, f := range files {
		section := ""
		text := strings.TrimPrefix(string(f.data), "\xef\xbb\xbf")
		for line := range strings.SplitSeq(text, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if strings.ContainsAny(line, "\r\x00") {
				return nil, fmt.Errorf("%s has a line with a carriage return or NUL, which glab does not read", f.path)
			}
			line = strings.Trim(line, systemdWhitespace)
			if line == "" || line[0] == '#' || line[0] == ';' {
				continue
			}
			if strings.HasSuffix(line, `\`) {
				return nil, fmt.Errorf("%s has a line that continues on the next, which glab does not read: %q", f.path, line)
			}
			if strings.HasPrefix(line, "[") {
				if !strings.HasSuffix(line, "]") {
					return nil, fmt.Errorf("%s has an invalid section header: %q", f.path, line)
				}
				section = line[1 : len(line)-1]
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				return nil, fmt.Errorf("%s has a line that is not a setting: %q", f.path, line)
			}
			if section == "Service" {
				settings = append(settings, systemdSetting{strings.Trim(k, systemdWhitespace), strings.Trim(v, systemdWhitespace)})
			}
		}
	}
	return settings, nil
}

// systemdValues returns the values of key's settings in order. An empty value
// clears the earlier ones, as it does for Environment= and ExecStart=.
func systemdValues(settings []systemdSetting, key string) []string {
	var values []string
	for _, s := range settings {
		switch {
		case s.key != key:
		case s.value == "":
			values = nil
		default:
			values = append(values, s.value)
		}
	}
	return values
}

// systemdWhitespace is the whitespace that systemd trims and splits words at.
const systemdWhitespace = " \t\n\r"

// systemdUnreadEnvSettings are the settings of a service, other than
// Environment=, that can change the environment it runs with.
var systemdUnreadEnvSettings = []string{"EnvironmentFile", "UnsetEnvironment", "PassEnvironment"}

// systemdEnv returns the value of name that the Environment= settings of files
// give it, where a later assignment wins. It refuses files with any setting in
// systemdUnreadEnvSettings, even an empty one, as glab does not read them.
func systemdEnv(files []systemdUnitFile, name string) (string, error) {
	settings, err := systemdServiceSettings(files)
	if err != nil {
		return "", err
	}
	for _, s := range settings {
		if slices.Contains(systemdUnreadEnvSettings, s.key) {
			return "", fmt.Errorf("%s= in the service can change it, and glab does not read that setting", s.key)
		}
	}
	value := ""
	for _, setting := range systemdValues(settings, "Environment") {
		words, err := systemdWords(setting, -1)
		if err != nil {
			return "", fmt.Errorf("could not read Environment=%s: %w", setting, err)
		}
		for _, w := range words {
			v, ok := strings.CutPrefix(w, name+"=")
			if !ok {
				continue
			}
			if !utf8.ValidString(v) || strings.ContainsFunc(v, isControl) {
				return "", fmt.Errorf("%s in Environment=%s is not valid text", name, setting)
			}
			value = v
		}
	}
	return value, nil
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// systemdExecPath returns the executable of a value of ExecStart=: its first
// word, which must be an absolute path, so a prefix such as - is refused.
// systemd does not substitute environment variables in it.
func systemdExecPath(command string) (string, error) {
	word, _, err := systemdNextWord(command)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(word) {
		return "", fmt.Errorf("%q is not an absolute path", word)
	}
	return word, nil
}

// systemdWords splits a setting into words at whitespace. With n >= 0, it
// returns at most n words and does not read the rest of s.
func systemdWords(s string, n int) ([]string, error) {
	var words []string
	for n < 0 || len(words) < n {
		if s = strings.TrimLeft(s, systemdWhitespace); s == "" {
			break
		}
		word, rest, err := systemdNextWord(s)
		if err != nil {
			return nil, err
		}
		words, s = append(words, word), rest
	}
	return words, nil
}

// systemdNextWord returns the word that s starts with and the rest of s. It
// reads only what systemd.Quote writes: a bare word, or one wholly in double
// quotes with \\ and \" escapes, and %% for a percent sign in either. It
// refuses anything else, such as other escapes, single quotes or %h.
func systemdNextWord(s string) (string, string, error) {
	var word, rest string
	if strings.HasPrefix(s, `"`) {
		var b strings.Builder
		i := 1
		for ; i < len(s) && s[i] != '"'; i++ {
			if s[i] == '\\' {
				if i+1 == len(s) || (s[i+1] != '\\' && s[i+1] != '"') {
					return "", "", fmt.Errorf("%q has an escape that glab does not read", s)
				}
				i++
			}
			b.WriteByte(s[i])
		}
		if i == len(s) {
			return "", "", fmt.Errorf("%q has an unterminated quote", s)
		}
		word, rest = b.String(), s[i+1:]
		if rest != "" && !strings.ContainsRune(systemdWhitespace, rune(rest[0])) {
			return "", "", fmt.Errorf("%q goes on after its closing quote, which glab does not read", s)
		}
	} else {
		end := strings.IndexAny(s, systemdWhitespace)
		if end < 0 {
			end = len(s)
		}
		word, rest = s[:end], s[end:]
		if strings.ContainsAny(word, `"'\`) {
			return "", "", fmt.Errorf("%q has a quote or backslash outside double quotes, which glab does not read", word)
		}
	}
	if strings.Contains(strings.ReplaceAll(word, "%%", ""), "%") {
		return "", "", fmt.Errorf("%q uses a systemd specifier other than %%%%, which glab does not expand", word)
	}
	return strings.ReplaceAll(word, "%%", "%"), rest, nil
}

// systemctlEnv returns the value of name in the environment that the
// loaded service runs with, as systemctl --user show reports it, which
// covers every drop-in. It reports false when systemctl cannot tell, or
// when its output could be read more than one way, and the files must be
// read instead. It returns an error when a setting other than Environment=
// can change the environment, as glab does not read those.
func systemctlEnv(ctx context.Context, executor cmdutils.Executor, name string) (string, bool, error) {
	out, err := executor.ExecWithCombinedOutput(ctx, "systemctl", []string{"--user", "show", systemdServiceName, "--property=LoadState,Environment,EnvironmentFiles,UnsetEnvironment,PassEnvironment"}, nil)
	if err != nil {
		dbg.Debugf("could not ask systemd for the environment of %s: %v", systemdServiceName, err)
		return "", false, nil
	}
	loaded, env, unread := false, "", ""
	for line := range strings.Lines(string(out)) {
		k, v, _ := strings.Cut(strings.TrimRight(line, "\n"), "=")
		switch k {
		case "LoadState":
			loaded = v == "loaded"
		case "Environment":
			env = v
		case "EnvironmentFiles", "UnsetEnvironment", "PassEnvironment":
			if v != "" && unread == "" {
				unread = k
			}
		}
	}
	switch {
	case !loaded:
		return "", false, nil
	case unread != "":
		return "", false, fmt.Errorf("%s= in the loaded service can change it, and glab does not read that setting", unread)
	}
	assignments, ok := systemctlShowWords(env)
	if !ok {
		dbg.Debugf("could not read the environment of %s that systemctl shows: %q", systemdServiceName, env)
		return "", false, nil
	}
	value := ""
	for _, a := range assignments {
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			value = v
		}
	}
	return value, true, nil
}

// systemctlShowWords splits a list that systemctl show prints. systemd 246
// and later put an item in double quotes when it has whitespace or a
// character special to the shell, and escape \, ", $ and ` in it. Earlier
// versions print each item as it is, or [unprintable] if it has
// whitespace. An item never starts with a quote otherwise, as each is an
// assignment.
func systemctlShowWords(s string) ([]string, bool) {
	var words []string
	for s != "" {
		if s[0] != '"' {
			word, rest, _ := strings.Cut(s, " ")
			if word == "" || word == "[unprintable]" {
				return nil, false
			}
			words, s = append(words, word), rest
			continue
		}
		var word strings.Builder
		i := 1
		for ; i < len(s) && s[i] != '"'; i++ {
			if s[i] == '\\' {
				if i+1 == len(s) || !strings.ContainsRune("\\\"$`", rune(s[i+1])) {
					return nil, false
				}
				i++
			}
			word.WriteByte(s[i])
		}
		if i == len(s) || (i+1 < len(s) && s[i+1] != ' ') {
			return nil, false
		}
		words = append(words, word.String())
		s = s[min(i+2, len(s)):]
	}
	return words, true
}
