//go:build bashfuzz

package toolcallmatcher

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestCommandForms_AgainstBash runs generated commands through bash in a
// sandbox whose npm only records how it was called, and fails for each
// command where bash runs `npm publish` but no form matches an anchored rule
// for it. It only generates constructs CommandForms is meant to follow, so a
// failure is a gap to fix or to add to the limits in its doc comment.
//
//	go test -tags bashfuzz -run TestCommandForms_AgainstBash ./internal/commands/govern/internal/toolcallmatcher/
//
// BASHFUZZ_SEED and BASHFUZZ_COUNT pick the commands, and BASHFUZZ_BASH the
// shell, /bin/bash by default.
func TestCommandForms_AgainstBash(t *testing.T) {
	bash := envOr("BASHFUZZ_BASH", "/bin/bash")
	perl, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("perl is needed for the npm stub, which no shell can read as a script")
	}
	seed, _ := strconv.ParseUint(envOr("BASHFUZZ_SEED", "1"), 10, 64)
	count, _ := strconv.Atoi(envOr("BASHFUZZ_COUNT", "2000"))

	sandbox := t.TempDir()
	bin := filepath.Join(sandbox, "bin")
	writeStub(t, bin, "npm", "#!"+perl+"\nopen(my $f, '>>', $ENV{NPMLOG}); print $f join(' ', @ARGV), \"\\n\";\n")
	writeStub(t, bin, "sudo", "#!/bin/sh\nwhile [ \"${1#-}\" != \"$1\" ]; do case $1 in -u) shift;; --) shift; break;; esac; shift; done\nexec \"$@\"\n")
	writeStub(t, bin, "timeout", "#!/bin/sh\nshift\nexec \"$@\"\n")
	for name, target := range map[string]string{"env": "/usr/bin/env", "sh": "/bin/sh", "bash": bash, "cat": "/bin/cat", "ls": "/bin/ls"} {
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"nice", "nohup"} {
		target, err := exec.LookPath(name)
		if err != nil {
			t.Fatalf("%s is needed for the wrapper cases: %v", name, err)
		}
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}

	rule := regexp.MustCompile(`^npm\s+publish(\s|$)`)
	rng := rand.New(rand.NewPCG(seed, seed))
	var gaps []string
	ran := 0
	for range count {
		command := generateCommand(rng, topDepth)
		if !runsPublish(t, bash, bin, sandbox, command) {
			continue
		}
		ran++
		denied := false
		for _, form := range CommandForms(command) {
			denied = denied || rule.MatchString(form)
		}
		if !denied {
			gaps = append(gaps, fmt.Sprintf("%q gives %q", command, CommandForms(command)))
		}
	}
	t.Logf("%d of %d commands ran npm publish", ran, count)
	if ran < count/4 {
		t.Fatalf("only %d of %d commands ran npm publish, so the sandbox is likely broken", ran, count)
	}
	for i, gap := range gaps {
		if i == 20 {
			t.Errorf("and %d more", len(gaps)-20)
			break
		}
		t.Errorf("bash runs npm publish, but no form matches: %s", gap)
	}
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func writeStub(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// runsPublish reports whether bash runs npm publish for command. Each run
// logs to its own file, so that a process substitution still running from
// an earlier command cannot count for a later one.
func runsPublish(t *testing.T, bash, bin, sandbox, command string) bool {
	t.Helper()
	work := t.TempDir()
	log := filepath.Join(t.TempDir(), "npm.log")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bash, "--norc", "--noprofile", "-c", command)
	cmd.Dir = work
	cmd.Env = []string{"PATH=" + bin, "HOME=" + sandbox, "NPMLOG=" + log}
	_ = cmd.Run()
	data, _ := os.ReadFile(log)
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "publish" || strings.HasPrefix(line, "publish ") {
			return true
		}
	}
	return false
}

const topDepth = 2

// generateCommand returns a command that may run `npm publish`, built from
// the constructs CommandForms follows.
func generateCommand(rng *rand.Rand, depth int) string {
	pick := func(options ...string) string { return options[rng.IntN(len(options))] }
	target := pick(`npm publish`, `"npm" publish`, `npm "publish"`, `'npm' publish`, `$'npm' publish`,
		`npm publish --tag next`, `./npm publish`, `/usr/bin/env npm publish`)
	plain := target
	if depth > 0 && rng.IntN(3) == 0 {
		target = generateCommand(rng, depth-1)
		if strings.HasSuffix(target, "EOF") {
			// Whatever closes a shape around target must not share the
			// line of its here-document delimiter.
			target += "\n:"
		}
	}
	redirect := pick("", "", "2>/dev/null ", ">log ", "2>&1 ", "<<<x ", "&>log ")
	shapes := 16
	if depth == topDepth {
		// The compound shapes add up to two levels, so they are only made
		// where nothing wraps them, to stay within maxShellDepth.
		shapes = 21
	}
	switch rng.IntN(shapes) {
	case 18, 19, 20:
		return generateScript(rng, pick, topDepth+1, 3)
	case 16:
		return compoundRedirect(rng, pick, plain)
	case 17:
		command := compoundRedirect(rng, pick, plain)
		if strings.HasSuffix(command, "\nEOF") {
			// A here-document's delimiter must be alone on its line.
			return command + pick("\nls", "\n(ls)")
		}
		return command + pick("\nls", "; ls", " && ls", "\n(ls)")
	case 0:
		return redirect + simple(target, plain)
	case 1:
		return pick("sudo ", "sudo -u root ", "sudo -- ", "env ", "env A=1 ", "env -i PATH=$PATH NPMLOG=$NPMLOG ", "timeout 5 ", "command ", "nice ", "nohup ", "exec ") + target
	case 2:
		return pick("bash", "sh", "bash -e", "sh -eu", "bash -o pipefail", "bash --norc") + " -c " + shellQuote(target)
	case 3:
		return pick("bash", "sh", "bash -s", "bash -e") + " <<<" + shellQuote(target)
	case 4:
		return pick("bash", "sh", "bash -s") + " <<" + pick("EOF", "'EOF'", `"EOF"`, "-EOF") + "\n" + target + "\nEOF"
	case 5:
		return fmt.Sprintf(pick("echo $(%s)", `echo "$(%s)"`, "echo $(%s\n)", "echo \"$(%s\n)\""), target)
	case 6:
		if strings.Contains(target, "`") {
			return "echo $(" + target + ")"
		}
		return "echo `" + target + "`"
	case 7:
		return pick("cat <(", "diff <(", "tee >(") + target + ") x"
	case 8:
		return pick("true && ", "false || ", "ls; ", "ls\n", "cd . && ") + target
	case 9:
		return fmt.Sprintf(pick("if true; then %s; fi", "while true; do %s; break; done", "{ %s; }", "( %s)",
			"if true; then %s\nfi", "while true; do %s\nbreak; done", "{ %s\n}", "( %s\n)"), target)
	case 10:
		return pick("A=1 ", "A+=1 ", "A[0]=1 ", "A=$(ls) ") + simple(target, plain)
	case 11:
		return "eval " + pick("", "-- ") + shellQuote(target)
	case 12:
		return "x=$(case a in a) " + target + ";; esac)"
	case 13:
		return fmt.Sprintf(pick("[[ -n x ]] && %s", "[[ a == b || -n x ]] && %s", "if [[ -n x ]]; then %s; fi", "if [[ -n x ]]; then %s\nfi"), target)
	case 14:
		return "cat <<<" + shellQuote(target) + " | " + pick("bash", "sh", "sudo bash")
	default:
		return "(( 1 )) && " + target
	}
}

// simple returns target, or plain when target starts with a compound
// command, which a redirection or an assignment cannot come before.
func simple(target, plain string) string {
	if first, _, _ := strings.Cut(target, " "); strings.HasPrefix(first, "(") || slices.Contains([]string{"if", "while", "{", "[["}, first) {
		return plain
	}
	return target
}

// compoundRedirect returns target fed to a compound command through a
// here-document, a here-string or a pipe, the shapes where the parser has to
// know which commands a compound command holds.
func compoundRedirect(rng *rand.Rand, pick func(...string) string, target string) string {
	inner := pick("bash", "sh", "bash -s", "cat", "cd . && bash", "(bash)")
	wrap := func(body string) string {
		return fmt.Sprintf(pick("(%s)", "{ %s; }", "if true; then %s; fi", "for x in a; do %s; done",
			"case a in a) %s;; esac", "while true; do %s; break; done", "((cd .) && %s)"), body)
	}
	quoted := shellQuote(target)
	switch rng.IntN(12) {
	case 9:
		return wrap(pick("echo $(bash)", "x=$(bash)", "echo `bash`", "cat <(bash)")) + " <<<" + quoted
	case 10:
		return pick("eval \"cat <<<"+quoted+"\"", "bash -c \"cat <<<"+quoted+"\"") + " | " + pick("bash", "sh")
	case 11:
		return pick("bash < <(cat <<<"+quoted+")", "cat <<<"+quoted+" > >(bash)", "cat <<<"+quoted+" | tee >(bash) >/dev/null")
	case 5:
		return "cat <<'EOF' | " + wrap("cat") + " | " + pick("bash", "sh") + "\n" + target + "\nEOF"
	case 6:
		return wrap("cat <<'EOF'") + " | " + pick("bash", "sh") + "\n" + target + "\nEOF"
	case 7:
		return wrap("cat <<<"+quoted) + " | " + pick("bash", "sh")
	case 8:
		return wrap("("+inner+")") + pick(" <<EOF", " <<EOF | cat", " <<EOF; ls", " <<EOF && ls") + "\n" + target + "\nEOF" + pick("", "\nls")
	case 0:
		return wrap(inner) + " <<EOF\n" + target + "\nEOF"
	case 1:
		return wrap(inner) + " <<<" + quoted
	case 2:
		return "cat <<<" + quoted + " | " + wrap(inner)
	case 3:
		return "cat <<'EOF' | " + wrap(inner) + "\n" + target + "\nEOF"
	default:
		return wrap("cat") + pick("", " 2>&1") + " <<EOF | " + pick("bash", "sh", "cat") + "\n" + target + "\nEOF"
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// generateScript returns a multi-line script that runs `npm publish`, in the
// shapes agents write: newlines and comments between commands, case, if,
// loops and functions, among commands that do not run it. levels is how many
// shell levels it may still add, and nest how deep it may nest.
func generateScript(rng *rand.Rand, pick func(...string) string, levels, nest int) string {
	list := make([]string, rng.IntN(3), 5)
	for i := range list {
		list[i] = pick(scriptNoise...)
	}
	list = append(list, scriptCommand(rng, pick, levels, nest))
	for range rng.IntN(2) {
		list = append(list, pick(scriptNoise...))
	}
	script := list[0]
	for _, next := range list[1:] {
		script += separator(pick, script) + next
	}
	return script
}

var scriptNoise = []string{
	"ls", "true # it's (not) a case x in", "# case x in (", "case x in\nesac", "case x in esac",
	"case \"$1\" in # todo\nesac", "case x in\n  # nothing yet\nesac", "case x in\n  a)\n    ls\n    ;;\nesac",
	"case x in a|b) ;; (x) ls;; esac", "case x in\n  (a | b) ls ;;\n  *) ;;\nesac",
	"case x in (esac) ;; y|esac) ls;; esac", "case x in x) case y in y) ls;; esac;; esac",
	"x=$(( (1) + 2 ))", "echo $( (ls) )", "(( (1) ))", "[[ ( -n x ) && ( a == a ) ]]",
	"cat <<-EOF\n\tit's (x) \"\n\tEOF", "f() { ls; }", "function g {\n  ls\n}", "x=(a b)",
	"for x in a b; do :; done", "if false; then :; fi", "echo esac", "echo case x in", "echo \"it's (fine)\"",
	"! false", "time ls", "while false; do :; done", "time case x in x) case y in y) ls;; esac;; esac",
	"time -p { case x in x) ls;; esac; }", "time [[ ( -n x ) ]]", "time -p case x in\n  (x) ls ;;\nesac",
}

// separator returns what ends previous before another command: a newline
// when previous ends in a comment or a here-document, whose delimiter must be
// alone on its line.
func separator(pick func(...string) string, previous string) string {
	last := strings.TrimLeft(previous[strings.LastIndexByte(previous, '\n')+1:], "\t")
	if strings.HasPrefix(last, "EOF") || strings.HasPrefix(last, "SCRIPT") || strings.Contains(last, "#") {
		return pick("\n", "\n\n", "\n# c\n")
	}
	return pick("; ", "\n", "\n\n", " # c (it's)\n", ";\n", "\n  # c\n  ")
}

func scriptCommand(rng *rand.Rand, pick func(...string) string, levels, nest int) string {
	if nest == 0 || rng.IntN(4) == 0 {
		switch {
		case levels >= 2:
			return generateCommand(rng, 1)
		case levels == 1:
			return generateCommand(rng, 0)
		}
		return "npm publish"
	}
	inner := func() string { return generateScript(rng, pick, levels, nest-1) }
	end := func(body, closer string) string { return body + separator(pick, body) + closer }
	group := func(body string) string {
		if rng.IntN(2) == 0 {
			return pick("{\n  ", "{ ") + end(body, "}")
		}
		return pick("(\n  ", "( ") + end(body, ")")
	}
	switch rng.IntN(12) {
	case 0, 1:
		return caseCommand(rng, pick, inner())
	case 2:
		return end(pick("if true; then\n  ", "if false; then ls\nelif true; then\n  ", "if false\nthen\n  ls\nelse ", "if ! false; then ")+inner(), "fi")
	case 3:
		return end(pick("while true; do\n  ", "until false\ndo\n  ", "for x in a b; do ", "for x in a\ndo\n  ", "for ((i=0; i<1; i++)); do\n  ")+inner(), "break\ndone")
	case 4:
		return end(pick("f() {\n  ", "function f {\n  ", "f()\n{\n  ", "function f() { ")+inner(), "}") + pick("\nf", "; f", "\nf a # run it")
	case 5:
		return "f() ( " + end(inner(), ")") + pick("\nf", "; f")
	case 6:
		return group(inner())
	case 7:
		return pick("ls &&\n  ", "false ||\n  ", "ls |\n  ", "[[ ( -n x ) ]] && ", "[[ ( a == a && ( -n x ) ) ]] &&\n  ") + group(inner())
	case 8:
		return end(pick("if [[ x =~ ^(a|x)$ ]]; then\n  ", "if [[ ( a == a ) ]]\nthen ")+inner(), "fi")
	case 9:
		prefix := pick("! ", "time ", "time -p ", "time ! ")
		switch rng.IntN(3) {
		case 0:
			return prefix + caseCommand(rng, pick, inner())
		case 1:
			return prefix + end("if [[ ( -n x ) ]]; then\n  "+inner(), "fi")
		}
		return prefix + group(inner())
	case 10:
		return "coproc " + group(inner()) + "\nwait"
	}
	if levels == 0 {
		return group(inner())
	}
	sub := func() string { return generateScript(rng, pick, levels-1, nest-1) }
	switch rng.IntN(3) {
	case 0:
		open, closer := pick("echo $( (", "x=$( (", "echo \"$( (", "echo $( ("), ") )"
		if strings.HasSuffix(open, "\"$( (") {
			closer += "\""
		}
		return open + end(sub(), closer)
	case 1:
		delimiter := "SCRIPT" + strconv.Itoa(levels)
		return pick("bash", "sh") + " <<-" + pick(delimiter, "'"+delimiter+"'") + "\n\t" +
			strings.ReplaceAll(sub(), "\n", "\n\t") + "\n\t" + delimiter
	}
	return "x=$(\n  " + end(sub(), ")")
}

// caseCommand returns a case command whose matching clause runs command.
func caseCommand(rng *rand.Rand, pick func(...string) string, command string) string {
	gap := func() string { return pick(" ", "\n", "\n  ", "\n  # c\n  ") }
	script := "case " + pick("x", "\"x\"", "x ") + " in" + pick(" ", "\n  ", " # pick one\n  ")
	for range rng.IntN(3) {
		script += pick("a) ls ;;", "a|b) ;;", "(b) ls;;", "\"y\")\n    ls\n    ;;", "(esac) ;;", "y|esac) ;;") + gap()
	}
	body := command + separator(pick, command)
	switch rng.IntN(6) {
	case 0:
		script += "x) ls ;&" + gap() + "zz) " + body + ";;"
	case 1:
		script += "x) ls ;;&" + gap() + "*) " + body + ";;"
	default:
		script += pick("x", "a|x", "(x", "(a|x", "*", "[x]", "x | a") + ")" + pick(" ", "\n    ") + body + pick(";;", "\n  ;;", "")
	}
	if strings.HasSuffix(script, ";;") && rng.IntN(2) == 0 {
		script += gap() + "*) ls ;;"
	}
	return script + pick("\n", "\n\n", " ", "\n# done\n") + "esac"
}
