package toolcallmatcher

import "testing"

// FuzzCommandForms checks that no command makes CommandForms panic, as the
// hook runs it on every command an agent sends. go test runs the seeds, and
// go test -fuzz FuzzCommandForms looks for more.
func FuzzCommandForms(f *testing.F) {
	for _, seed := range []string{
		"npm publish", "cd app && npm publish", "bash -c 'npm publish'", "sudo -u root env A=1 npm publish",
		"echo \"$(npm publish)\"", "cat <<EOF | sh\nnpm publish\nEOF", "bash <<< 'npm publish'",
		". /dev/stdin <<< x", ". >log", "source <<< x", "eval --", "trap", "trap -- x", "A[0]=1",
		"x=(a (b) c)", "[[ $x =~ ((a)|b) ]]", "((npm publish) )", "$((", "$(( $( x ) ) y)", "`a \\` b`",
		"case x in x) ls;; esac", "$(case x in (x) ls;; esac)", "coproc", "coproc a {", "0<<", "<<", "<<<",
		">", "2>&", "&>", ">|", "<(", ">(", "{fd}>x", "'", "\"", "$'", "\\", "(", ")", "[[", "]]", "|", "&&",
		"env -S", "env -S'npm publish'", "timeout", "sudo --", "command -v npm", "function f", "! ;",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, command string) {
		forms := CommandForms(command)
		if len(forms) == 0 || forms[0] != command {
			t.Fatalf("CommandForms(%q) = %q, want the command first", command, forms)
		}
	})
}
