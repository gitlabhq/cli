package login

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// netrcLogin is the user name in the entry loginGo writes. The registry
// ignores it and reads only the password, but the go command skips an entry
// without one.
const netrcLogin = "glab"

// netrcPath returns the file the go command reads credentials from on goos,
// resolved the way cmd/go/internal/auth does since Go 1.24: NETRC wins; on
// Windows an existing _netrc comes next, and an error checking for it other
// than "not found" is returned; otherwise .netrc. Go 1.23 and older read only
// _netrc on Windows.
func netrcPath(goos string) (string, error) {
	if path := os.Getenv("NETRC"); path != "" {
		return path, nil
	}
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	if goos == "windows" {
		legacy := filepath.Join(home, "_netrc")
		_, err := os.Stat(legacy)
		if err == nil {
			return legacy, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
	}
	return filepath.Join(home, ".netrc"), nil
}

// loginGo writes a .netrc entry for registry's host and returns the file it
// wrote. goos picks the file, as for netrcPath.
//
// The machine is the host with its port, as typed: the go command looks the
// entry up by the request URL's host, port included, so "ar.example.com" never
// matches a GOPROXY on "ar.example.com:8443".
func loginGo(registry *url.URL, token, goos string) (string, error) {
	path, err := netrcPath(goos)
	if err != nil {
		return "", err
	}
	entry := fmt.Sprintf("machine %s login %s password %s", registry.Host, netrcLogin, token)
	return path, upsertLines(path, func(lines []string) ([]string, error) {
		return upsertNetrcMachine(lines, registry.Host, entry), nil
	})
}

// upsertNetrcMachine puts entry on the first line and removes the go
// command's credentials for machine from the rest of lines.
//
// The first line is the one place where an entry cannot change how the rest
// of the file reads: no earlier entry is open for it to cut short, no macro
// can swallow it, and no default comes before it. The go command and curl
// both use the first entry for a machine, so a stale one further down loses.
//
// The rest is read the way cmd/go/internal/auth.parseNetrc reads it: keyword
// and value pairs counted from the start of each line, no comments, a
// macdef's body running to the next empty line, and the search ending at a
// default that is the last unpaired word on its line. Between a machine pair
// for machine and the next machine or default pair, the machine, login and
// password pairs are removed. Other pairs are kept: the go command ignores
// them, so every other machine keeps the credential it had, and a "#" comment
// or a macro in that span stays. A default pair ends the span, as it ends the
// entry for curl, so a curl default keeps its login and password. It does not
// end the span when the go command has an entry open, a machine without a
// login or password, before the removed machine pair: the go command reads
// past the default, so a password after it would complete that entry. A line
// that loses no pair is kept byte for byte.
func upsertNetrcMachine(lines []string, machine, entry string) []string {
	out := make([]string, 0, len(lines)+1)
	out = append(out, entry)
	inMacro, ours := false, false
	// The go command's entry open at the end of out: what it has read since
	// the last machine pair, until it has a machine, login and password.
	var hasMachine, hasLogin, hasPassword bool

	for n, line := range lines {
		if inMacro {
			inMacro = line != ""
			out = append(out, line)
			continue
		}

		fields := strings.Fields(line)
		kept := make([]string, 0, len(fields))
		i := 0
		for ; i < len(fields)-1; i += 2 {
			switch fields[i] {
			case "machine":
				ours = fields[i+1] == machine
			case "default":
				ours = ours && hasMachine
			case "macdef":
				inMacro = true
			}
			if ours && slices.Contains(netrcCredentialKeywords, fields[i]) {
				continue
			}
			kept = append(kept, fields[i], fields[i+1])

			switch fields[i] {
			case "machine":
				hasMachine, hasLogin, hasPassword = true, false, false
			case "login":
				hasLogin = true
			case "password":
				hasPassword = true
			}
			if hasMachine && hasLogin && hasPassword {
				hasMachine, hasLogin, hasPassword = false, false, false
			}
		}
		kept = append(kept, fields[i:]...)

		switch {
		case len(kept) == len(fields):
			out = append(out, line)
		case len(kept) > 0:
			out = append(out, strings.Join(kept, " "))
		}
		if i < len(fields) && fields[i] == "default" {
			return append(out, lines[n+1:]...)
		}
	}
	return out
}

var netrcCredentialKeywords = []string{"machine", "login", "password"}
