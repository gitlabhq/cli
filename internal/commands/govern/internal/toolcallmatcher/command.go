package toolcallmatcher

import (
	"path"
	"slices"
	"strings"
)

const maxShellDepth = 3

var shells = set("bash", "dash", "ksh", "sh", "zsh")

var reservedWords = set("!", "coproc", "do", "done", "elif", "else", "esac", "fi", "if", "then", "until", "while", "{", "}")

// stdinPaths are the files through which a shell can read its script from
// standard input, as in `. /dev/stdin <<< 'npm publish'`.
var stdinPaths = set("/dev/stdin", "/dev/fd/0", "/proc/self/fd/0")

// wrapper is a command that runs the command after its options and operands.
type wrapper struct {
	optionsWithValue map[string]struct{}
	operands         int
}

var wrappers = map[string]wrapper{
	"builtin": {},
	"command": {},
	"doas":    {optionsWithValue: set("-a", "-C", "-u")},
	"env":     {optionsWithValue: set("-u", "--unset", "-C", "--chdir", "-S", "--split-string")},
	"exec":    {optionsWithValue: set("-a")},
	"nice":    {optionsWithValue: set("-n", "--adjustment")},
	"nohup":   {},
	"sudo": {optionsWithValue: set(
		"-u", "--user", "-g", "--group", "-h", "--host", "-p", "--prompt",
		"-C", "--close-from", "-D", "--chdir", "-r", "--role", "-t", "--type",
		"-U", "--other-user", "-T", "--command-timeout", "-R", "--chroot",
	)},
	"time":    {},
	"timeout": {optionsWithValue: set("-s", "--signal", "-k", "--kill-after"), operands: 1},
}

var shellLongOptionsWithValue = set("--rcfile", "--init-file")

func set(values ...string) map[string]struct{} {
	members := make(map[string]struct{}, len(values))
	for _, value := range values {
		members[value] = struct{}{}
	}
	return members
}

// CommandForms returns command, followed by each simple command in it, so
// that a rule written for `npm publish` also matches `cd app && npm publish`,
// `sudo npm publish`, `bash -c 'npm publish'` or `echo "$(npm publish)"`. A
// form joins the words of a simple command with single spaces, and single
// quotes a word whose quoting hid whitespace or an operator, so that only the
// command's real operators separate commands in it.
//
// This is best effort, not a shell parser. It splits on unquoted control
// operators, strips leading variable assignments, reserved words, redirections
// and wrappers such as env, sudo and timeout, names a command written as a path
// by its base name, unwraps `sh -c`, `bash -c`, eval and trap, and reads
// command and process substitutions, up to maxShellDepth levels deep, where
// each script, substitution or here-document body is a level. It reads
// the bodies of here-documents and here-strings as commands when a shell
// anywhere in the command reads standard input, including in a command or
// process substitution or a script given to eval or -c, and otherwise only
// the command substitutions in them. That also reads a body that goes to
// another program next to such a shell, which can only block more. The raw
// command, which GitLab matches too, is always the first form.
//
// It does not follow what the shell only knows when it runs the command:
// variables, aliases, functions, globs, brace expansion, the output of command
// substitutions, even an empty one joined to a word as in `npm publish$()`,
// and commands that other programs run, such as xargs,
// find -exec, watch, a script file or text that echo or printf pipes to a
// shell or a file that a shell runs as its script, as in `bash <(…)`. Nor does
// it follow rare spellings meant to hide a command, such as
// backslashes inside backticks, a `)` inside `${…}` in a command
// substitution, a line continuation inside an operator, or a
// here-document delimiter that is quoted or continued across lines.
func CommandForms(command string) []string {
	forms := []string{command}
	seen := map[string]struct{}{command: {}}
	readBodies := readsStandardInputAnywhere(command, 0)
	collectCommandForms(command, 0, readBodies, func(form string) {
		if _, ok := seen[form]; !ok {
			seen[form] = struct{}{}
			forms = append(forms, form)
		}
	})
	return forms
}

// collectCommandForms adds the forms of command. readBodies is set when a
// shell anywhere in the whole command reads standard input, so that the
// bodies of here-documents and here-strings are read as commands.
func collectCommandForms(command string, depth int, readBodies bool, add func(string)) {
	parsed := parseCommand(command)
	for _, words := range parsed.commands {
		words = stripPrefixes(words)
		if len(words) == 0 {
			continue
		}
		add(joinWords(words))
		add(joinWords(withoutRedirections(words)))
		if named, ok := withBaseName(words); ok {
			add(joinWords(named))
			add(joinWords(withoutRedirections(named)))
		}
		if depth >= maxShellDepth {
			continue
		}
		if script, ok := shellScript(words); ok {
			add(script)
			collectCommandForms(script, depth+1, readBodies, add)
		}
	}
	if depth >= maxShellDepth {
		return
	}
	for _, substitution := range parsed.substitutions {
		add(substitution)
		collectCommandForms(substitution, depth+1, readBodies, add)
	}
	if !readBodies {
		return
	}
	for _, words := range parsed.commands {
		for _, text := range hereStrings(words) {
			collectCommandForms(text, depth+1, readBodies, add)
		}
	}
	for _, body := range parsed.heredocs {
		collectCommandForms(body, depth+1, readBodies, add)
	}
}

// withBaseName returns words with a command written as a path, such as
// `./node_modules/.bin/npm`, named by its base name, so that a rule for `npm`
// matches it.
func withBaseName(words []word) ([]word, bool) {
	name := words[0].text
	if words[0].redirect || !strings.Contains(name, "/") || strings.HasSuffix(name, "/") {
		return nil, false
	}
	named := slices.Clone(words)
	named[0] = word{text: path.Base(name)}
	return named, true
}

func joinWords(words []word) string {
	texts := make([]string, 0, len(words))
	for _, w := range words {
		if w.requote {
			texts = append(texts, "'"+strings.ReplaceAll(w.text, "'", `'\''`)+"'")
		} else {
			texts = append(texts, w.text)
		}
	}
	return strings.Join(texts, " ")
}

type option struct {
	name  string
	value string
}

// stripPrefixes returns the words of the command that words run, or none for
// `command -v`, which only looks a command up.
func stripPrefixes(words []word) []word {
	for len(words) > 0 {
		if words[0].redirect {
			words = words[redirectionLength(words):]
			continue
		}
		name := words[0].text
		if name == "coproc" && len(words) > 2 && words[2].text == "{" {
			words = words[3:]
			continue
		}
		if _, ok := reservedWords[name]; ok || isAssignment(name) {
			words = words[1:]
			continue
		}
		if name == "function" {
			words = words[min(2, len(words)):]
			continue
		}
		base := path.Base(name)
		spec, ok := wrappers[base]
		if !ok {
			return words
		}
		var options []option
		words, options = skipOptions(words[1:], spec.optionsWithValue)
		for _, o := range options {
			switch {
			case base == "command" && (o.name == "-v" || o.name == "-V"):
				return nil
			case base == "env":
				if split, ok := splitString(o); ok {
					words = append(firstCommandWords(split), words...)
				}
			}
		}
		words = words[min(spec.operands, len(words)):]
	}
	return words
}

// splitString returns the command line of env's -S option, which env splits
// into the command and its arguments.
func splitString(o option) (string, bool) {
	switch {
	case o.name == "-S" || o.name == "--split-string":
		return o.value, true
	case strings.HasPrefix(o.name, "--split-string="):
		return strings.TrimPrefix(o.name, "--split-string="), true
	case strings.HasPrefix(o.name, "-S"):
		return o.name[2:], true
	}
	return "", false
}

func firstCommandWords(command string) []word {
	commands := parseCommand(command).commands
	if len(commands) == 0 {
		return nil
	}
	return commands[0]
}

func isAssignment(text string) bool {
	name, _, found := strings.Cut(text, "=")
	if !found {
		return false
	}
	name = strings.TrimSuffix(name, "+")
	if open := strings.IndexByte(name, '['); open > 0 && strings.HasSuffix(name, "]") {
		name = name[:open]
	}
	for i, c := range name {
		isLetter := c == '_' || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
		if !isLetter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return name != ""
}

// skipOptions returns the words after the leading options, and the options.
// In a cluster of short options such as `-iu` or `-uroot`, the first one that
// takes a value takes the rest of the cluster, or the next word if it is last.
func skipOptions(words []word, optionsWithValue map[string]struct{}) ([]word, []option) {
	var options []option
	for len(words) > 0 {
		name := words[0].text
		if name == "--" {
			return words[1:], options
		}
		if len(name) < 2 || name[0] != '-' {
			return words, options
		}
		words = words[1:]
		_, takesValue := optionsWithValue[name]
		if !takesValue && !strings.HasPrefix(name, "--") {
			for j := 1; j < len(name); j++ {
				if _, ok := optionsWithValue["-"+name[j:j+1]]; ok {
					takesValue = j == len(name)-1
					break
				}
			}
		}
		o := option{name: name}
		if takesValue && len(words) > 0 {
			o.value = words[0].text
			words = words[1:]
		}
		options = append(options, o)
	}
	return words, options
}

// shellScript returns the script that words run through a shell's -c option
// or through eval.
func shellScript(words []word) (string, bool) {
	name := path.Base(words[0].text)
	args := withoutRedirections(words[1:])
	if len(args) > 0 && args[0].text == "--" && (name == "eval" || name == "trap") {
		args = args[1:]
	}
	switch name {
	case "eval":
		texts := make([]string, 0, len(args))
		for _, w := range args {
			texts = append(texts, w.text)
		}
		return strings.Join(texts, " "), len(texts) > 0
	case "trap":
		// The first argument is the command that runs on the listed signals,
		// unless trap only lists or prints the traps.
		if len(args) < 2 || strings.HasPrefix(args[0].text, "-") {
			return "", false
		}
		return args[0].text, args[0].text != ""
	}
	scan, ok := scanShell(words)
	if !ok || !scan.hasOperand {
		return "", false
	}
	return scan.operand, scan.readsScript && scan.operand != ""
}

// readsStandardInputAnywhere reports whether a command in command, in its
// command and process substitutions, or in a script it gives eval, trap or
// -c, runs a shell that reads standard input, up to maxShellDepth levels
// deep. Such a shell can read a here-document or here-string anywhere in the
// command, through a pipe, a compound command or the standard input it
// inherits.
func readsStandardInputAnywhere(command string, depth int) bool {
	parsed := parseCommand(command)
	for _, words := range parsed.commands {
		words = stripPrefixes(words)
		if len(words) == 0 {
			continue
		}
		if readsStandardInput(words) {
			return true
		}
		if script, ok := shellScript(words); ok && depth < maxShellDepth && readsStandardInputAnywhere(script, depth+1) {
			return true
		}
	}
	return depth < maxShellDepth && slices.ContainsFunc(parsed.substitutions, func(substitution string) bool {
		return readsStandardInputAnywhere(substitution, depth+1)
	})
}

// readsStandardInput reports whether words run a shell that reads its
// commands from standard input: without -c, and with no script file or -s.
func readsStandardInput(words []word) bool {
	if len(words) > 0 {
		if name := path.Base(words[0].text); name == "." || name == "source" {
			if operands := withoutRedirections(words); len(operands) > 1 {
				_, ok := stdinPaths[operands[1].text]
				return ok
			}
			return false
		}
	}
	scan, ok := scanShell(words)
	if !ok || scan.readsScript {
		return false
	}
	_, scriptIsStdin := stdinPaths[scan.operand]
	return !scan.hasOperand || scan.readsArguments || scriptIsStdin
}

// shellScan is what a shell's command line says about where its commands
// come from.
type shellScan struct {
	// operand is the first word after the options: the script for -c, or
	// otherwise a script file or, with -s, the first argument.
	operand    string
	hasOperand bool
	// readsScript and readsArguments are set by -c and -s before operand.
	readsScript    bool
	readsArguments bool
}

// scanShell reads the options of words, which run a shell, up to the first
// operand. It reports false when words do not run a shell.
func scanShell(words []word) (shellScan, bool) {
	var scan shellScan
	if len(words) == 0 {
		return scan, false
	}
	if _, ok := shells[path.Base(words[0].text)]; !ok {
		return scan, false
	}
	words = withoutRedirections(words)
	for i := 1; i < len(words); i++ {
		o := words[i].text
		switch {
		case o == "--" || o == "-":
		case o == "" || (o[0] != '-' && o[0] != '+'):
			scan.operand, scan.hasOperand = o, true
			return scan, true
		default:
			scan.readsScript = scan.readsScript || isShortOption(o, 'c')
			scan.readsArguments = scan.readsArguments || isShortOption(o, 's')
			i += shellOptionValues(o)
		}
	}
	return scan, true
}

// hereStrings returns the text of each here-string in words, such as
// `npm publish` in `bash <<< 'npm publish'`.
func hereStrings(words []word) []string {
	var texts []string
	for i, w := range words {
		if !w.redirect {
			continue
		}
		text, ok := strings.CutPrefix(strings.TrimLeft(w.text, "0123456789"), "<<<")
		if !ok {
			continue
		}
		if !w.target && i+1 < len(words) {
			text = words[i+1].text
		}
		texts = append(texts, text)
	}
	return texts
}

// shellOptionValues returns how many of the following words a shell option
// takes as values. Each -o or -O in a short option cluster takes one, in the
// order they appear, so `bash -oo pipefail errexit` takes two.
func shellOptionValues(o string) int {
	if strings.HasPrefix(o, "--") {
		if _, ok := shellLongOptionsWithValue[o]; ok {
			return 1
		}
		return 0
	}
	return strings.Count(o[1:], "o") + strings.Count(o[1:], "O")
}

// withoutRedirections returns words without their redirections, so that a
// redirection target such as `out.log` in `bash > out.log` is not read as the
// script file.
func withoutRedirections(words []word) []word {
	kept := make([]word, 0, len(words))
	for i := 0; i < len(words); {
		if words[i].redirect {
			i += redirectionLength(words[i:])
			continue
		}
		kept = append(kept, words[i])
		i++
	}
	return kept
}

// redirectionLength returns how many words the redirection that starts words
// spans: two when its target is the next word, as in `> out.log`.
func redirectionLength(words []word) int {
	if !words[0].target {
		return min(2, len(words))
	}
	return 1
}

func isShortOption(o string, letter rune) bool {
	return o[0] == '-' && !strings.HasPrefix(o, "--") && strings.ContainsRune(o, letter)
}
