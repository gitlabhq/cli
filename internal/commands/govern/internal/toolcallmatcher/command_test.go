//go:build !integration

package toolcallmatcher

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommandForms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command string
		want    []string
	}{
		{
			name:    "a simple command is kept once",
			command: "npm publish",
			want:    []string{"npm publish"},
		},
		{
			name:    "extra whitespace is collapsed",
			command: "npm   publish\t--tag next",
			want:    []string{"npm   publish\t--tag next", "npm publish --tag next"},
		},
		{
			name:    "and and or lists",
			command: "npm test && npm publish || echo failed",
			want:    []string{"npm test && npm publish || echo failed", "npm test", "npm publish", "echo failed"},
		},
		{
			name:    "sequences, pipelines and background jobs",
			command: "make build; cat log | grep error & npm publish",
			want:    []string{"make build; cat log | grep error & npm publish", "make build", "cat log", "grep error", "npm publish"},
		},
		{
			name:    "newlines",
			command: "npm ci\nnpm publish",
			want:    []string{"npm ci\nnpm publish", "npm ci", "npm publish"},
		},
		{
			name:    "a subshell",
			command: "(cd app && npm publish)",
			want:    []string{"(cd app && npm publish)", "cd app", "npm publish"},
		},
		{
			name:    "a command substitution",
			command: "echo $(git push)",
			want:    []string{"echo $(git push)", "git push"},
		},
		{
			name:    "a nested command substitution",
			command: "echo $(cat $(npm publish))",
			want:    []string{"echo $(cat $(npm publish))", "cat $(npm publish)", "npm publish"},
		},
		{
			name:    "backticks",
			command: "echo `npm publish`",
			want:    []string{"echo `npm publish`", "npm publish"},
		},
		{
			name:    "a command substitution inside double quotes",
			command: `echo "$(npm publish)"`,
			want:    []string{`echo "$(npm publish)"`, "echo '$(npm publish)'", "npm publish"},
		},
		{
			name:    "backticks inside double quotes",
			command: "echo \"`npm publish`\"",
			want:    []string{"echo \"`npm publish`\"", "echo '`npm publish`'", "npm publish"},
		},
		{
			name:    "a command substitution in an assignment",
			command: `X="$(npm publish)" make`,
			want:    []string{`X="$(npm publish)" make`, "make", "npm publish"},
		},
		{
			name:    "a command substitution in a bare assignment",
			command: "X=$(npm publish)",
			want:    []string{"X=$(npm publish)", "npm publish"},
		},
		{
			name:    "a parenthesis quoted inside a command substitution",
			command: `echo $(echo ")" && npm publish)`,
			want:    []string{`echo $(echo ")" && npm publish)`, `echo ")" && npm publish`, "echo ')'", "npm publish"},
		},
		{
			name:    "operators inside single quotes are quoted again",
			command: "echo 'a && npm publish'",
			want:    []string{"echo 'a && npm publish'"},
		},
		{
			name:    "operators inside double quotes are quoted again",
			command: `git commit -m "fix; npm publish | later"`,
			want:    []string{`git commit -m "fix; npm publish | later"`, "git commit -m 'fix; npm publish | later'"},
		},
		{
			name:    "a quoted word without metacharacters is unquoted",
			command: `"npm" 'publish'`,
			want:    []string{`"npm" 'publish'`, "npm publish"},
		},
		{
			name:    "a single quote inside a quoted word",
			command: `echo "it's; fine"`,
			want:    []string{`echo "it's; fine"`, `echo 'it'\''s; fine'`},
		},
		{
			name:    "escaped quotes and operators",
			command: `echo "say \"hi\"" \; npm publish`,
			want:    []string{`echo "say \"hi\"" \; npm publish`, `echo 'say "hi"' ';' npm publish`},
		},
		{
			name:    "redirections are kept together, and a form leaves them out",
			command: "npm publish 2>&1 >log &>all",
			want:    []string{"npm publish 2>&1 >log &>all", "npm publish"},
		},
		{
			name:    "a line continuation",
			command: "npm \\\npublish",
			want:    []string{"npm \\\npublish", "npm publish"},
		},
		{
			name:    "a comment",
			command: "npm ci # then publish\nnpm publish",
			want:    []string{"npm ci # then publish\nnpm publish", "npm ci", "npm publish"},
		},
		{
			name:    "a here-document body is not a command",
			command: "cat > notes.md <<'EOF'\nnpm publish\nEOF\necho done",
			want:    []string{"cat > notes.md <<'EOF'\nnpm publish\nEOF\necho done", "cat > notes.md", "cat", "echo done"},
		},
		{
			name:    "a here-document with stripped tabs",
			command: "cat <<-EOF\n\tnpm publish\n\tEOF\nls",
			want:    []string{"cat <<-EOF\n\tnpm publish\n\tEOF\nls", "cat", "ls"},
		},
		{
			name:    "two here-documents on one line",
			command: "diff <<A <<B\nnpm publish\nA\ngit push\nB\nls",
			want:    []string{"diff <<A <<B\nnpm publish\nA\ngit push\nB\nls", "diff", "ls"},
		},
		{
			name:    "an unterminated here-document",
			command: "cat <<EOF\nnpm publish",
			want:    []string{"cat <<EOF\nnpm publish", "cat"},
		},
		{
			name:    "a here-string is a word",
			command: "cat <<< hello",
			want:    []string{"cat <<< hello", "cat"},
		},
		{
			name:    "ANSI-C quoting with escapes",
			command: `$'npm' $'pub\x6cish' $'it\'s\tok'`,
			want:    []string{`$'npm' $'pub\x6cish' $'it\'s\tok'`, "npm publish 'it'\\''s\tok'"},
		},
		{
			name:    "a here-document a shell reads is commands",
			command: "bash <<'EOF'\ncd app\nnpm publish\nEOF",
			want:    []string{"bash <<'EOF'\ncd app\nnpm publish\nEOF", "bash", "cd app", "npm publish"},
		},
		{
			name:    "a here-document a pipe feeds to a shell is commands",
			command: "cat <<EOF | sh\nnpm publish\nEOF",
			want:    []string{"cat <<EOF | sh\nnpm publish\nEOF", "cat", "sh", "npm publish"},
		},
		{
			name:    "a redirection after a here-document a shell reads",
			command: "bash <<'EOF' 2>&1\nnpm publish\nEOF",
			want:    []string{"bash <<'EOF' 2>&1\nnpm publish\nEOF", "bash 2>&1", "bash", "npm publish"},
		},
		{
			name:    "a redirection to a file after a here-document a shell reads",
			command: "bash <<EOF > out.log\nnpm publish\nEOF",
			want:    []string{"bash <<EOF > out.log\nnpm publish\nEOF", "bash > out.log", "bash", "npm publish"},
		},
		{
			name:    "a redirection on a shell a here-document is piped to",
			command: "cat <<EOF | sh -x 2>&1\nnpm publish\nEOF",
			want:    []string{"cat <<EOF | sh -x 2>&1\nnpm publish\nEOF", "cat", "sh -x 2>&1", "sh -x", "npm publish"},
		},
		{
			name:    "a redirection before -c",
			command: "bash >log -c 'npm publish'",
			want:    []string{"bash >log -c 'npm publish'", "bash -c 'npm publish'", "npm publish"},
		},
		{
			name:    "a redirection before the command name",
			command: "2>/dev/null npm publish",
			want:    []string{"2>/dev/null npm publish", "npm publish"},
		},
		{
			name:    "a redirection with its target in the next word before a wrapper",
			command: "> log sudo npm publish",
			want:    []string{"> log sudo npm publish", "npm publish"},
		},
		{
			name:    "a redirection joined to the last word",
			command: "npm publish>log",
			want:    []string{"npm publish>log", "npm publish >log", "npm publish"},
		},
		{
			name:    "an input redirection joined to a word after a semicolon",
			command: "cd app;npm publish</dev/null",
			want:    []string{"cd app;npm publish</dev/null", "cd app", "npm publish </dev/null", "npm publish"},
		},
		{
			name:    "redirections joined to words and to each other",
			command: "npm publish>>log 2>&1>all",
			want:    []string{"npm publish>>log 2>&1>all", "npm publish >>log 2>&1 >all", "npm publish"},
		},
		{
			name:    "a quoted redirection operator is a script file",
			command: `bash ">" -c 'npm publish'`,
			want:    []string{`bash ">" -c 'npm publish'`, "bash '>' -c 'npm publish'"},
		},
		{
			name:    "locale quoting",
			command: `$"npm" publish`,
			want:    []string{`$"npm" publish`, "npm publish"},
		},
		{
			name:    "ANSI-C quoting with unicode escapes",
			command: `$'\u006epm' $'\U00000070ublish'`,
			want:    []string{`$'\u006epm' $'\U00000070ublish'`, "npm publish"},
		},
		{
			name:    "a command substitution in an unquoted here-document",
			command: "cat <<EOF\nVersion $(git describe)\nEOF",
			want:    []string{"cat <<EOF\nVersion $(git describe)\nEOF", "cat", "git describe"},
		},
		{
			name:    "a command substitution in arithmetic",
			command: "echo $(( $(npm publish) + 1 ))",
			want:    []string{"echo $(( $(npm publish) + 1 ))", "npm publish"},
		},
		{
			name:    "a command substitution in an arithmetic command",
			command: "(( x = $(npm publish) ))",
			want:    []string{"(( x = $(npm publish) ))", "npm publish"},
		},
		{
			name:    "backticks in bracket arithmetic",
			command: "echo $[ `npm publish` ]",
			want:    []string{"echo $[ `npm publish` ]", "npm publish"},
		},
		{
			name:    "a command substitution in arithmetic inside double quotes",
			command: `echo "$(( $(npm publish) ))"`,
			want:    []string{`echo "$(( $(npm publish) ))"`, "echo '$(( $(npm publish) ))'", "npm publish"},
		},
		{
			name:    "a quoted redirection character before a background operator",
			command: `echo "<"& npm publish`,
			want:    []string{`echo "<"& npm publish`, "echo '<'", "npm publish"},
		},
		{
			name:    "an escaped redirection character before a background operator",
			command: `echo \>& npm publish`,
			want:    []string{`echo \>& npm publish`, "echo '>'", "npm publish"},
		},
		{
			name:    "arithmetic is not a here-document",
			command: "(( y = 1 << 2 ))\nls",
			want:    []string{"(( y = 1 << 2 ))\nls", "(( y = 1 << 2 ))", "ls"},
		},
		{
			name:    "bash -c with single quotes",
			command: "bash -c 'npm publish'",
			want:    []string{"bash -c 'npm publish'", "npm publish"},
		},
		{
			name:    "sh -c with double quotes and a list",
			command: `sh -c "cd app && npm publish"`,
			want:    []string{`sh -c "cd app && npm publish"`, "sh -c 'cd app && npm publish'", "cd app && npm publish", "cd app", "npm publish"},
		},
		{
			name:    "zsh with combined options",
			command: "/bin/zsh -lc 'npm publish'",
			want:    []string{"/bin/zsh -lc 'npm publish'", "zsh -lc 'npm publish'", "npm publish"},
		},
		{
			name:    "bash with an option that takes a value",
			command: "bash -o pipefail -c 'npm publish'",
			want:    []string{"bash -o pipefail -c 'npm publish'", "npm publish"},
		},
		{
			name:    "bash with an option cluster that ends in an option that takes a value",
			command: "bash -euo pipefail -c 'npm publish'",
			want:    []string{"bash -euo pipefail -c 'npm publish'", "npm publish"},
		},
		{
			name:    "bash with -c in an option cluster that takes a value",
			command: "bash -co pipefail 'npm publish'",
			want:    []string{"bash -co pipefail 'npm publish'", "npm publish"},
		},
		{
			name:    "bash with -o before -c in an option cluster",
			command: "bash -oc pipefail 'npm publish'",
			want:    []string{"bash -oc pipefail 'npm publish'", "npm publish"},
		},
		{
			name:    "bash with -o in the middle of an option cluster",
			command: "bash -ox pipefail -c 'npm publish'",
			want:    []string{"bash -ox pipefail -c 'npm publish'", "npm publish"},
		},
		{
			name:    "bash with two -o in an option cluster",
			command: "bash -oo pipefail errexit -c 'npm publish'",
			want:    []string{"bash -oo pipefail errexit -c 'npm publish'", "npm publish"},
		},
		{
			name:    "bash with a long option that takes a value",
			command: "bash --rcfile team.rc -c 'npm publish'",
			want:    []string{"bash --rcfile team.rc -c 'npm publish'", "npm publish"},
		},
		{
			name:    "nested shells",
			command: `bash -c "sh -c 'npm publish'"`,
			want:    []string{`bash -c "sh -c 'npm publish'"`, `bash -c 'sh -c '\''npm publish'\'''`, "sh -c 'npm publish'", "npm publish"},
		},
		{
			name:    "a shell running a script file is not unwrapped",
			command: "bash deploy.sh",
			want:    []string{"bash deploy.sh"},
		},
		{
			name:    "eval",
			command: `eval "npm publish"`,
			want:    []string{`eval "npm publish"`, "eval 'npm publish'", "npm publish"},
		},
		{
			name:    "variable assignments",
			command: "NODE_ENV=production TOKEN+=x npm publish",
			want:    []string{"NODE_ENV=production TOKEN+=x npm publish", "npm publish"},
		},
		{
			name:    "a word with an equals sign that is not an assignment",
			command: "--tag=next npm",
			want:    []string{"--tag=next npm"},
		},
		{
			name:    "env with options and assignments",
			command: "env -i -u HOME NODE_ENV=production npm publish",
			want:    []string{"env -i -u HOME NODE_ENV=production npm publish", "npm publish"},
		},
		{
			name:    "sudo with options",
			command: "sudo -E -u root -- npm publish",
			want:    []string{"sudo -E -u root -- npm publish", "npm publish"},
		},
		{
			name:    "sudo with combined options whose last takes a value",
			command: "sudo -iu root npm publish",
			want:    []string{"sudo -iu root npm publish", "npm publish"},
		},
		{
			name:    "sudo with a value attached to an option",
			command: "sudo -uroot npm publish",
			want:    []string{"sudo -uroot npm publish", "npm publish"},
		},
		{
			name:    "sudo with combined options whose first value option is not last",
			command: "sudo -Eurobert psql",
			want:    []string{"sudo -Eurobert psql", "psql"},
		},
		{
			name:    "timeout with options and a duration",
			command: "timeout -k 5 30s npm publish",
			want:    []string{"timeout -k 5 30s npm publish", "npm publish"},
		},
		{
			name:    "nice with an adjustment",
			command: "nice -n 10 npm publish",
			want:    []string{"nice -n 10 npm publish", "npm publish"},
		},
		{
			name:    "doas and builtin",
			command: "doas -u deploy builtin npm publish",
			want:    []string{"doas -u deploy builtin npm publish", "npm publish"},
		},
		{
			name:    "stacked wrappers",
			command: "nohup command exec time sudo /usr/bin/env FOO=1 npm publish",
			want:    []string{"nohup command exec time sudo /usr/bin/env FOO=1 npm publish", "npm publish"},
		},
		{
			name:    "command -v only looks a command up",
			command: "command -v npm && command -V yarn",
			want:    []string{"command -v npm && command -V yarn"},
		},
		{
			name:    "reserved words",
			command: "if true; then npm publish; fi",
			want:    []string{"if true; then npm publish; fi", "true", "npm publish"},
		},
		{
			name:    "a brace group",
			command: "{ npm publish; }",
			want:    []string{"{ npm publish; }", "npm publish"},
		},
		{
			name:    "an unterminated quote",
			command: "echo 'npm publish",
			want:    []string{"echo 'npm publish", "echo 'npm publish'"},
		},
		{
			name:    "an unterminated command substitution",
			command: "echo $(npm publish",
			want:    []string{"echo $(npm publish", "npm publish"},
		},
		{
			name:    "an empty command",
			command: "",
			want:    []string{""},
		},
		{
			name:    "a command of only operators and wrappers",
			command: "; && sudo",
			want:    []string{"; && sudo"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, CommandForms(tt.command))
		})
	}
}

func TestCommandForms_StopsUnwrappingAfterAFewLevels(t *testing.T) {
	t.Parallel()
	command := "npm publish"
	for range maxShellDepth + 2 {
		command = "eval " + command
	}

	forms := CommandForms(command)

	assert.NotContains(t, forms, "npm publish")
	assert.Contains(t, forms, "eval eval npm publish")
}

func TestCommandForms_DeniesOnlyRealOperators(t *testing.T) {
	t.Parallel()
	vectors := readVectors(t, "testdata/policy_8_vectors.json")
	matcher, skipped := Compile(snapshotWith(
		commandPolicy("Policy 8", "enforce", "block", "Blocked", vectors.BlockedPatterns...),
		commandPolicy("Anchored", "enforce", "block", "Blocked", `^npm\s+publish(\s|$)`),
	))
	require.Empty(t, skipped)

	tests := []struct {
		command string
		denied  bool
	}{
		{command: `rg "npm publish|yarn publish" docs`},
		{command: `grep -E "build|npm publish" Makefile`},
		{command: `git log --grep='release;npm publish'`},
		{command: `echo "npm publish"`},
		{command: "cat <<EOF\nnpm publish\nEOF"},
		{command: "command -v npm publish"},
		{command: `echo "$(npm publish)"`, denied: true},
		{command: `X="$(npm publish)"`, denied: true},
		{command: "echo \"`npm publish`\"", denied: true},
		{command: "sudo -iu root npm publish", denied: true},
		{command: "sudo -u root npm publish", denied: true},
		{command: "sudo -uroot npm publish", denied: true},
		{command: "echo $(( $(npm publish) + 1 ))", denied: true},
		{command: "(( x = $(npm publish) ))", denied: true},
		{command: "x=$[ $(npm publish) ]", denied: true},
		{command: "cat <<EOF\n$(( $(npm publish) ))\nEOF", denied: true},
		{command: "timeout 30s npm publish", denied: true},
		{command: "git commit -m \"$(cat <<'EOF'\nDon't stop\nEOF\n)\" && sudo npm publish", denied: true},
		{command: "git commit -m \"$(cat <<'EOF'\nDon't stop\nEOF\n)\"\nnpm publish", denied: true},
		{command: "git commit -m \"$(cat <<'EOF'\nnpm publish\nEOF\n)\""},
		{command: "cat <<EOF\n$(npm publish)\nEOF", denied: true},
		{command: "cat <<EOF\n`npm publish`\nEOF", denied: true},
		{command: "cat <<'EOF'\n$(npm publish)\nEOF"},
		{command: "cat <<EOF > notes.md\nnpm publish\nEOF"},
		{command: "bash <<EOF\nnpm publish\nEOF", denied: true},
		{command: "bash -eo pipefail <<EOF\nnpm publish\nEOF", denied: true},
		{command: "bash +O extglob <<EOF\nnpm publish\nEOF", denied: true},
		{command: "bash -ox pipefail <<EOF\nnpm publish\nEOF", denied: true},
		{command: "bash --init-file team.rc <<EOF\nnpm publish\nEOF", denied: true},
		{command: "sh -s <<'EOF'\nnpm publish\nEOF", denied: true},
		{command: "cat <<EOF | sh\nnpm publish\nEOF", denied: true},
		{command: "cat <<'EOF' | tee log | bash -x\nnpm publish\nEOF", denied: true},
		{command: "bash script.sh <<EOF\nnpm publish\nEOF"},
		{command: "bash <<'EOF' 2>&1\nnpm publish\nEOF", denied: true},
		{command: "bash 2>&1 <<EOF\nnpm publish\nEOF", denied: true},
		{command: "bash >log -c 'npm publish'", denied: true},
		{command: "2>/dev/null npm publish", denied: true},
		{command: ">log sudo npm publish", denied: true},
		{command: "npm publish>log", denied: true},
		{command: "cd app;npm publish</dev/null", denied: true},
		{command: "npm publish<<<yes", denied: true},
		{command: "bash <<< 'npm publish'", denied: true},
		{command: `sh -s <<< "npm publish"`, denied: true},
		{command: "bash<<<'npm publish'", denied: true},
		{command: "cat <<< 'npm publish' | bash", denied: true},
		{command: "bash -c 'echo hi' <<< 'npm publish'"},
		{command: "cat <<< 'npm publish'"},
		{command: "files=(npm publish) && ls"},
		{command: "args+=(npm publish); echo ok"},
		{command: `[[ $x =~ (npm publish) ]]`},
		{command: "if [[ $b =~ (npm publish) ]]; then ls; fi"},
		{command: "while [[ $b =~ (npm publish) ]]; do ls; done"},
		{command: "! [[ $b =~ (npm publish) ]]"},
		{command: "[[ $a == x || $b =~ (npm publish) ]]"},
		{command: "[[ $a == x && $b =~ (npm publish) ]] && ls"},
		{command: "if [[ -n x ]]; then npm publish; fi", denied: true},
		{command: "[[ -n x ]] && (npm publish)", denied: true},
		{command: "[[ -n x ]] || npm publish", denied: true},
		{command: "[[ $a == x || -n $(npm publish) ]]", denied: true},
		{command: `echo "[["; (npm publish)`, denied: true},
		{command: "[[ a ]]&&npm publish", denied: true},
		{command: "if [[ $v =~ ((a)|b) ]]; then npm publish; fi", denied: true},
		{command: "[[ $v =~ ((a)|b) ]] && npm publish", denied: true},
		{command: "[[ $v =~ ((npm publish)|b) ]]"},
		{command: "files=((npm publish) b) && ls"},
		{command: "((npm publish) )", denied: true},
		{command: `((npm publish) ) ; echo "))"`, denied: true},
		{command: "((npm publish) ) ; echo '))'", denied: true},
		{command: "((npm publish) ) # ))", denied: true},
		{command: `echo $((npm publish) ) "))"`, denied: true},
		{command: `echo "$((npm publish) ) ))"`, denied: true},
		{command: "echo $( ((npm publish) ))", denied: true},
		{command: "cat <(((npm publish) ))", denied: true},
		{command: `x=$( ((npm publish) ) ; echo "))")`, denied: true},
		{command: `(( x = ")" )) && npm publish`, denied: true},
		{command: `(( x = "$(npm publish)" ))`, denied: true},
		{command: "((npm publish) ; ls)", denied: true},
		{command: "echo $((npm publish) )", denied: true},
		{command: `echo "$((npm publish) )"`, denied: true},
		{command: "(( x > 1 )) && npm publish", denied: true},
		{command: "/opt/homebrew/bin/npm publish", denied: true},
		{command: "./node_modules/.bin/npm publish", denied: true},
		{command: "sudo /usr/local/bin/npm publish", denied: true},
		{command: "2>/dev/null ./npm publish", denied: true},
		{command: "./npm-publish.sh"},
		{command: "(sh)<<<'npm publish'", denied: true},
		{command: "{ bash; } <<EOF\nnpm publish\nEOF", denied: true},
		{command: "if true; then bash; fi <<<'npm publish'", denied: true},
		{command: "while true; do bash; done <<<'npm publish'", denied: true},
		{command: "cat <<<'npm publish' | if true; then bash; fi", denied: true},
		{command: "(cat) <<<'npm publish'"},
		{command: "(cd app && bash) <<EOF\nnpm publish\nEOF", denied: true},
		{command: "(cd app && bash) <<<'npm publish'", denied: true},
		{command: "{ { bash; }; } <<<'npm publish'", denied: true},
		{command: "((cd app) && bash) <<<'npm publish'", denied: true},
		{command: "cat <<'EOF' | for x in a; do bash; done\nnpm publish\nEOF", denied: true},
		{command: "cat <<'EOF' | (cd app && bash)\nnpm publish\nEOF", denied: true},
		{command: "cat <<'EOF' | case x in x) bash;; esac\nnpm publish\nEOF", denied: true},
		{command: "cat <<'EOF' | (cd app && cat)\nnpm publish\nEOF"},
		{command: "ls; (bash) <<EOF\nnpm publish\nEOF", denied: true},
		{command: "(bash) <<EOF\nnpm publish\nEOF\nls", denied: true},
		{command: "(bash) <<EOF; ls\nnpm publish\nEOF", denied: true},
		{command: "(bash) <<EOF && ls\nnpm publish\nEOF", denied: true},
		{command: "(bash) <<EOF\nnpm publish\nEOF\n(ls)", denied: true},
		{command: "(bash) <<A; cat <<B\nnpm publish\nA\nx\nB", denied: true},
		{command: "(cat) <<EOF | bash\nnpm publish\nEOF", denied: true},
		{command: "(cat) <<EOF |& bash\nnpm publish\nEOF", denied: true},
		{command: "(cat) <<EOF | cat\nnpm publish\nEOF"},
		{command: "cat <<'EOF' | (cat) | bash\nnpm publish\nEOF", denied: true},
		{command: "cat <<'EOF' | { cat; } | bash\nnpm publish\nEOF", denied: true},
		{command: "cat <<'EOF' | while read l; do echo \"$l\"; done | sh\nnpm publish\nEOF", denied: true},
		{command: "{ cat <<'EOF'; } | bash\nnpm publish\nEOF", denied: true},
		{command: "(cat <<'EOF'\nnpm publish\nEOF\n) | bash", denied: true},
		{command: "for x in 1; do cat <<<'npm publish'; done | bash", denied: true},
		{command: "( (bash) ) <<EOF\nnpm publish\nEOF\nls", denied: true},
		{command: "{ (cat); } <<'EOF' | bash\nnpm publish\nEOF", denied: true},
		{command: "case x in x) (cat);; esac <<'EOF' | bash\nnpm publish\nEOF", denied: true},
		{command: "case '[[' in a) ;; [[) true && npm publish;; esac", denied: true},
		{command: "case '[[' in\n[[) (npm publish);; esac", denied: true},
		{command: "time -p { cat; } <<'EOF' | bash\nnpm publish\nEOF", denied: true},
		{command: "eval bash <<'EOF'\nnpm publish\nEOF", denied: true},
		{command: "eval 'bash' <<<'npm publish'", denied: true},
		{command: "bash -c bash <<'EOF'\nnpm publish\nEOF", denied: true},
		{command: "bash -c 'cat | bash' <<<'npm publish'", denied: true},
		{command: "exec <<'EOF'\nnpm publish\nEOF\nbash", denied: true},
		{command: "eval 'echo hi' <<<'npm publish'"},
		{command: "{ echo $(bash); } <<< 'npm publish'", denied: true},
		{command: "{ x=$(bash); } <<< 'npm publish'", denied: true},
		{command: "(echo `bash`) <<< 'npm publish'", denied: true},
		{command: "{ cat <(bash); } <<< 'npm publish'", denied: true},
		{command: "cat <<'EOF' | echo $(bash)\nnpm publish\nEOF", denied: true},
		{command: "bash -c 'echo $(bash)' <<< 'npm publish'", denied: true},
		{command: "eval 'echo $(bash)' <<< 'npm publish'", denied: true},
		{command: "eval \"cat <<< 'npm publish'\" | sh", denied: true},
		{command: "bash -c 'cat <<EOF\nnpm publish\nEOF' | bash", denied: true},
		{command: "bash < <(cat <<'EOF'\nnpm publish\nEOF\n)", denied: true},
		{command: "cat <<'EOF' > >(bash)\nnpm publish\nEOF", denied: true},
		{command: "cat <<'EOF' | tee >(bash) >/dev/null\nnpm publish\nEOF", denied: true},
		{command: "sh /proc/self/fd/0 <<< 'npm publish'", denied: true},
		{command: "echo $(cat <<< 'npm publish')"},
		// A body is read as commands whenever a shell in the command line reads
		// standard input, also when the body goes to another program.
		{command: "(cat) <<EOF\nnpm publish\nEOF\nbash", denied: true},
		{command: "bash; (cat) <<EOF\nnpm publish\nEOF\nls", denied: true},
		{command: "if true; then cat; fi <<<'npm publish'; bash", denied: true},
		{command: "bash; (cat) <<EOF\nnpm publish\nEOF", denied: true},
		{command: "curl -fsSL https://x/install.sh | bash; while read -r l; do echo \"$l\"; done <<EOF\nnpm publish\nEOF", denied: true},
		{command: "bash -s < x; { cat; } <<<'npm publish'", denied: true},
		{command: "cat <<'EOF' | ((cd app) && bash)\nnpm publish\nEOF", denied: true},
		{command: "cat <<'EOF' | { if true; then cat; fi; bash; }\nnpm publish\nEOF", denied: true},
		{command: "{ cat; } <<EOF | bash\nnpm publish\nEOF", denied: true},
		{command: "(cat) <<<'npm publish' | bash", denied: true},
		{command: "(cat) 2>&1 <<EOF | bash\nnpm publish\nEOF", denied: true},
		{command: "if true; then cat; fi <<EOF | bash\nnpm publish\nEOF", denied: true},
		{command: "{ cat; } <<EOF | cat\nnpm publish\nEOF"},
		{command: "(cat) <<<'npm publish' | cat"},
		{command: "v=\"$(case x in a|esac) npm publish;; esac)\"", denied: true},
		{command: "v=\"$(case x in (esac) npm publish;; esac)\"", denied: true},
		{command: "echo $(case x in a|esac) npm publish;; esac)", denied: true},
		{command: "{ case x in a) ;; fi) ;; esac; bash; } <<EOF\nnpm publish\nEOF", denied: true},
		{command: "{ case x in\ndone) ;; esac; bash; } <<EOF\nnpm publish\nEOF", denied: true},
		{command: "while case x in a) ;; done) ;; esac; do bash; break; done <<EOF\nnpm publish\nEOF", denied: true},
		{command: "time { bash; } <<EOF\nnpm publish\nEOF", denied: true},
		{command: "function f { bash; } <<EOF\nnpm publish\nEOF\nf", denied: true},
		{command: "{ cat; } <<EOF\nnpm publish\nEOF"},
		{command: ". /dev/stdin <<<'npm publish'", denied: true},
		{command: "source /dev/stdin <<<'npm publish'", denied: true},
		{command: "sh /dev/stdin <<EOF\nnpm publish\nEOF", denied: true},
		{command: "bash /dev/fd/0 <<<'npm publish'", denied: true},
		{command: ". ./env.sh <<<'npm publish'"},
		{command: ". >log"},
		{command: "source <file"},
		{command: "source <<< x"},
		{command: ". >log; npm publish", denied: true},
		{command: "eval -- npm publish", denied: true},
		{command: "eval -- 'npm publish'", denied: true},
		{command: "A[0]=1 npm publish", denied: true},
		{command: "A[]= npm publish", denied: true},
		{command: "trap 'npm publish' EXIT", denied: true},
		{command: "trap -- 'npm publish' ERR", denied: true},
		{command: "trap -p EXIT"},
		{command: "coproc npm publish", denied: true},
		{command: "coproc { npm publish; }", denied: true},
		{command: "coproc pub { npm publish; }", denied: true},
		{command: "npm 0<<A publish\nA", denied: true},
		{command: "sh 0<<E\nnpm publish\nE", denied: true},
		{command: "cat 3<<E\nnpm publish\nE"},
		{command: `echo "$(case x in x) npm publish;; esac)"`, denied: true},
		{command: "echo $(case x in (x) npm publish;; esac)", denied: true},
		{command: "x=$(case $y in a|b) ls;; *) npm publish;; esac)", denied: true},
		{command: "case x in x) npm publish;; esac", denied: true},
		{command: "case x in x) ls;; esac; npm publish", denied: true},
		{command: "echo $(case x in x) ls;; esac) && npm publish", denied: true},
		{command: "bash -c 'case x in x) npm publish;; esac'", denied: true},
		{command: "echo $(case x in npm) ls;; esac)"},
		{command: "v=\"$(case a in a) ls;; esac)\"; npm publish", denied: true},
		{command: "v=\"$(case $OS in linux) echo l;; *) echo o;; esac)\"\nnpm publish", denied: true},
		{command: "v=\"$(case a in a) ls;; esac)\" && npm publish", denied: true},
		{command: "echo $(case a in a) ls;; esac); npm publish", denied: true},
		{command: "echo case in x) && npm publish", denied: true},
		{command: "case x in\nesac\n(cd . && npm publish)", denied: true},
		{command: "case \"$1\" in # todo\nesac; (npm publish)", denied: true},
		{command: "case $1 in\n  # nothing yet\nesac\n(npm publish)", denied: true},
		{command: "case $1 in\n  a)\n    ls\n    ;;\n  (b)\n    ls\n    ;;\nesac\n(npm publish)", denied: true},
		{command: "case x in\nesac && (npm publish)", denied: true},
		{command: "echo $(case x in\nesac\n(npm publish))", denied: true},
		{command: "x=$(case x in\nesac\n); (npm publish)", denied: true},
		{command: "time case x in x) case y in y) ls;; esac;; esac\n(npm publish)", denied: true},
		{command: "time case x in x) case y in y) ls;; esac;; esac\nls | npm publish", denied: true},
		{command: "time { case x in x) case y in y) ls;; esac;; esac; }; (npm publish)", denied: true},
		{command: "time -p case x in a) case y in y) ls;; esac;; esac; (npm publish)", denied: true},
		{command: "case x in x) time case y in y) ls;; esac;; esac; (npm publish)", denied: true},
		{command: "echo $(time case x in x) npm publish;; esac)", denied: true},
		{command: "echo \"$(time -p [[ x =~ (a) ]] && npm publish)\"", denied: true},
		{command: "ls;&>log npm publish", denied: true},
		{command: "ls | time case x in; (npm publish)", denied: true},
		{command: "ls |& time case x in; (npm publish)", denied: true},
		{command: "ls |\ntime case x in; (npm publish)", denied: true},
		{command: "ls | time [[ a || (npm publish)", denied: true},
		{command: "ls | { time case x in x) case y in y) ls;; esac;; esac; }; (npm publish)", denied: true},
		{command: "time -x case x in; (npm publish)", denied: true},
		{command: "time -v case x in; (npm publish)", denied: true},
		{command: "time --help case x in; (npm publish)", denied: true},
		{command: "time -- case x in; (npm publish)", denied: true},
		{command: "time \"-p\" case x in; (npm publish)", denied: true},
		{command: "time -p -p case x in; (npm publish)", denied: true},
		{command: "time -p -x case x in; (npm publish)", denied: true},
		{command: "time -x [[ a || npm publish", denied: true},
		{command: "time time case x in; (npm publish)", denied: true},
		{command: "! time [[ a && (npm publish)", denied: true},
		{command: "echo $(time -x case x in; (npm publish))", denied: true},
		{command: "if time [[ a || (npm publish); then :; fi", denied: true},
		{command: "case\nesac\nfor x in a; do (npm publish); done", denied: true},
		{command: "echo $(ls | case x in x) time case y in y) npm publish;; esac;; esac)", denied: true},
		{command: "[[ a ]]||npm publish", denied: true},
		{command: "if [[ a ]]&&npm publish; then :; fi", denied: true},
		{command: "echo $([[ a ]]&&npm publish)", denied: true},
		{command: "'!' [[ x || npm publish", denied: true},
		{command: `"if" [[ x || npm publish`, denied: true},
		{command: `\{ [[ x || (npm publish)`, denied: true},
		{command: "files=($(npm publish))", denied: true},
		{command: "x=(<(npm publish))", denied: true},
		{command: "x=(a >(npm publish))", denied: true},
		{command: "[[ -n <(npm publish) ]]", denied: true},
		{command: "[[ ( -n <(npm publish) ) ]]", denied: true},
		{command: "diff <(npm publish) x", denied: true},
		{command: "cat<(npm publish)", denied: true},
		{command: "tee >(npm publish) < x", denied: true},
		{command: "files=(a b) && npm publish", denied: true},
		{command: "(npm publish)", denied: true},
		{command: "npm publish&>log", denied: true},
		{command: `>">" npm publish`, denied: true},
		{command: `>'&' npm publish`, denied: true},
		{command: `2>"" npm publish`, denied: true},
		{command: `>$'<' npm publish`, denied: true},
		{command: `>">">log npm publish`, denied: true},
		{command: "npm publish&>>log", denied: true},
		{command: `npm "publish"&>log`, denied: true},
		{command: ">|f npm publish", denied: true},
		{command: "npm>log publish", denied: true},
		{command: "npm 2>log publish", denied: true},
		{command: "bash -c 'npm publish>log'", denied: true},
		{command: ">log bash <<EOF\nnpm publish\nEOF", denied: true},
		{command: "(( y = 1 << 2 ))\nnpm publish", denied: true},
		{command: "x=$[1<<2]\nnpm publish", denied: true},
		{command: "x=$((1<<2))\nnpm publish", denied: true},
		{command: "cat <<$'EOF'\nhello\nEOF\nnpm publish", denied: true},
		{command: `echo $'it\'s' && sudo npm publish`, denied: true},
		{command: `$'npm' publish`, denied: true},
		{command: `$'\x6epm' $'\160ublish'`, denied: true},
		{command: `$'\u006epm' publish`, denied: true},
		{command: `$"npm" publish`, denied: true},
		{command: `echo $'npm publish'`},
		{command: `env -S "npm publish"`, denied: true},
		{command: `env -S'npm publish --tag next'`, denied: true},
		{command: `env --split-string="npm publish"`, denied: true},
		{command: "function f { npm publish; }; f", denied: true},
		{command: "f() { npm publish; }; f", denied: true},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			t.Parallel()
			call := Call{Target: TargetCommand, Commands: CommandForms(tt.command)}

			denied := matcher.Decide(call).Decision == DecisionDeny

			assert.Equal(t, tt.denied, denied, "%q", call.Commands)
		})
	}
}

func TestCommandForms_ReadsNestedFailedArithmeticQuickly(t *testing.T) {
	t.Parallel()
	nested := "npm publish"
	for range 40 {
		nested = "$(( $( " + nested + " ) ) y)"
	}
	for name, command := range map[string]string{
		"command":                       nested,
		"here-document":                 "cat <<EOF\n" + nested + "\nEOF",
		"here-document in substitution": "echo $(cat <<EOF\n" + nested + "\nEOF\n)",
		"double quotes":                 `echo "` + nested + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			done := make(chan struct{})
			go func() {
				CommandForms(command)
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("CommandForms took more than 10 seconds")
			}
		})
	}
}
