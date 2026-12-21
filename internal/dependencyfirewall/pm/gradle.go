package pm

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/proxy"
)

// gradleManager runs gradle through the proxy. Unlike Maven's resolver, the
// Gradle daemon honors the -Dhttp(s).proxyHost/proxyPort JVM system
// properties, so routing is delivered via GRADLE_OPTS and the gradle command
// line, and the MITM truststore via GRADLE_OPTS; the user's build files and
// ~/.gradle are left untouched.
type gradleManager struct {
	proxyURL string
	// wrapper reads the installation's gradle.properties from the
	// distribution the project's wrapper pins.
	wrapper bool
}

// Gradle returns a fresh gradle package manager.
func Gradle() PackageManager { return &gradleManager{} }

func (m *gradleManager) Name() string   { return "gradle" }
func (m *gradleManager) Binary() string { return "gradle" }

// gradlewManager is gradleManager running the gradlew script in the working
// directory, never one on PATH.
type gradlewManager struct{ *gradleManager }

// Gradlew returns the package manager for the Gradle Wrapper.
func Gradlew() PackageManager { return gradlewManager{&gradleManager{wrapper: true}} }

func (gradlewManager) Name() string   { return "gradlew" }
func (gradlewManager) Binary() string { return "gradlew" }

func (gradlewManager) ResolveBinary(dir string) (string, error) {
	return resolveWrapperScript(dir, "gradlew", "gradlew.bat")
}

func (m *gradleManager) Environment(proxyURL string) []string {
	m.proxyURL = proxyURL
	return nil
}

// gradlePinnedProps are the system properties pinnedArgs sets on the gradle
// command line.
var gradlePinnedProps = []string{"http.proxyHost", "http.proxyPort", "https.proxyHost", "https.proxyPort", "http.nonProxyHosts"}

// pinnedArgs pins the proxy properties with -D, because Gradle applies
// systemProp.* from gradle.properties over GRADLE_OPTS and only the command
// line outranks it. An empty http.nonProxyHosts, which the JVM also applies
// to https, sends every host through the proxy, loopback included.
func (m *gradleManager) pinnedArgs(proxyURL string) []string {
	args := gradleProxyArgs(proxyURL)
	if args == nil {
		return nil
	}
	return append(args, "-Dhttp.nonProxyHosts=")
}

// GradleInitDir returns the init.d directory of the Gradle user home that a
// gradle run from dir with environ uses. Gradle runs every init script there
// in each build.
func GradleInitDir(environ []string, dir string) string {
	return filepath.Join(gradleUserHome(environ, dir, nil, nil), "init.d")
}

// GradleJobInitScript returns a Gradle init script that sets the properties
// pinnedArgs sets, for a job whose gradle command lines glab can't change.
// Gradle runs init scripts after it applies systemProp.* from gradle.properties
// and -D from the command line, so the script outranks both. It applies only
// while the environment variable key is value. It returns false if proxyURL
// has no host and port.
func GradleJobInitScript(proxyURL, key, value string) ([]byte, bool) {
	args := new(gradleManager).pinnedArgs(proxyURL)
	if args == nil {
		return nil, false
	}
	var b strings.Builder
	b.WriteString("// Written by glab dependency-firewall job-proxy start. job-proxy stop removes it.\n")
	fmt.Fprintf(&b, "if (System.getenv(%s) == %s) {\n", groovyString(key), groovyString(value))
	for _, a := range args {
		k, v, _ := strings.Cut(strings.TrimPrefix(a, "-D"), "=")
		fmt.Fprintf(&b, "    System.setProperty(%s, %s)\n", groovyString(k), groovyString(v))
	}
	b.WriteString("}\n")
	return []byte(b.String()), true
}

var groovyEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`)

// groovyString quotes s as a Groovy single-quoted string, which does not
// interpolate.
func groovyString(s string) string {
	return "'" + groovyEscaper.Replace(s) + "'"
}

// rewriteArgs takes out the caller's -D for the properties pinnedArgs sets;
// resolveUpstreamProxy makes them the inspection proxy's upstream.
func (m *gradleManager) rewriteArgs(args []string, _, _ string) []string {
	var out []string
	next := 0
	for _, p := range gradleSystemProps(args) {
		if slices.Contains(gradlePinnedProps, p.key) {
			out = append(out, args[next:p.start]...)
			next = p.end
		}
	}
	return append(out, args[next:]...)
}

// gradleSystemProp is a system property the gradle command line sets, with
// args[start:end] the arguments that set it.
type gradleSystemProp struct {
	key, value string
	start, end int
}

// gradleSystemProps returns the system properties args sets with -Dk=v,
// -D k=v, --system-prop k=v or --system-prop=k=v, in order.
func gradleSystemProps(args []string) []gradleSystemProp {
	var props []gradleSystemProp
	for i := 0; i < len(args); i++ {
		start := i
		var kv string
		switch a := args[i]; {
		case (a == "-D" || a == "--system-prop") && i+1 < len(args):
			i++
			kv = args[i]
		case strings.HasPrefix(a, "--system-prop="):
			kv = strings.TrimPrefix(a, "--system-prop=")
		case strings.HasPrefix(a, "-D") && len(a) > 2:
			kv = a[2:]
		default:
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		props = append(props, gradleSystemProp{key: k, value: v, start: start, end: i + 1})
	}
	return props
}

// gradleProxyArgs returns the -D arguments that route gradle through
// proxyURL, or nil if proxyURL has no host and port.
func gradleProxyArgs(proxyURL string) []string {
	u, err := url.Parse(proxyURL)
	if err != nil || u.Hostname() == "" || u.Port() == "" {
		if err != nil {
			dbg.Debugf("dependency firewall: failed to parse proxy URL %q for gradle: %v", proxyURL, err)
		} else {
			dbg.Debugf("dependency firewall: no usable proxy host/port for gradle (%q); not routing gradle through the proxy", proxyURL)
		}
		return nil
	}
	return []string{
		"-Dhttp.proxyHost=" + u.Hostname(),
		"-Dhttp.proxyPort=" + u.Port(),
		"-Dhttps.proxyHost=" + u.Hostname(),
		"-Dhttps.proxyPort=" + u.Port(),
	}
}

func (m *gradleManager) CATrustEnviron(caPath string) []string {
	// Proxy routing is a hard requirement: the truststore only makes gradle
	// trust the proxy CA, it does not route traffic. If routing cannot be
	// established, adding the truststore alone would make gradle trust the
	// proxy while connecting directly to the real repository — a silent
	// firewall bypass (fail-open). So resolve the proxy first and bail out
	// entirely if it fails, rather than emitting truststore-only GRADLE_OPTS.
	args := gradleProxyArgs(m.proxyURL)
	if args == nil {
		return nil
	}

	if raw, err := os.ReadFile(caPath); err != nil {
		dbg.Debugf("dependency firewall: failed to read CA bundle %s for gradle truststore: %v", caPath, err)
	} else if cas := parseCertsPEM(raw); len(cas) == 0 {
		dbg.Debugf("dependency firewall: CA bundle %s has no parsable certificates; gradle will not trust the proxy", caPath)
	} else {
		// Write the truststore next to the CA bundle so Run, which already
		// removes caPath and its ".p12" sibling, cleans it up too.
		tsPath := caPath + ".p12"
		if password, tsErr := writeJVMTrustStoreAt(tsPath, cas...); tsErr != nil {
			dbg.Debugf("dependency firewall: failed to write gradle truststore %s: %v", tsPath, tsErr)
		} else {
			args = append(args, jvmTrustArgs(tsPath, password)...)
		}
	}

	opts := strings.Join(args, " ")
	if existing := os.Getenv("GRADLE_OPTS"); existing != "" {
		opts = existing + " " + opts
	}
	return []string{"GRADLE_OPTS=" + opts}
}

// ExistingBundleVars is empty: Gradle trusts the proxy through a generated JVM
// truststore (GRADLE_OPTS), not a user-provided CA-bundle environment
// variable, so there is nothing for the engine to prepend.
func (m *gradleManager) ExistingBundleVars() []string { return nil }

// CleanupCAFiles removes the PKCS#12 truststore this manager writes next to
// the CA bundle in CATrustEnviron.
func (m *gradleManager) CleanupCAFiles(caPath string) {
	_ = os.Remove(caPath + ".p12")
}

// upstreamTrustAnchors returns the certificates in the truststore gradle's
// JVM would load. glab replaces that truststore for the child, so the user's
// anchors move to the registry side. The error also reports a truststore
// option in _JAVA_OPTIONS or on the gradle command line, which gradle applies
// over GRADLE_OPTS, so it replaces glab's in the child.
func (m *gradleManager) upstreamTrustAnchors(env []string, dir string, args []string) ([]*x509.Certificate, error) {
	certs, err := jvmTrustAnchors(env, dir, gradleTrustProps(env))
	return certs, errors.Join(err,
		jvmTrustStoreOverride(env, "gradle", "GRADLE_OPTS", "_JAVA_OPTIONS"),
		argTrustStoreOverride(gradleArgProperties(args), "-D%s in the gradle arguments replaces glab's truststore, so gradle cannot trust the dependency firewall proxy; set it in GRADLE_OPTS instead"))
}

func gradleTrustProps(env []string) map[string]string {
	return jvmTrustProps(nil, gradleJVMOptions(env)...)
}

// gradleJVMOptions returns the variables whose options the gradle client JVM
// starts with, in the order it applies them. The JVM reads JAVA_TOOL_OPTIONS
// first, the java launcher puts JDK_JAVA_OPTIONS before the command line, the
// gradle launcher passes JAVA_OPTS before GRADLE_OPTS, and _JAVA_OPTIONS
// comes last.
func gradleJVMOptions(env []string) []string {
	return []string{
		lookupEnv(env, "JAVA_TOOL_OPTIONS"), lookupEnv(env, "JDK_JAVA_OPTIONS"), lookupEnv(env, "JAVA_OPTS"),
		lookupEnv(env, "GRADLE_OPTS"), lookupEnv(env, "_JAVA_OPTIONS"),
	}
}

// gradleArgProperties returns the system properties the gradle command line
// sets, the later winning.
func gradleArgProperties(args []string) map[string]string {
	props := map[string]string{}
	for _, p := range gradleSystemProps(args) {
		props[p.key] = p.value
	}
	return props
}

func (m *gradleManager) Matcher() proxy.Matcher { return proxy.MavenMatcher{} }
