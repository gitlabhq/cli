package pm

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// resolveWrapperScript returns the absolute path of the build wrapper script in
// dir. It never searches PATH or the parent directories, so a run can't pick
// up another project's script.
func resolveWrapperScript(dir, unixName, windowsName string) (string, error) {
	return resolveWrapperScriptOS(runtime.GOOS, dir, unixName, windowsName)
}

func resolveWrapperScriptOS(goos, dir, unixName, windowsName string) (string, error) {
	name := unixName
	if goos == "windows" {
		name = windowsName
	}
	abs, err := filepath.Abs(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s not found in %s", name, dir)
	}
	if goos != "windows" && info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s in %s is not executable", name, dir)
	}
	return abs, nil
}

// wrapperDistributionURL returns the distributionUrl in the properties file at
// path.
func wrapperDistributionURL(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	props, err := parseJavaProperties(string(raw))
	if err != nil {
		return "", fmt.Errorf("failed to parse %s: %w", path, err)
	}
	url := strings.TrimSpace(props["distributionUrl"])
	if url == "" {
		return "", fmt.Errorf("%s has no distributionUrl", path)
	}
	return url, nil
}

// wrapperDistributionName returns the file name of a distribution URL without
// its extension, such as "gradle-8.14.3-bin".
func wrapperDistributionName(url string) string {
	name := url[strings.LastIndexByte(url, '/')+1:]
	return strings.TrimSuffix(name, filepath.Ext(name))
}
