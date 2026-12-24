package pm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// configSetting is one config value and where it came from: an environment
// variable name, or a file path with the key.
type configSetting struct {
	source string
	value  string
}

// configLayers is a manager's config sources, highest precedence first. npm
// and Yarn Classic resolve each key separately: the first layer that sets a
// key wins, even with a value such as "" or "null" that leaves it unset.
type configLayers []map[string]configSetting

func (c configLayers) get(key string) (configSetting, bool) {
	for _, layer := range c {
		if s, ok := layer[key]; ok {
			return s, true
		}
	}
	return configSetting{}, false
}

// value returns the setting for key, and false when it is absent or holds a
// value npm reads as unset.
func (c configLayers) value(key string) (configSetting, bool) {
	s, ok := c.get(key)
	if !ok {
		return configSetting{}, false
	}
	switch s.value {
	case "", "false", "null", "undefined":
		return configSetting{}, false
	}
	return s, true
}

func (s configSetting) proxy() upstreamProxy {
	return upstreamProxy{Source: s.source, URL: s.value}
}

func fileSource(path, key string) string { return path + " (" + key + ")" }

// npmUpstreamProxy picks the proxy npm uses for an HTTPS request: https-proxy
// from any layer, then proxy from any layer, then HTTPS_PROXY. Both noproxy
// and NO_PROXY apply (observed with npm 11.17; @npmcli/agent alone would let
// noproxy replace NO_PROXY).
func npmUpstreamProxy(config configLayers, environ []string) (upstreamProxy, bool) {
	var upstream upstreamProxy
	if s, ok := config.value("https-proxy"); ok {
		upstream = s.proxy()
	} else if s, ok := config.value("proxy"); ok {
		upstream = s.proxy()
	} else if key, value, ok := firstSetEnv(environ, true, "HTTPS_PROXY", "https_proxy"); ok {
		upstream = upstreamProxy{Source: key, URL: value}
	} else {
		return upstreamProxy{}, false
	}
	noproxy, _ := config.value("noproxy")
	upstream.NoProxy = joinNoProxy(noproxy.value, envNoProxy(environ))
	return upstream, true
}

// readNpmConfig loads the npm config layers that can set a proxy: the
// npm_config_* environment, the user config and the global npmrc, as
// @npmcli/config 10 (npm 11) loads them. The project .npmrc, npm's builtin
// npmrc, workspace roots and command-line flags are not read, and neither is
// a user or global file inside the project.
func readNpmConfig(environ []string, dir string) (configLayers, error) {
	files := newConfigFiles(dir)
	home := homeDir(environ)
	config := configLayers{npmEnvLayer(environ)}
	if userFile := npmUserConfigPath(config, home, dir); userFile != "" {
		layer, err := readNpmrc(files, userFile, environ)
		if err != nil {
			return nil, err
		}
		config = append(config, layer)
	}
	// The user file can move the global one through prefix or globalconfig.
	globalFile := npmGlobalConfigPath(config, environ, home, dir)
	if globalFile == "" {
		return config, nil
	}
	layer, err := readNpmrc(files, globalFile, environ)
	if err != nil {
		return nil, err
	}
	return append(config, layer), nil
}

// npmEnvLayer reads npm_config_* variables the way npm and Yarn Classic do:
// the prefix in any case, the key lowercased with "_" after its first
// character meaning "-", and empty values ignored. The last duplicate wins.
func npmEnvLayer(environ []string) map[string]configSetting {
	const prefix = "npm_config_"
	layer := map[string]configSetting{}
	for _, e := range environ {
		k, v, ok := strings.Cut(e, "=")
		if !ok || v == "" || len(k) <= len(prefix) || !strings.EqualFold(k[:len(prefix)], prefix) {
			continue
		}
		key := k[len(prefix):]
		if !strings.HasPrefix(key, "//") {
			key = strings.ToLower(key[:1] + strings.ReplaceAll(key[1:], "_", "-"))
		}
		value, _ := npmEnvReplace(strings.TrimSpace(v), environ)
		layer[key] = configSetting{source: k, value: value}
	}
	return layer
}

func npmUserConfigPath(config configLayers, home, dir string) string {
	if s, ok := config.get("userconfig"); ok {
		return npmPath(s.value, home, dir)
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".npmrc")
}

// npmGlobalConfigPath returns globalconfig, else prefix/etc/npmrc.
func npmGlobalConfigPath(config configLayers, environ []string, home, dir string) string {
	if s, ok := config.get("globalconfig"); ok {
		return npmPath(s.value, home, dir)
	}
	prefix := npmDefaultPrefix(environ)
	if s, ok := config.get("prefix"); ok {
		prefix = npmPath(s.value, home, dir)
	}
	if prefix == "" {
		return ""
	}
	return filepath.Join(prefix, "etc", "npmrc")
}

// npmDefaultPrefix returns $PREFIX, else the prefix of the node binary npm
// runs under: the directory above its bin directory, or its own directory on
// Windows. Yarn Classic uses the same default.
func npmDefaultPrefix(environ []string) string {
	if prefix := lookupEnv(environ, "PREFIX"); prefix != "" {
		return prefix
	}
	node, ok := lookPathIn(environ, "node")
	if !ok {
		return ""
	}
	// process.execPath, which npm derives the prefix from, has symlinks
	// resolved.
	if resolved, err := filepath.EvalSymlinks(node); err == nil {
		node = resolved
	}
	if runtime.GOOS == "windows" {
		return filepath.Dir(node)
	}
	prefix := filepath.Dir(filepath.Dir(node))
	if destdir := lookupEnv(environ, "DESTDIR"); destdir != "" {
		prefix = filepath.Join(destdir, prefix)
	}
	return prefix
}

// npmPath resolves a path-typed npm setting: a leading ~/ is the home
// directory, and a relative path is relative to the working directory.
func npmPath(value, home, dir string) string {
	if home != "" && (strings.HasPrefix(value, "~/") || (runtime.GOOS == "windows" && strings.HasPrefix(value, `~\`))) {
		return filepath.Join(home, value[2:])
	}
	if filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	return filepath.Join(dir, value)
}

// readNpmrc reads an npmrc file as one config layer, expanding ${VAR} as npm
// does. A missing file, or one inside the project, is an empty layer.
func readNpmrc(files configFiles, path string, environ []string) (map[string]configSetting, error) {
	data, ok, err := files.read(path)
	if !ok {
		return nil, err
	}
	values := parseIni(data)
	layer := make(map[string]configSetting, len(values))
	for k, v := range values {
		value, _ := npmEnvReplace(v, environ)
		layer[k] = configSetting{source: fileSource(path, k), value: value}
	}
	return layer, nil
}

// yarnIsBerry reports whether yarn in dir runs Yarn 2 or later: the nearest
// package.json with a packageManager field pins yarn@2 or later, as Corepack
// reads it, or a .yarnrc.yml from dir up sets yarnPath, which Classic hands
// the run to, to a release that isn't Yarn 1. Otherwise the yarn on PATH is
// taken to be Classic, the version Corepack and the yarn npm package install
// by default. These project files only pick which rules apply, never a proxy.
// A yarn 1 on PATH without Corepack ignores packageManager and still runs
// Classic, which glab then treats as Berry.
func yarnIsBerry(dir string) (bool, error) {
	major, yarnPath, err := yarnVersion(dir)
	return major >= 2 || (major == 0 && yarnPath != ""), err
}

// yarnMajor returns the yarn major version that runs in dir: the
// packageManager pin, else the version in the file name of the nearest
// yarnPath release (.yarn/releases/yarn-<major>.<minor>.<patch>.cjs). It
// returns 0 when neither names one.
func yarnMajor(dir string) (int, error) {
	major, _, err := yarnVersion(dir)
	return major, err
}

// yarnVersion returns yarnMajor's version and, when no packageManager pin
// names one, the nearest yarnPath.
func yarnVersion(dir string) (int, string, error) {
	major, err := packageManagerMajor(dir, "yarn")
	if err != nil || major != 0 {
		return major, "", err
	}
	yarnPath, err := nearestYarnPath(dir)
	if err != nil {
		return 0, "", err
	}
	version, ok := strings.CutPrefix(filepath.Base(yarnPath), "yarn-")
	if !ok {
		return 0, yarnPath, nil
	}
	return leadingInt(version), yarnPath, nil
}

// nearestYarnPath returns the yarnPath set by the nearest .yarnrc.yml from dir
// up, or "" when none sets it.
func nearestYarnPath(dir string) (string, error) {
	for p := range ancestors(dir) {
		var rc struct {
			YarnPath string `yaml:"yarnPath"`
		}
		path := filepath.Join(p, ".yarnrc.yml")
		data, found, err := readConfigFile(path)
		if err != nil {
			return "", err
		}
		if !found {
			continue
		}
		if err := yaml.Unmarshal(data, &rc); err != nil {
			return "", parseError(path, err)
		}
		if rc.YarnPath != "" {
			return rc.YarnPath, nil
		}
	}
	return "", nil
}

// packageManagerMajor returns the major version of the package manager name
// pinned by the "packageManager" field of the nearest package.json that has
// one, from dir up, skipping node_modules as Corepack does. It returns 0 when
// none pins name.
func packageManagerMajor(dir, name string) (int, error) {
	for p := range ancestors(dir) {
		if filepath.Base(p) == "node_modules" {
			continue
		}
		path := filepath.Join(p, "package.json")
		data, ok, err := readConfigFile(path)
		if err != nil {
			return 0, err
		}
		if !ok {
			continue
		}
		var manifest struct {
			PackageManager string `json:"packageManager"`
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			return 0, jsonParseError(path, data, err)
		}
		if manifest.PackageManager == "" {
			continue
		}
		version, pinned := strings.CutPrefix(manifest.PackageManager, name+"@")
		if !pinned {
			return 0, nil
		}
		return leadingInt(version), nil
	}
	return 0, nil
}

// leadingInt returns the number s starts with, or 0 when it starts with no
// digit.
func leadingInt(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// berryUpstreamProxy follows Yarn 4's httpsProxy lookup: YARN_HTTPS_PROXY,
// then ~/.yarnrc.yml. The .yarnrc.yml files from dir up are not read. An
// empty httpsProxy means a direct connection, and Berry applies no NO_PROXY.
// Per-host networkSettings are not read. With no httpsProxy, Berry connects
// directly; this returns false so the inspection proxy keeps HTTPS_PROXY, in
// case the run is Classic after all.
func berryUpstreamProxy(environ []string, files configFiles) (upstreamProxy, bool, error) {
	// Berry takes an empty YARN_HTTPS_PROXY as set, so it connects directly
	// even when ~/.yarnrc.yml names a proxy (verified against Yarn 4.9.2).
	for _, e := range slices.Backward(environ) {
		if k, v, ok := strings.Cut(e, "="); ok && strings.EqualFold(k, "YARN_HTTPS_PROXY") {
			return upstreamProxy{Source: k, URL: v}, true, nil
		}
	}
	var rc struct {
		HTTPSProxy *string `yaml:"httpsProxy"`
	}
	file, err := readHomeYarnrcYML(files, homeDir(environ), &rc)
	if err != nil || rc.HTTPSProxy == nil {
		return upstreamProxy{}, false, err
	}
	value, err := shellEnvReplace(*rc.HTTPSProxy, environ)
	if err != nil {
		return upstreamProxy{}, false, fmt.Errorf("httpsProxy in %s: %w", file, err)
	}
	return upstreamProxy{Source: fileSource(file, "httpsProxy"), URL: value}, true, nil
}

func readHomeYarnrcYML(files configFiles, home string, rc any) (string, error) {
	if home == "" {
		return "", nil
	}
	file := filepath.Join(home, ".yarnrc.yml")
	data, found, err := files.read(file)
	if err != nil || !found {
		return file, err
	}
	if err := yaml.Unmarshal(data, rc); err != nil {
		return file, parseError(file, err)
	}
	return file, nil
}

// yarnClassicUpstreamProxy follows Yarn 1.22 for HTTPS requests: https-proxy,
// then proxy. An https-proxy of false means a direct connection. Classic
// applies no NO_PROXY to a configured proxy; with none it falls back to
// HTTPS_PROXY, which the inspection proxy uses by default.
func yarnClassicUpstreamProxy(environ []string, files configFiles) (upstreamProxy, bool, error) {
	config, err := readYarnClassicConfig(environ, files)
	if err != nil {
		return upstreamProxy{}, false, err
	}
	if s, ok := config.get("https-proxy"); ok && s.value == "false" {
		return upstreamProxy{Source: s.source}, true, nil
	}
	if s, ok := config.value("https-proxy"); ok {
		return s.proxy(), true, nil
	}
	s, ok := config.value("proxy")
	return s.proxy(), ok, nil
}

// yarnClassicPlainHTTPProxy follows Yarn 1.22 for plain-HTTP requests, which
// use only proxy and, without it, HTTP_PROXY.
func yarnClassicPlainHTTPProxy(environ []string, files configFiles) (upstreamProxy, bool, error) {
	config, err := readYarnClassicConfig(environ, files)
	if err != nil {
		return upstreamProxy{}, false, err
	}
	s, ok := config.value("proxy")
	return s.proxy(), ok, nil
}

// readYarnClassicConfig loads the config layers Yarn 1.22 reads a proxy from,
// highest precedence first: its own (see readYarnClassicOwnConfig), then
// npm's (npm_config_*, the user .npmrc, then <prefix>/etc/npmrc), which
// Classic consults only for a key its own config leaves undefined. The .yarnrc
// and .npmrc files of the project and its ancestors are not read, and neither
// is a user or global file inside the project.
func readYarnClassicConfig(environ []string, files configFiles) (configLayers, error) {
	home := homeDir(environ)
	prefix := npmDefaultPrefix(environ)
	config, err := readYarnClassicOwnConfig(environ, files, home, prefix)
	if err != nil {
		return nil, err
	}
	// Classic matches these variable names case-insensitively.
	_, npmUser, _ := firstSetEnv(environ, true, "NPM_CONFIG_USERCONFIG", "YARN_USERCONFIG")
	if npmUser == "" && home != "" {
		npmUser = filepath.Join(home, ".npmrc")
	}
	var npmGlobal string
	if prefix != "" {
		npmGlobal = filepath.Join(prefix, "etc", "npmrc")
	}

	config = append(config, npmEnvLayer(environ))
	for _, file := range []string{npmUser, npmGlobal} {
		if file == "" {
			continue
		}
		data, ok, err := files.read(file)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		values := parseIni(data)
		layer := make(map[string]configSetting, len(values))
		for k, v := range values {
			value, missing := npmEnvReplace(v, environ)
			if missing {
				return nil, fmt.Errorf("failed to read %s: %w", file, errUnsetEnv)
			}
			layer[k] = configSetting{source: fileSource(file, k), value: value}
		}
		config = append(config, layer)
	}
	return config, nil
}

// readYarnClassicOwnConfig loads Yarn 1.22's own config layers, highest
// precedence first: YARN_HTTPS_PROXY, YARN_PROXY and YARN_CAFILE, the user
// .yarnrc, then <prefix>/etc/yarnrc.
func readYarnClassicOwnConfig(environ []string, files configFiles, home, prefix string) (configLayers, error) {
	_, yarnUser, _ := firstSetEnv(environ, true, "YARN_USERCONFIG")
	if yarnUser == "" && home != "" {
		yarnUser = filepath.Join(home, ".yarnrc")
	}
	var yarnGlobal string
	if prefix != "" {
		yarnGlobal = filepath.Join(prefix, "etc", "yarnrc")
	}

	yarnEnv := map[string]configSetting{}
	for key, name := range map[string]string{"https-proxy": "YARN_HTTPS_PROXY", "proxy": "YARN_PROXY", "cafile": "YARN_CAFILE"} {
		if k, v, ok := firstSetEnv(environ, true, name); ok {
			yarnEnv[key] = configSetting{source: k, value: v}
		}
	}
	config := configLayers{yarnEnv}
	for _, file := range []string{yarnUser, yarnGlobal} {
		if file == "" {
			continue
		}
		layer, err := readYarnrc(files, file)
		if err != nil {
			return nil, err
		}
		config = append(config, layer)
	}
	return config, nil
}

// NodeCATrust is the CA configuration npm and Yarn take from the caller's
// environment and user config, read from the same layers as their proxy.
type NodeCATrust struct {
	// Files are the CA files npm, Yarn Classic and Yarn Berry would load.
	Files []string
	// YarnVars are the Yarn CA variables to point at a bundle that holds
	// Files: one per CA setting the caller gave Yarn, under the caller's
	// variable name when it came from the environment. A setting npm also
	// reads is left to npm_config_cafile.
	YarnVars []string
	// NpmCAFile reports whether npm reads a cafile in Files, which replaces
	// Node's built-in roots for npm. A cafile in a project .npmrc in dir or
	// below outranks the user and global npmrc in that project, so it leaves
	// NpmCAFile false unless npm's cafile comes from the environment.
	NpmCAFile bool
}

// ReadNodeCATrust returns the CA files named by npm's cafile, Yarn Classic's
// cafile and Yarn Berry's httpsCaFilePath and caFilePath, and the Yarn
// variables that override them. dir is the project directory. A source that
// can't be read is reported in the joined error and the rest are still read.
// Each Yarn rejects the others' CA variables, so a Yarn setting from a file is
// repointed only when dir pins the Yarn that reads it, and with the version
// unknown the joined error says how to pin it.
func ReadNodeCATrust(environ []string, dir string) (NodeCATrust, error) {
	var trust NodeCATrust
	var errs []error
	home := homeDir(environ)
	files := newConfigFiles(dir)
	addFile := func(path string) {
		if !slices.Contains(trust.Files, path) {
			trust.Files = append(trust.Files, path)
		}
	}

	npm, err := readNpmConfig(environ, dir)
	if err != nil {
		errs = append(errs, err)
		// npm_config_* values still count when an npmrc can't be read.
		npm = configLayers{npmEnvLayer(environ)}
	}
	if s, ok := npm.value("cafile"); ok {
		addFile(npmPath(s.value, home, dir))
		_, fromEnv := npmEnvLayer(environ)["cafile"]
		trust.NpmCAFile = fromEnv
		if !fromEnv {
			project, err := npmProjectSetsCAFile(dir)
			errs = append(errs, err)
			trust.NpmCAFile = !project && err == nil
		}
	}

	classic, err := readYarnClassicOwnConfig(environ, files, home, npmDefaultPrefix(environ))
	errs = append(errs, err)
	if s, ok := classic.value("cafile"); ok {
		addFile(npmPath(s.value, home, dir))
		v, err := classicCAVar(environ, dir, s)
		errs = append(errs, err)
		if v != "" {
			trust.YarnVars = append(trust.YarnVars, v)
		}
	}

	paths, vars, err := berryCAFiles(environ, files, home, dir)
	errs = append(errs, err)
	for _, p := range paths {
		addFile(p)
	}
	trust.YarnVars = append(trust.YarnVars, vars...)
	return trust, errors.Join(errs...)
}

// npmProjectSetsCAFile reports whether an .npmrc in dir or below sets cafile.
// npm reads the .npmrc of the project it runs in, the nearest directory with a
// package.json, ahead of the user and global npmrc, and a monorepo can keep
// one per package. node_modules and hidden directories are skipped, and so is
// anything below dir that glab isn't permitted to read, since npm runs as the
// same user. dir may be a symlink, such as a $PWD that reached the project
// through one.
func npmProjectSetsCAFile(dir string) (bool, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false, err
	}
	found := false
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root || !errors.Is(err, fs.ErrPermission) {
				return err
			}
			dbg.Debugf("dependency firewall: skipping %s, which npm can't read either: %v", path, err)
			return filepath.SkipDir
		}
		if d.IsDir() {
			if path != root && (d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != ".npmrc" {
			return nil
		}
		data, ok, err := readConfigFile(path)
		if errors.Is(err, fs.ErrPermission) {
			dbg.Debugf("dependency firewall: skipping %s, which npm can't read either: %v", path, err)
			return nil
		}
		if err != nil || !ok {
			return err
		}
		if _, found = parseIni(data)["cafile"]; found {
			return filepath.SkipAll
		}
		return nil
	})
	return found, err
}

// classicCAVar returns the variable to point Yarn Classic's cafile at the
// bundle with: the caller's YARN_CAFILE, or YARN_CAFILE when dir pins Yarn 1.
// Yarn 2 and later reject YARN_CAFILE, so with the version unknown it returns
// "" and an error that says how to pin it.
func classicCAVar(environ []string, dir string, cafile configSetting) (string, error) {
	if k, _, ok := firstSetEnv(environ, true, "YARN_CAFILE"); ok {
		return k, nil
	}
	major, yarnPath, err := yarnVersion(dir)
	switch {
	case err != nil:
		return "", err
	case major == 1:
		return "YARN_CAFILE", nil
	case major == 0 && yarnPath == "":
		return "", fmt.Errorf("%s: glab can't tell whether the job runs Yarn Classic, which reads this cafile, so YARN_CAFILE isn't pointed at the job's CA bundle; pin yarn@1 in the packageManager field of package.json, or set YARN_CAFILE", cafile.source)
	}
	return "", nil
}

// berryCAFiles returns the files Yarn Berry's httpsCaFilePath and caFilePath
// name, and the variables to repoint: the caller's, which wins, or the
// canonical name for a setting in ~/.yarnrc.yml that the yarn in dir reads
// (see yarnMajor). Yarn 4 reads only httpsCaFilePath and Yarn 2 and 3 only
// caFilePath, ignoring the other in the file but rejecting it in a variable,
// so a caller's variable also tells which of the two the yarn reads. With the
// version unknown and no caller variable, neither key is repointed, and the
// returned error says so. A relative path is relative to the working
// directory in a variable and to the home directory in the file. The
// .yarnrc.yml files from dir up are not read.
func berryCAFiles(environ []string, files configFiles, home, dir string) ([]string, []string, error) {
	var rc struct {
		HTTPSCAFilePath *string `yaml:"httpsCaFilePath"`
		CAFilePath      *string `yaml:"caFilePath"`
	}
	rcFile, rcErr := readHomeYarnrcYML(files, home, &rc)

	var major int
	var majorErr error
	if rc.HTTPSCAFilePath != nil || rc.CAFilePath != nil {
		major, majorErr = yarnMajor(dir)
	}
	_, _, httpsEnv := firstSetEnv(environ, true, "YARN_HTTPS_CA_FILE_PATH")
	_, _, legacyEnv := firstSetEnv(environ, true, "YARN_CA_FILE_PATH")
	unknown := major == 0 && !httpsEnv && !legacyEnv

	var paths, vars, unread []string
	errs := []error{rcErr, majorErr}
	for _, s := range []struct {
		key, env string
		rc       *string
		read     bool
	}{
		{"httpsCaFilePath", "YARN_HTTPS_CA_FILE_PATH", rc.HTTPSCAFilePath, major >= 4},
		{"caFilePath", "YARN_CA_FILE_PATH", rc.CAFilePath, major == 2 || major == 3},
	} {
		if k, v, ok := firstSetEnv(environ, true, s.env); ok {
			paths = append(paths, npmPath(v, "", dir))
			vars = append(vars, k)
			continue
		}
		if s.rc == nil {
			continue
		}
		value, err := shellEnvReplace(*s.rc, environ)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s in %s: %w", s.key, rcFile, err))
			continue
		}
		if value == "" {
			continue
		}
		paths = append(paths, npmPath(value, "", home))
		switch {
		case unknown:
			unread = append(unread, s.key)
		case s.read:
			vars = append(vars, s.env)
		}
	}
	if len(unread) > 0 {
		errs = append(errs, fmt.Errorf("%s (%s): glab can't tell which Yarn version the job runs, so no Yarn CA variable is pointed at the job's CA bundle; pin yarn in the packageManager field of package.json, or set YARN_HTTPS_CA_FILE_PATH (Yarn 4) or YARN_CA_FILE_PATH (Yarn 2 and 3)", rcFile, strings.Join(unread, " and ")))
	}
	return paths, vars, errors.Join(errs...)
}
