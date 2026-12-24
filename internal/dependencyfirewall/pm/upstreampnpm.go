package pm

import (
	"context"
	"slices"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// pnpmLatestMajor is the pnpm release line whose rules apply when the version
// that will run is unknown: the one npm and Corepack install by default.
const pnpmLatestMajor = 12

const pnpmVersionTimeout = 10 * time.Second

func (pnpmManager) proxyVariables() []string {
	return []string{"PNPM_CONFIG_HTTPS_PROXY", "PNPM_CONFIG_PROXY"}
}

func (pnpmManager) proxyConfigFiles() []string { return nil }

func (pnpmManager) proxyHelpNote() string {
	return "For pnpm 10, glab reads npm_config_https_proxy and npm_config_proxy instead. glab picks the pnpm version from the packageManager field in package.json, else from pnpm --version."
}

// resolveUpstreamProxy for pnpm. The sources and their order depend on the
// pnpm release line, so the rules follow the version that will run.
func (m pnpmManager) resolveUpstreamProxy(ctx context.Context, exec Executor, environ []string, dir string, args []string) (upstreamProxy, bool, error) {
	major, err := pnpmMajor(ctx, exec, environ, dir, args, m.binary == "pnpx")
	if err != nil {
		return upstreamProxy{}, false, err
	}
	upstream, ok := pnpmUpstreamProxy(environ, major)
	return upstream, ok, nil
}

// pnpmMajor returns the major version of the pnpm that a run in dir with args
// starts. It asks in each directory pnpm may switch to with -C, --dir or
// --prefix, and the oldest decides, as in Setup.
func pnpmMajor(ctx context.Context, exec Executor, environ []string, dir string, args []string, pnpx bool) (int, error) {
	dirs, sure := pnpmDirOptions(args, pnpx)
	oldest := 0
	for _, d := range pnpmVersionDirs(dir, dirs, sure) {
		if d == "" {
			d = dir
		}
		major, err := pnpmDirMajor(ctx, exec, environ, d)
		if err != nil {
			return 0, err
		}
		if oldest == 0 || major < oldest {
			oldest = major
		}
	}
	return oldest, nil
}

// pnpmDirMajor returns the major version of the pnpm that starts in dir. A
// packageManager pin wins, because pnpm and Corepack both switch to the pinned
// version by default. Otherwise the pnpm on PATH reports its version. When
// neither answers, the latest release line is assumed. The project files only
// pick which rules apply, never a proxy.
func pnpmDirMajor(ctx context.Context, exec Executor, environ []string, dir string) (int, error) {
	major, err := packageManagerMajor(dir, "pnpm")
	if err != nil || major != 0 {
		return major, err
	}
	if major, ok := pnpmVersionMajor(ctx, exec, environ, dir); ok {
		return major, nil
	}
	dbg.Debugf("dependency firewall: could not tell the pnpm version, reading its proxy settings as pnpm %d does", pnpmLatestMajor)
	return pnpmLatestMajor, nil
}

// pnpmVersionMajor runs pnpm --version for dir with downloads turned off, so
// neither a Corepack shim nor pnpm's own version switching fetches a pnpm
// release before the inspection proxy runs.
func pnpmVersionMajor(ctx context.Context, exec Executor, environ []string, dir string) (int, bool) {
	bin, ok := lookPathIn(environ, "pnpm")
	if !ok {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, pnpmVersionTimeout)
	defer cancel()
	env := append(slices.Clip(environ), "COREPACK_ENABLE_NETWORK=0", "npm_config_offline=true", "PNPM_CONFIG_OFFLINE=true")
	_, major, err := pnpmVersion(ctx, exec, env, bin, dir)
	if err != nil {
		dbg.Debugf("dependency firewall: %v", err)
		return 0, false
	}
	return major, true
}

// pnpmUpstreamProxy follows the proxy lookup of pnpm at the given major
// version (verified against pnpm 10.34, 11.28 and 12.16): https-proxy, then
// proxy, then the https_proxy environment variable. pnpm 10 reads them from
// npm_config_* variables, later versions from PNPM_CONFIG_* ones. noproxy and
// NO_PROXY both apply, as for npm.
func pnpmUpstreamProxy(environ []string, major int) (upstreamProxy, bool) {
	config := configLayers{pnpmEnvLayer(environ, major)}
	if major <= 10 {
		config = configLayers{npmEnvLayer(environ)}
	}
	var upstream upstreamProxy
	if s, ok := config.value("https-proxy"); ok {
		upstream = s.proxy()
	} else if s, ok := pnpmLegacyProxy(config); ok {
		upstream = s.proxy()
	} else if key, value, ok := pnpmProxyEnv(environ, major, "https_proxy", "HTTPS_PROXY"); ok {
		// An empty variable still hides the other spelling and means a
		// direct connection.
		upstream = upstreamProxy{Source: key, URL: value}
	} else {
		return upstreamProxy{}, false
	}
	noproxy, _ := config.value("noproxy")
	upstream.NoProxy = joinNoProxy(noproxy.value, envNoProxy(environ))
	return upstream, true
}

// pnpmLegacyProxy returns the proxy setting when it decides the route. false
// means a direct connection.
func pnpmLegacyProxy(config configLayers) (configSetting, bool) {
	s, ok := config.get("proxy")
	if !ok || s.value == "null" || s.value == "undefined" {
		return configSetting{}, false
	}
	if s.value == "false" {
		s.value = ""
	}
	return s, true
}

// pnpmProxyEnv returns the first of the two spellings of a proxy variable
// that is set, even to an empty value. pnpm 12 reads the uppercase one first.
func pnpmProxyEnv(environ []string, major int, lower, upper string) (string, string, bool) {
	names := []string{lower, upper}
	if major >= 12 {
		names = []string{upper, lower}
	}
	for _, name := range names {
		if value, ok := envValue(environ, name); ok {
			return name, value, true
		}
	}
	return "", "", false
}

// pnpmEnvLayer reads the proxy settings from pnpm_config_<key> or
// PNPM_CONFIG_<KEY>, the only spellings pnpm 11 and later accept. Empty
// values are ignored.
func pnpmEnvLayer(environ []string, major int) map[string]configSetting {
	layer := map[string]configSetting{}
	for key, setting := range map[string]string{"https_proxy": "https-proxy", "proxy": "proxy", "noproxy": "noproxy"} {
		names := []string{"pnpm_config_" + key, "PNPM_CONFIG_" + strings.ToUpper(key)}
		if major >= 12 {
			slices.Reverse(names)
		}
		if name, value, ok := firstSetEnv(environ, false, names...); ok {
			layer[setting] = configSetting{source: name, value: value}
		}
	}
	return layer
}
