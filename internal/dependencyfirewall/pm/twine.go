package pm

import "gitlab.com/gitlab-org/cli/internal/dependencyfirewall/proxy"

// twineManager runs twine (an upload tool) through the proxy. twine reads
// TWINE_CERT, and requests REQUESTS_CA_BUNDLE, for CA trust and HTTPS_PROXY for
// routing; its repository URL and credentials are left to the user's
// environment.
type twineManager struct{}

// Twine returns the twine package manager.
func Twine() PackageManager { return twineManager{} }

func (twineManager) Name() string   { return "twine" }
func (twineManager) Binary() string { return "twine" }

// Environment returns nil: twine (via requests) routes through the universal
// HTTPS_PROXY the engine already sets in proxyEnviron, so there is no
// twine-specific routing variable to add.
func (twineManager) Environment(string) []string { return nil }

// CATrustEnviron sets REQUESTS_CA_BUNDLE as well as TWINE_CERT. twine passes
// TWINE_CERT to its requests session, and requests applies REQUESTS_CA_BUNDLE,
// or CURL_CA_BUNDLE when that is unset, to each request over the session's
// bundle. With TWINE_CERT alone, a user's REQUESTS_CA_BUNDLE or CURL_CA_BUNDLE
// would leave twine rejecting the proxy's certificate.
func (twineManager) CATrustEnviron(caPath string) []string {
	return []string{"TWINE_CERT=" + caPath, "REQUESTS_CA_BUNDLE=" + caPath}
}

// ExistingBundleVars lists the variables CATrustEnviron sets, so a user's CA in
// either is merged into the bundle both point at.
func (twineManager) ExistingBundleVars() []string {
	return []string{"TWINE_CERT", "REQUESTS_CA_BUNDLE"}
}

func (twineManager) CleanupCAFiles(string) {}

func (twineManager) Matcher() proxy.Matcher { return proxy.PyPIMatcher{} }
