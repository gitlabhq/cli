package pm

import "gitlab.com/gitlab-org/cli/internal/dependencyfirewall/proxy"

type npmManager struct {
	name   string
	binary string
	// npm is set for npm and npx, whose npmrc files glab reads; it doesn't read pnpm's yet.
	npm bool
}

// NPM returns the npm package manager.
func NPM() PackageManager { return npmManager{name: "npm", binary: "npm", npm: true} }

// Npx returns npm run as npx, which is npm exec.
func Npx() PackageManager { return npmManager{name: "npm", binary: "npx", npm: true} }

// Pnpm returns the pnpm package manager. pnpm honors HTTPS_PROXY and
// NODE_EXTRA_CA_CERTS the same as npm.
func Pnpm() PackageManager { return npmManager{name: "pnpm", binary: "pnpm"} }

// Pnpx returns pnpm run as pnpx, which is pnpm dlx.
func Pnpx() PackageManager { return npmManager{name: "pnpm", binary: "pnpx"} }

func (m npmManager) Name() string   { return m.name }
func (m npmManager) Binary() string { return m.binary }

// npmNoProxySentinel overrides any inherited or .npmrc noproxy setting with a
// host under the RFC 6761 reserved .invalid TLD, so it can never match a real
// registry. "localhost" was not safe: a local registry such as Verdaccio on
// http://localhost:4873/ would bypass the inspection proxy.
const npmNoProxySentinel = "glab-dependency-firewall.invalid"

func (m npmManager) Environment(proxyURL string) []string {
	// npm resolves each config key independently, with npm_config_* env vars
	// ranking above every .npmrc file. Pinning only https-proxy leaves the
	// rest of the routing family open: an inherited npm_config_noproxy or a
	// repo-committed ".npmrc" "noproxy=" line would route fetches straight
	// past the MITM proxy — no coordinates matched, no verdicts, a green job.
	// Pin the whole family from the env tier so every routing key resolves to
	// the inspection proxy.
	//
	// NPM_CONFIG_NOPROXY is deliberately non-empty: npm treats an empty env
	// value as unset and lets a project .npmrc win (verified against npm 10: an
	// empty value shows "overridden by project"), which would reopen the bypass.
	// The value is npmNoProxySentinel, see its doc.
	return []string{
		"HTTPS_PROXY=" + proxyURL,
		"NPM_CONFIG_PROXY=" + proxyURL,
		"NPM_CONFIG_HTTPS_PROXY=" + proxyURL,
		"NPM_CONFIG_NOPROXY=" + npmNoProxySentinel,
		"NPM_CONFIG_CA=",
	}
}

func (m npmManager) CATrustEnviron(caPath string) []string {
	return []string{
		"NODE_EXTRA_CA_CERTS=" + caPath,
		"npm_config_cafile=" + caPath,
		"NPM_CONFIG_CAFILE=" + caPath,
	}
}

func (m npmManager) ExistingBundleVars() []string {
	return []string{"NODE_EXTRA_CA_CERTS", "npm_config_cafile", "NPM_CONFIG_CAFILE"}
}

func (m npmManager) CleanupCAFiles(string) {}

func (m npmManager) Matcher() proxy.Matcher { return proxy.NPMMatcher{} }
