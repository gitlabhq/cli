package gaig

import "strings"

// JoinAnd joins items into an English list with a serial comma, such as
// "Claude Code, Codex, and Cursor".
func JoinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
}
