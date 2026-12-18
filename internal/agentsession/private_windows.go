//go:build windows

package agentsession

// isPrivateDir is false on Windows, where session files are not used.
func isPrivateDir(string) bool {
	return false
}

// isPrivateFile always returns false on Windows, which does not use session files.
func isPrivateFile(string) bool {
	return false
}
