//go:build windows

package login

// dirWritable has no access(2) to ask on Windows. --apt is Linux only, and
// validateApt refuses every other platform before it calls this.
func dirWritable(string) error {
	return nil
}

// rootOnlyWritable is never reached on Windows, for the reason dirWritable
// gives.
func rootOnlyWritable(string, bool) (string, error) {
	return "", nil
}
