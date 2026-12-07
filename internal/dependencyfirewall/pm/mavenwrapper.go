package pm

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/dbg"
)

func mavenWrapperProperties(dir string) string {
	return filepath.Join(dir, ".mvn", "wrapper", "maven-wrapper.properties")
}

// mavenWrapperUsesMavenConfig reports whether dir's wrapper starts Maven
// through MavenWrapperMain, which reads MAVEN_CONFIG instead of MAVEN_ARGS.
// Script-only wrappers exec the distribution's bin/mvn instead.
func mavenWrapperUsesMavenConfig(dir string) bool {
	name := "mvnw"
	if runtime.GOOS == "windows" {
		name = "mvnw.cmd"
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	return err == nil && bytes.Contains(raw, []byte("org.apache.maven.wrapper.MavenWrapperMain"))
}

var mavenWrapperVersion = regexp.MustCompile(`^apache-maven-(\d+)\.(\d+)`)

// mavenWrapperCheckVersion returns an error when the Maven the wrapper in dir
// pins is older than 3.9, whose launcher ignores the MAVEN_ARGS that carry the
// firewall's settings, so the run would bypass it. A pin it can't read or
// recognize passes, as Maven 3.9 or later may well be in use.
func mavenWrapperCheckVersion(dir string) error {
	url, err := wrapperDistributionURL(mavenWrapperProperties(dir))
	if err != nil {
		return nil //nolint:nilerr // the wrapper reports its own configuration errors
	}
	m := mavenWrapperVersion.FindStringSubmatch(wrapperDistributionName(url))
	if m == nil {
		return nil
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 3 || (major == 3 && minor < 9) {
		return fmt.Errorf("the Dependency Firewall needs Maven 3.9 or later, but the wrapper pins %s", strings.TrimSuffix(wrapperDistributionName(url), "-bin"))
	}
	return nil
}

// mavenWrapperHome returns the Maven home the mvnw script in dir runs: the
// distribution it downloaded under $MAVEN_USER_HOME/wrapper/dists, in the
// directory mavenWrapperDistDirs gives for the kind of wrapper in dir. It
// fails when the distribution isn't downloaded yet or isn't unique.
func mavenWrapperHome(environ []string, dir string) (string, error) {
	distURL, err := wrapperDistributionURL(mavenWrapperProperties(dir))
	if err != nil {
		return "", err
	}
	userHome := lookupEnv(environ, "MAVEN_USER_HOME")
	if userHome == "" {
		home := homeDir(environ)
		if home == "" {
			return "", errors.New("no home directory to find the wrapper's Maven distribution in")
		}
		userHome = filepath.Join(home, ".m2")
	}
	// Only the kind of wrapper in dir decides: another kind's download of the
	// same URL, left by an upgraded wrapper, isn't the one it runs.
	all := mavenWrapperDistDirs(distURL, lookupEnv(environ, "MVNW_REPOURL"))
	dirs := all[:1]
	switch {
	case mavenWrapperUsesMavenConfig(dir):
		dirs = mavenJarDistDirs(dir, all[2:])
	case runtime.GOOS == "windows":
		dirs = all[1:2]
	}
	var homes []string
	for _, d := range dirs {
		found, err := mavenHomesIn(filepath.Join(userHome, "wrapper", "dists", d.path), d.nested)
		if err != nil {
			return "", err
		}
		homes = append(homes, found...)
	}
	name := strings.TrimSuffix(wrapperDistributionName(distURL), "-bin")
	switch len(homes) {
	case 0:
		return "", fmt.Errorf("the wrapper's Maven distribution %s isn't downloaded yet", name)
	case 1:
		if err := mavenCheckInstall(homes[0]); err != nil {
			return "", fmt.Errorf("the wrapper's Maven distribution at %s: %w", homes[0], err)
		}
		return homes[0], nil
	default:
		return "", fmt.Errorf("more than one Maven distribution matches %s", name)
	}
}

// mavenDistDir is where a kind of Maven Wrapper keeps a distribution, relative
// to wrapper/dists: the Maven home itself, or, when nested, a directory that
// holds it.
type mavenDistDir struct {
	path   string
	nested bool
}

// mavenWrapperDistDirs returns where each kind of Maven Wrapper keeps the
// distribution at distURL, in this order, with repoURL the MVNW_REPOURL that
// redirects the download:
//   - The script-only mvnw (3.3 and later) keeps the Maven home in
//     <name>/<hash>, with name the file name without its extension and -bin,
//     and hash the URL's Java String.hashCode in hex. mvnw.cmd hashes the URL
//     with MD5 instead.
//   - Takari's maven-wrapper.jar (0.5) unpacks it into <file name>/<hash>, with
//     hash the base-32 MD5 of the URL. It ignores MVNW_REPOURL.
//   - maven-wrapper.jar (3.x) unpacks it into <file name>/<hash>, with hash the
//     URL's java.net.URI.hashCode in hex.
func mavenWrapperDistDirs(distURL, repoURL string) []mavenDistDir {
	scriptURL := distURL
	if repoURL != "" {
		const pattern = "/org/apache/maven/"
		_, rest, found := strings.Cut(distURL, pattern)
		if !found {
			rest = distURL
		}
		scriptURL = repoURL + pattern + rest
	}
	scriptName := strings.TrimSuffix(wrapperDistributionName(scriptURL), "-bin")
	windowsSum := md5.Sum([]byte(scriptURL))
	takariSum := md5.Sum([]byte(distURL))
	dirs := []mavenDistDir{
		{path: filepath.Join(scriptName, strconv.FormatUint(uint64(javaStringHash(scriptURL)), 16))},
		{path: filepath.Join(scriptName, hex.EncodeToString(windowsSum[:]))},
		{path: filepath.Join(wrapperDistributionName(distURL), new(big.Int).SetBytes(takariSum[:]).Text(32)), nested: true},
	}
	if jarURL, err := url.Parse(mavenJarDistURL(distURL, repoURL)); err == nil {
		hash := strconv.FormatUint(uint64(javaURIHashCode(jarURL)), 16)
		dirs = append(dirs, mavenDistDir{path: filepath.Join(wrapperDistributionName(jarURL.Path), hash), nested: true})
	}
	return dirs
}

// mavenJarDistDirs narrows jarDirs, the directories of Takari's
// maven-wrapper.jar and of maven-wrapper.jar 3.x, to the one the project's
// maven-wrapper.jar computes. Both stay when the jar isn't there to tell, as
// before mvnw first downloads it.
func mavenJarDistDirs(dir string, jarDirs []mavenDistDir) []mavenDistDir {
	jarPath := filepath.Join(dir, ".mvn", "wrapper", "maven-wrapper.jar")
	jar, err := zip.OpenReader(jarPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			dbg.Debugf("dependency firewall: could not read %s: %v", jarPath, err)
		}
		return jarDirs
	}
	defer jar.Close()
	for _, f := range jar.File {
		switch {
		case strings.HasPrefix(f.Name, "META-INF/maven/io.takari/"):
			return jarDirs[:1]
		case strings.HasPrefix(f.Name, "META-INF/maven/org.apache.maven.wrapper/"):
			return jarDirs[1:]
		}
	}
	return jarDirs
}

// mavenJarDistURL returns the URL maven-wrapper.jar downloads the distribution
// at distURL from. With repoURL set, it is repoURL without a trailing slash,
// followed by the distribution's path from org/apache/maven on.
func mavenJarDistURL(distURL, repoURL string) string {
	if repoURL == "" {
		return distURL
	}
	u, err := url.Parse(distURL)
	if err != nil {
		return distURL
	}
	p := u.Path
	if i := strings.Index(p, "org/apache/maven"); i > 1 {
		p = "/" + p[i:]
	}
	return strings.TrimSuffix(repoURL, "/") + p
}

// javaStringHash is Java's String.hashCode for an ASCII string.
func javaStringHash(s string) uint32 {
	var h uint32
	for i := range len(s) {
		h = 31*h + uint32(s[i])
	}
	return h
}

// javaURIHashCode is java.net.URI.hashCode for u, a URL with a host.
func javaURIHashCode(u *url.URL) uint32 {
	h := javaHashIgnoringCase(0, u.Scheme)
	if u.Fragment != "" {
		h = javaURIHash(h, u.EscapedFragment())
	}
	h = javaURIHash(h, u.EscapedPath())
	if u.RawQuery != "" || u.ForceQuery {
		h = javaURIHash(h, u.RawQuery)
	}
	if u.User != nil {
		h = javaURIHash(h, u.User.String())
	}
	host := u.Hostname()
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	h = javaHashIgnoringCase(h, host)
	port := -1
	if p, err := strconv.Atoi(u.Port()); err == nil {
		port = p
	}
	return h + 1949*uint32(port)
}

// javaURIHash adds the URI component s to h as java.net.URI does, which reads
// the hex digits of an escape in either case.
func javaURIHash(h uint32, s string) uint32 {
	var sh uint32
	for i := 0; i < len(s); i++ {
		sh = 31*sh + uint32(s[i])
		if s[i] == '%' && i+2 < len(s) {
			for _, c := range []byte(strings.ToUpper(s[i+1 : i+3])) {
				sh = 31*sh + uint32(c)
			}
			i += 2
		}
	}
	return 127*h + sh
}

// javaHashIgnoringCase adds s to h as java.net.URI does for its scheme and
// host, ignoring ASCII case.
func javaHashIgnoringCase(h uint32, s string) uint32 {
	for i := range len(s) {
		c := s[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		h = 31*h + uint32(c)
	}
	return h
}

// mavenHomesIn returns dir, or with nested set each directory in it, when it
// holds bin/m2.conf.
func mavenHomesIn(dir string, nested bool) ([]string, error) {
	candidates := []string{dir}
	if nested {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		candidates = nil
		for _, e := range entries {
			candidates = append(candidates, filepath.Join(dir, e.Name()))
		}
	}
	var homes []string
	for _, c := range candidates {
		if _, err := os.Stat(filepath.Join(c, "bin", "m2.conf")); err == nil {
			homes = append(homes, c)
		}
	}
	return homes, nil
}
