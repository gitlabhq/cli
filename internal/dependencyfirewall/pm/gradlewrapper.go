package pm

import (
	"crypto/md5"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
)

// gradleWrapperInstall returns the Gradle installation the gradlew script in
// dir runs: the directory holding bin under userHome/wrapper/dists/<name>/<hash>,
// with the hash the wrapper derives from the distribution URL. It fails when
// the distribution isn't downloaded yet or isn't unique. The distribution name
// comes from the project, so it names a directory and is never a pattern.
func gradleWrapperInstall(userHome, dir string) (string, error) {
	distURL, err := wrapperDistributionURL(filepath.Join(dir, "gradle", "wrapper", "gradle-wrapper.properties"))
	if err != nil {
		return "", err
	}
	name := wrapperDistributionName(distURL)
	hash, err := gradleDistributionHash(distURL)
	if err != nil {
		return "", err
	}
	distDir := filepath.Join(userHome, "wrapper", "dists", name, hash)
	entries, err := os.ReadDir(distDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	var installs []string
	for _, e := range entries {
		install := filepath.Join(distDir, e.Name())
		if info, err := os.Stat(filepath.Join(install, "bin")); err == nil && info.IsDir() {
			installs = append(installs, install)
		}
	}
	switch len(installs) {
	case 0:
		return "", fmt.Errorf("the wrapper's Gradle distribution %s isn't downloaded yet", name)
	case 1:
		return installs[0], nil
	default:
		return "", fmt.Errorf("more than one Gradle distribution matches %s", name)
	}
}

// gradleDistributionHash returns the directory name the Gradle Wrapper gives
// the distribution at rawURL: the base-36 MD5 of the URL without its user info
// (PathAssembler.getHash in Gradle).
func gradleDistributionHash(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.User = nil
	sum := md5.Sum([]byte(u.String()))
	return new(big.Int).SetBytes(sum[:]).Text(36), nil
}
