package text

import (
	"regexp"
	"strings"
)

var shellSafeRe = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

// ShellQuote returns s as one POSIX shell word. It single-quotes s unless
// every character is one the shell treats literally.
func ShellQuote(s string) string {
	if shellSafeRe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
