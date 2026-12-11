package pm

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

// mavenUpstreamProxyFor follows Maven 3.9's proxy selection (verified against
// Maven 3.9.16 and maven-resolver 1.9.27). Maven reads the <proxy> entries of
// the user settings file, then those of the global settings file whose id the
// user file does not use, and drops the inactive ones. For an https
// repository it takes the first https proxy whose nonProxyHosts do not match
// the host, else the first such http proxy. Other protocols and HTTPS_PROXY
// are ignored, and Maven always reaches the proxy itself over plain HTTP.
// It doesn't read .mvn/maven.config, or a settings file inside the project.
//
// With wrapper set, the global settings come from the Maven distribution the
// project's wrapper pins, not the mvn on PATH.
func mavenUpstreamProxyFor(environ []string, dir string, args []string, wrapper bool) (upstreamProxy, bool, error) {
	// The launcher puts its environment arguments ahead of the command line,
	// and Maven takes the first -s or -gs.
	cli := mavenLauncherArgs(environ, dir, args, wrapper)
	props := mavenProperties(environ, cli)

	// Setup's lookup without .mvn/maven.config: a project must not choose the
	// file that supplies proxy credentials.
	base := mavenBaseDir(environ, dir, args)
	userFile, _ := mavenUserSettingsFrom(environ, dir, args, base, nil, wrapper)
	globalFile, globalSet := mavenOption(cli, "-gs", "--global-settings", false)
	if globalSet {
		globalFile = expandMavenExpressions(globalFile, environ, dir, base, props, wrapper)
	} else {
		globalFile = mavenGlobalSettingsFor(environ, dir, props, wrapper)
	}

	files := newConfigFiles(dir)
	var proxies []mavenProxy
	ids := map[string]struct{}{}
	for _, path := range []string{userFile, globalFile} {
		if path == "" {
			continue
		}
		fileProxies, err := readMavenSettings(files, path, environ, props)
		if err != nil {
			return upstreamProxy{}, false, err
		}
		var added []string
		for _, p := range fileProxies {
			if _, dup := ids[p.ID]; !dup {
				proxies = append(proxies, p)
				added = append(added, p.ID)
			}
		}
		for _, id := range added {
			ids[id] = struct{}{}
		}
	}

	var https, http []upstreamProxy
	for _, p := range proxies {
		if !p.active() {
			continue
		}
		protocol := strings.ToLower(p.Protocol)
		if protocol != "https" && protocol != "http" {
			continue
		}
		upstream, err := p.upstream()
		if err != nil {
			return upstreamProxy{}, false, fmt.Errorf("%s: %w", p.source, err)
		}
		if protocol == "https" {
			https = append(https, upstream)
		} else {
			http = append(http, upstream)
		}
	}
	candidates := slices.Concat(https, http)
	if len(candidates) == 0 {
		return upstreamProxy{}, false, nil
	}
	first := candidates[0]
	first.Fallbacks = candidates[1:]
	if len(first.Fallbacks) == 0 {
		first.Fallbacks = nil
	}
	return first, true, nil
}

// mavenProxy is a <proxy> entry of a Maven settings file, its values trimmed
// and interpolated as Maven does.
type mavenProxy struct {
	ID            string  `xml:"id"`
	Active        *string `xml:"active"`
	Protocol      string  `xml:"protocol"`
	Username      string  `xml:"username"`
	Password      string  `xml:"password"`
	Host          string  `xml:"host"`
	Port          *string `xml:"port"`
	NonProxyHosts string  `xml:"nonProxyHosts"`

	source string
}

// mavenEncryptedRe matches a value Maven passes to its settings decrypter,
// the pattern plexus-cipher 2.0 uses to recognise "{...}".
var mavenEncryptedRe = regexp.MustCompile(`\{.*?[^\\]\}`)

// active reads <active> as Maven 3.9's SettingsXpp3Reader does: a missing or
// empty value, once trimmed, takes the default, true, and any other value is
// true only when it is "true" in any case.
func (p mavenProxy) active() bool {
	return p.Active == nil || *p.Active == "" || strings.EqualFold(*p.Active, "true")
}

func (p mavenProxy) upstream() (upstreamProxy, error) {
	port := "8080"
	if p.Port != nil {
		if _, err := strconv.ParseUint(*p.Port, 10, 16); err != nil {
			return upstreamProxy{}, errors.New("the proxy port is not a number")
		}
		port = *p.Port
	}
	if p.Host == "" {
		return upstreamProxy{}, errors.New("the proxy has no host")
	}
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(p.Host, port)}
	if p.Username != "" || p.Password != "" {
		if mavenEncryptedRe.MatchString(p.Password) {
			return upstreamProxy{}, errors.New("the proxy password is encrypted, which glab does not support. Use the plain-text password, for example from an environment variable with ${env.NAME}")
		}
		u.User = url.UserPassword(p.Username, p.Password)
	}
	return upstreamProxy{Source: p.source, URL: u.String(), NonProxyHosts: p.nonProxyHosts()}, nil
}

// nonProxyHosts returns the host patterns in the proxy's "|"-separated
// nonProxyHosts, or nil when it lists none.
func (p mavenProxy) nonProxyHosts() []string {
	var hosts []string
	for h := range strings.SplitSeq(p.NonProxyHosts, "|") {
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// readMavenSettings returns the <proxy> entries of the settings file at path,
// or none when it is missing or inside the project. Whether a missing -s stops
// the run is Setup's decision, and mvn itself stops on a missing -gs.
func readMavenSettings(files configFiles, path string, environ []string, props map[string]string) ([]mavenProxy, error) {
	data, ok, err := files.read(path)
	if !ok {
		return nil, err
	}
	return mavenProxiesIn(path, data, environ, props)
}

func mavenProxiesIn(path string, data []byte, environ []string, props map[string]string) ([]mavenProxy, error) {
	var settings struct {
		Proxies []struct {
			Proxy []mavenProxy `xml:"proxy"`
		} `xml:"proxies"`
	}
	dec, err := newMavenXMLDecoder(data)
	if err == nil {
		err = dec.Decode(&settings)
	}
	if err != nil {
		return nil, parseError(path, err)
	}
	if len(settings.Proxies) > 1 {
		return nil, fmt.Errorf("failed to parse %s: duplicate <proxies> element", path)
	}
	if len(settings.Proxies) == 0 {
		return nil, nil
	}
	proxies := settings.Proxies[0].Proxy
	for i := range proxies {
		p := &proxies[i]
		// Maven reads a numeric or boolean value before it interpolates the
		// file, so only the string values expand ${...}.
		expand := func(s string) string { return mavenInterpolate(strings.TrimSpace(s), environ, props) }
		p.ID = strings.TrimSpace(p.ID)
		if p.ID == "" {
			p.ID = "default"
		}
		if p.Active != nil {
			*p.Active = strings.TrimSpace(*p.Active)
		}
		if p.Port != nil {
			*p.Port = strings.TrimSpace(*p.Port)
		}
		p.Protocol = expand(p.Protocol)
		if p.Protocol == "" {
			p.Protocol = "http"
		}
		p.Username = expand(p.Username)
		p.Password = expand(p.Password)
		p.Host = expand(p.Host)
		p.NonProxyHosts = expand(p.NonProxyHosts)
		p.source = fileSource(path, "proxy "+p.ID)
	}
	return proxies, nil
}

var mavenExprRe = regexp.MustCompile(`\$\{([^}]+)\}`)

// mavenInterpolate expands ${env.NAME}, ${user.home} and the -D properties in
// a settings value. Maven leaves an expression it cannot resolve as it is.
func mavenInterpolate(s string, environ []string, props map[string]string) string {
	return mavenExprRe.ReplaceAllStringFunc(s, func(expr string) string {
		name := expr[2 : len(expr)-1]
		if env, ok := strings.CutPrefix(name, "env."); ok {
			if v, ok := envValue(environ, env); ok {
				return v
			}
			return expr
		}
		if name == "user.home" {
			return javaUserHome(environ, props)
		}
		if v, ok := props[name]; ok {
			return v
		}
		return expr
	})
}

// jvmJoin joins names to dir as java.io.File does, without cleaning, so that
// configFiles.read applies a ".." after a symlink in dir as the OS does.
func jvmJoin(dir string, names ...string) string {
	return strings.TrimRight(dir, string(filepath.Separator)) + string(filepath.Separator) + filepath.Join(names...)
}

// mavenGlobalSettingsFor returns conf/settings.xml of the Maven installation
// that runs: -Dmaven.conf, else the distribution the wrapper in dir pins when
// wrapper is set, else the installation holding the mvn found on PATH. The
// mvn launcher derives its home from its own location and ignores MAVEN_HOME.
func mavenGlobalSettingsFor(environ []string, dir string, props map[string]string, wrapper bool) string {
	if conf, ok := props["maven.conf"]; ok {
		return jvmJoin(conf, "settings.xml")
	}
	if wrapper {
		home, err := mavenWrapperHome(environ, dir)
		if err != nil {
			dbg.Debugf("dependency firewall: not reading the maven global settings, as the wrapper's Maven distribution is unknown: %v", err)
			return ""
		}
		return filepath.Join(home, "conf", "settings.xml")
	}
	bin, ok := lookPathIn(environ, "mvn")
	if !ok {
		dbg.Debugf("dependency firewall: not reading the maven global settings, as no mvn is on PATH")
		return ""
	}
	home, _, err := mavenHome(bin)
	if err != nil {
		dbg.Debugf("dependency firewall: not reading the maven global settings, as the installation of %s is unknown: %v", bin, err)
		return ""
	}
	return filepath.Join(home, "conf", "settings.xml")
}
