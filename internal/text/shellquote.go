package text

import (
	"regexp"
	"strings"
)

var (
	shellSafeRe        = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
	shellQuoteReplacer = strings.NewReplacer(`'`, `'\''`, `\`, `'\\'`)
)

// ShellQuote returns s as one shell word that POSIX shells and fish read
// literally. It single-quotes s unless every character is one the shell treats
// literally. Quotes and backslashes go outside the quotes because fish treats
// \' and \\ as escapes inside them.
func ShellQuote(s string) string {
	if shellSafeRe.MatchString(s) {
		return s
	}
	return "'" + shellQuoteReplacer.Replace(s) + "'"
}
