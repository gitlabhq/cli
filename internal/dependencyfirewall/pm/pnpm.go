package pm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

type pnpmManager struct{ npmManager }

// Pnpm returns the pnpm package manager. pnpm 10 reads npm's npm_config_*
// variables and trusts NODE_EXTRA_CA_CERTS like npm, while pnpm 11 and later
// read only their own pnpm_config_* variables, so it pins both families.
func Pnpm() PackageManager { return pnpmManager{npmManager{name: "pnpm", binary: "pnpm"}} }

// Pnpx returns pnpm run as pnpx, which is pnpm dlx.
func Pnpx() PackageManager { return pnpmManager{npmManager{name: "pnpm", binary: "pnpx"}} }

func (m pnpmManager) Environment(proxyURL string) []string {
	// pnpm 11 and later ignore npm_config_*, and every pnpm source of a proxy
	// (pnpm-workspace.yaml, the global config.yaml, .npmrc) outranks
	// HTTPS_PROXY, but pnpm_config_* outranks them all. Each routing key is
	// resolved on its own, and no-proxy replaces NO_PROXY rather than adding
	// to it, so the whole family is pinned with the same non-empty sentinel
	// npm uses. pnpm 10 reads "no-proxy" ahead of "noproxy", and both majors
	// use the http-proxy key for a plaintext registry.
	//
	// An empty PNPM_CONFIG_CA beats any cafile or ca setting in pnpm 11, which
	// would otherwise replace the root store that NODE_EXTRA_CA_CERTS extends
	// and make pnpm distrust the inspection proxy.
	return append(m.npmManager.Environment(proxyURL),
		"NPM_CONFIG_HTTP_PROXY="+proxyURL,
		"NPM_CONFIG_NO_PROXY="+npmNoProxySentinel,
		"PNPM_CONFIG_HTTPS_PROXY="+proxyURL,
		"PNPM_CONFIG_HTTP_PROXY="+proxyURL,
		"PNPM_CONFIG_PROXY="+proxyURL,
		"PNPM_CONFIG_NO_PROXY="+npmNoProxySentinel,
		"PNPM_CONFIG_NOPROXY="+npmNoProxySentinel,
		"PNPM_CONFIG_CA=",
	)
}

const pnpmWorkspaceManifest = "pnpm-workspace.yaml"

// pnpm10WorkspaceRoutingKeys are the pnpm-workspace.yaml settings that pnpm
// 10 applies over every environment variable, so Environment cannot pin them.
var pnpm10WorkspaceRoutingKeys = []string{"httpsProxy", "httpProxy", "noProxy"}

// Setup refuses to run pnpm 10 or earlier when a pnpm-workspace.yaml it would
// read sets a routing key, rather than let that traffic bypass the proxy.
// The version check runs only when such a key is present. pnpm --version
// reports the pnpm that packageManager or corepack switches to, so it runs
// in each directory pnpm may switch to, and the oldest pnpm decides. It runs
// with the child's environment so that download goes through the proxy too.
// pnpx would pass --version to the package it runs, so for pnpx the check
// asks the pnpm installed beside it.
func (m pnpmManager) Setup(ctx context.Context, in setupInput) (setupResult, error) {
	dirs, sure := pnpmDirOptions(in.args, m.binary == "pnpx")
	file, keys, err := pnpmWorkspaceRouting(in.dir, dirs, in.parent)
	if err != nil {
		return setupResult{}, err
	}
	if len(keys) == 0 {
		return setupResult{stop: func() {}}, nil
	}
	bin := in.bin
	if m.binary == "pnpx" {
		bin = filepath.Join(filepath.Dir(bin), strings.Replace(filepath.Base(bin), "pnpx", "pnpm", 1))
	}
	var version string
	oldest := 0
	for i, dir := range pnpmVersionDirs(in.dir, dirs, sure) {
		v, major, err := pnpmVersion(ctx, in.exec, in.childEnv(), bin, dir)
		if err != nil {
			return setupResult{}, err
		}
		if i == 0 || major < oldest {
			version, oldest = v, major
		}
	}
	if oldest >= 11 {
		return setupResult{stop: func() {}}, nil
	}
	return setupResult{}, fmt.Errorf("pnpm %s applies %s from %s ahead of the Dependency Firewall's proxy, so its traffic would not be checked; remove the setting or use pnpm 11 or later", version, strings.Join(keys, ", "), file)
}

// pnpmVersionDirs returns the directories to ask for the pnpm version, "" for
// the working directory: each of dirs that exists, and the working directory
// unless pnpm surely switches to one of dirs. A directory that doesn't exist
// is left out, because pnpm 11 and later fail on it before printing a
// version, and so does a run that switches to it.
func pnpmVersionDirs(base string, dirs []string, sure bool) []string {
	var out []string
	if !sure {
		out = append(out, "")
	}
	for _, dir := range dirs {
		abs := absUnder(base, dir)
		if info, err := os.Stat(abs); err == nil && info.IsDir() && !slices.Contains(out, abs) {
			out = append(out, abs)
		}
	}
	if len(out) == 0 {
		out = append(out, "")
	}
	return out
}

// pnpmDirOptions returns the directories in args that pnpm may read as the
// value of -C, --dir or --prefix, up to where pnpm passes the rest on: "--",
// test or start, the name exec, run, dlx or create takes, or pnpx's package.
// It also reports whether pnpm surely reads one of them that way, which an
// option spelled in full guarantees only before the first word that isn't an
// option: pnpm runs an unknown first word as a script and passes it the
// options after it. A word after an option without "=" may be that option's
// value, so from there it scans to "--", and it takes that word as a
// directory when the option may be one of those three: an extra directory can
// refuse a run but never skips a check.
func pnpmDirOptions(args []string, pnpx bool) ([]string, bool) {
	var dirs []string
	var positional int
	var sure bool
	passThroughAfter := 2
	if pnpx {
		passThroughAfter = 1
	}
	maybeValue, maybeDir, uncertain := false, false, false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "-") {
			name, dir, hasValue := strings.Cut(arg, "=")
			if slices.Contains([]string{"C", "dir", "prefix"}, strings.TrimLeft(name, "-")) {
				if !hasValue && i+1 < len(args) {
					i++
					dir, hasValue = args[i], true
				}
				if hasValue {
					dirs, sure = append(dirs, dir), sure || (positional == 0 && !uncertain)
				}
				maybeValue = false
				continue
			}
			isDir := pnpmDirOption(name)
			if isDir && hasValue {
				dirs = append(dirs, dir)
			}
			maybeValue = !hasValue
			maybeDir = isDir && !hasValue
			continue
		}
		if maybeValue {
			maybeValue = false
			uncertain = true
			if maybeDir {
				dirs = append(dirs, arg)
			}
		}
		if uncertain {
			continue
		}
		positional++
		if !pnpx && positional == 1 {
			switch arg {
			case "test", "t", "tst", "start":
				return dirs, sure
			case "exec", "run", "run-script", "dlx", "create":
				continue
			}
			passThroughAfter = 0
		}
		if positional == passThroughAfter {
			break
		}
	}
	return dirs, sure
}

// pnpmDirOption reports whether pnpm may read the option name, the part of an
// argument before any "=", as -C, --dir or --prefix. nopt drops every leading
// dash, splits a cluster such as -rC into -r -C, and takes a prefix of a long
// option, such as -prefi, when no other option of the command starts with it.
func pnpmDirOption(name string) bool {
	bare := strings.TrimLeft(name, "-")
	return bare != "" && (strings.HasSuffix(bare, "C") || slices.ContainsFunc([]string{"dir", "prefix"}, func(option string) bool {
		return strings.HasPrefix(option, bare)
	}))
}

// pnpmWorkspaceRouting returns the first pnpm-workspace.yaml that pnpm 10
// could read and the routing keys it sets. It checks every candidate pnpm
// might pick: the NPM_CONFIG_WORKSPACE_DIR manifest and the nearest manifest
// above the working directory and each directory option.
func pnpmWorkspaceRouting(dir string, dirs, parent []string) (string, []string, error) {
	var files []string
	for _, key := range []string{"NPM_CONFIG_WORKSPACE_DIR", "npm_config_workspace_dir"} {
		if wsDir := lookupEnv(parent, key); wsDir != "" {
			files = append(files, filepath.Join(absUnder(dir, wsDir), pnpmWorkspaceManifest))
		}
	}
	for _, start := range append([]string{dir}, dirs...) {
		if file, ok := findUp(absUnder(dir, start), pnpmWorkspaceManifest); ok {
			files = append(files, file)
		}
	}

	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", nil, fmt.Errorf("failed to read %s: %w", file, err)
		}
		var settings map[string]any
		if err := yaml.Unmarshal(data, &settings); err != nil {
			return "", nil, parseError(file, err)
		}
		var keys []string
		for _, key := range pnpm10WorkspaceRoutingKeys {
			if _, ok := settings[key]; ok {
				keys = append(keys, key)
			}
		}
		if len(keys) > 0 {
			return file, keys, nil
		}
	}
	return "", nil, nil
}

// pnpmVersion returns the version pnpm --version prints in dir, or in the
// working directory when dir is "", and its major number. It passes only
// --dir, never the user's own options: pnpm runs a word after an option it
// doesn't take a value for as a script or command, even with --version.
func pnpmVersion(ctx context.Context, exec Executor, env []string, bin, dir string) (string, int, error) {
	var stdout, stderr bytes.Buffer
	args := []string{"--version"}
	if dir != "" {
		args = []string{"--dir", dir, "--version"}
	}
	if err := exec.ExecWithIO(ctx, bin, args, env, nil, &stdout, &stderr); err != nil {
		return "", 0, fmt.Errorf("failed to read the pnpm version: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return parsePnpmVersion(stdout.String())
}

// parsePnpmVersion returns the version that pnpm --version printed as out, the
// last word, after any notice a Corepack shim prints, and its major number.
func parsePnpmVersion(out string) (string, int, error) {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", 0, errors.New("failed to read the pnpm version: pnpm --version printed nothing")
	}
	version := fields[len(fields)-1]
	majorText, _, _ := strings.Cut(version, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil || major <= 0 {
		return "", 0, fmt.Errorf("failed to parse the pnpm version %q", version)
	}
	return version, major, nil
}

func absUnder(base, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(base, path)
}

// findUp returns the path of name in dir or its nearest ancestor that has it.
func findUp(dir, name string) (string, bool) {
	for p := range ancestors(dir) {
		file := filepath.Join(p, name)
		if _, err := os.Stat(file); err == nil {
			return file, true
		}
	}
	return "", false
}
