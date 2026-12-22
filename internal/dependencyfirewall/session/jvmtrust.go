package session

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/pm"
)

// JVMTrustEnv returns the environment that routes Maven and Gradle through the
// proxy and makes their JVMs trust its CA, writing the settings.xml and PKCS#12
// trust stores they need into stateDir, and Gradle's init script into the
// Gradle user home. JVMs ignore the system trust store and (for Maven) the
// HTTP(S)_PROXY variables that cover the other managers, so they need a
// generated settings.xml and JVM trust store instead.
//
// Maven and Gradle each write their trust store to "<ca>.p12", so each is given
// a distinct CA copy under stateDir to avoid clobbering the other's store (the
// generated store passwords differ). Each trust store also folds in the system
// roots, so public dependencies the proxy does not intercept still validate.
//
// Maven's settings point at the maven group's listener in groupURLs when the
// daemon started one, and at proxyURL otherwise.
//
// It returns whatever environment it could build together with an error
// naming each ecosystem it could not cover, so the caller can report a
// partial setup rather than leave mvn or gradle silently bypassing the proxy.
func JVMTrustEnv(stateDir, proxyURL string, groupURLs map[string]string, proxyCAPath string, warnf func(string, ...any)) ([]string, error) {
	caPEM, err := os.ReadFile(proxyCAPath)
	if err != nil {
		return nil, err
	}
	var env []string
	var errs []error

	// Maven: MAVEN_ARGS carries a -gs settings file with the proxy entries,
	// MAVEN_OPTS carries the trust store.
	mavenCA := filepath.Join(stateDir, "maven-ca.pem")
	if err := writeShared(mavenCA, caPEM, 0o644); err != nil {
		errs = append(errs, fmt.Errorf("maven: %w", err))
	} else {
		args, argsErr := pm.MavenJobArgsEnv(mavenCA+".settings.xml", cmp.Or(groupURLs[mavenGroup], proxyURL), warnf)
		opts := pm.JVMTrustOpts(mavenCA)
		switch {
		case argsErr != nil:
			errs = append(errs, fmt.Errorf("maven: %w", argsErr))
		case opts == "":
			errs = append(errs, errors.New("maven: could not write the JVM trust store"))
		default:
			env = append(env, args, "MAVEN_OPTS="+opts)
		}
	}

	// Gradle: GRADLE_OPTS carries both routing (-Dhttp(s).proxy*) and the trust
	// store, as for a per-command run. It is not mirrored into JAVA_TOOL_OPTIONS,
	// which would proxy every JVM in the job and ignore NO_PROXY.
	// gradle.properties outranks GRADLE_OPTS, so an init script pins the routing.
	gradleCA := filepath.Join(stateDir, "gradle-ca.pem")
	if err := writeShared(gradleCA, caPEM, 0o644); err != nil {
		errs = append(errs, fmt.Errorf("gradle: %w", err))
	} else {
		gradle := pm.Gradle()
		gradle.Environment(proxyURL)
		gradleEnv := gradle.CATrustEnviron(gradleCA)
		if len(gradleEnv) == 0 {
			errs = append(errs, errors.New("gradle: no GRADLE_OPTS was produced"))
		} else if err := writeGradleInitScript(stateDir, proxyURL, warnf); err != nil {
			errs = append(errs, fmt.Errorf("gradle: proxy settings in gradle.properties can route around the proxy, because the init script could not be written: %w", err))
		}
		env = append(env, gradleEnv...)
	}
	return env, errors.Join(errs...)
}

// gradleInitScriptFile holds the script's path, so stop finds it even after
// GRADLE_USER_HOME changes.
const gradleInitScriptFile = "gradle-init-script"

const gradleInitScriptPrefix = "glab-df-proxy-"

// gradleInitScriptStaleAfter allows for missed heartbeats and for clock skew
// between hosts that share the Gradle user home.
const (
	gradleInitScriptHeartbeat  = time.Minute
	gradleInitScriptStaleAfter = 10 * time.Minute
)

func writeGradleInitScript(stateDir, proxyURL string, logf func(string, ...any)) error {
	script, ok := pm.GradleJobInitScript(proxyURL, StateDirEnv, stateDir)
	if !ok {
		return fmt.Errorf("no proxy host and port in %s", proxyURL)
	}
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	initDir, err := filepath.Abs(pm.GradleInitDir(os.Environ(), wd))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(initDir, 0o755); err != nil {
		return err
	}
	removeStaleGradleInitScripts(initDir, time.Now(), logf)
	sum := sha256.Sum256([]byte(stateDir))
	path := filepath.Join(initDir, gradleInitScriptPrefix+hex.EncodeToString(sum[:8])+".gradle")
	if err := os.WriteFile(path, script, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stateDir, gradleInitScriptFile), []byte(path), 0o644)
}

func removeStaleGradleInitScripts(initDir string, now time.Time, logf func(string, ...any)) {
	entries, err := os.ReadDir(initDir)
	if err != nil {
		logf("dependency firewall: could not look for stale Gradle init scripts: %v\n", err)
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, gradleInitScriptPrefix) || !strings.HasSuffix(name, ".gradle") {
			continue
		}
		path := filepath.Join(initDir, name)
		info, err := e.Info()
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				logf("dependency firewall: could not check the Gradle init script %s: %v\n", path, err)
			}
			continue
		}
		if now.Sub(info.ModTime()) < gradleInitScriptStaleAfter {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logf("dependency firewall: could not remove the stale Gradle init script %s: %v\n", path, err)
		}
	}
}

// gradleInitScriptRefreshDeadline exists because a shell executor's daemon
// outlives its job, and a script it kept fresh would never go stale.
func gradleInitScriptRefreshDeadline(jobTimeout string, start time.Time) (time.Time, error) {
	if jobTimeout == "" {
		return time.Time{}, nil
	}
	seconds, err := strconv.ParseUint(jobTimeout, 10, 32)
	if err != nil || seconds == 0 {
		return time.Time{}, fmt.Errorf("ignoring CI_JOB_TIMEOUT=%q, which is not a positive number of seconds: the Gradle init script stays fresh for as long as the proxy runs", jobTimeout)
	}
	return start.Add(time.Duration(seconds) * time.Second), nil
}

func refreshGradleInitScript(stateDir string, now, until time.Time, logf func(string, ...any)) {
	if !until.IsZero() && !now.Before(until) {
		return
	}
	path, err := os.ReadFile(filepath.Join(stateDir, gradleInitScriptFile))
	if err == nil {
		err = os.Chtimes(string(path), now, now)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logf("dependency firewall: could not refresh the Gradle init script: %v\n", err)
	}
}

// RemoveGradleInitScript is best-effort, like RemoveSystemTrust.
func RemoveGradleInitScript(stateDir string, logf func(string, ...any)) {
	path, err := os.ReadFile(filepath.Join(stateDir, gradleInitScriptFile))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		logf("dependency firewall: could not find the Gradle init script to remove: %v\n", err)
		return
	}
	if err := os.Remove(string(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logf("dependency firewall: could not remove the Gradle init script %s: %v\n", path, err)
		return
	}
	_ = os.Remove(filepath.Dir(string(path)))
}
