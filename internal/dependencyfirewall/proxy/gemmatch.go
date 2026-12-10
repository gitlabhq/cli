package proxy

import (
	"net/http"
	"strings"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/policy"
)

// GemMatcher recognizes RubyGems downloads ("/gems/<name>-<version>.gem"
// and "/downloads/<name>-<version>.gem") and pushes (POST "/api/v1/gems").
// The push body carries the gem binary, so the upload coordinate has an
// empty Name/Version; the checker still receives an Upload request for a
// package-level decision.
type GemMatcher struct{}

const gemSuffix = ".gem"

// gemDownloadDirs are the directories rubygems.org serves gem downloads from.
// "/gems/<name>-<version>.gem" and "/downloads/<name>-<version>.gem" return
// the same file. Each entry records whether a mirror path prefix in front of
// the directory still matches: mirrors serve "gems/" under a prefix, but
// rubygems.org serves "downloads/" only at the root.
var gemDownloadDirs = []struct {
	dir          string
	mirrorPrefix bool
}{
	{dir: "gems", mirrorPrefix: true},
	{dir: "downloads", mirrorPrefix: false},
}

// isGemDownloadDir reports whether dir is a gem download directory. GemMatcher
// is in DefaultMatchers, so on the job-wide proxy it sees every host the job
// talks to, where "downloads" is a common directory name: only rubygems.org's
// root "downloads/" is a gem download, while "gems" also matches under a
// mirror prefix.
func isGemDownloadDir(dir string) bool {
	for _, d := range gemDownloadDirs {
		if dir == d.dir || (d.mirrorPrefix && strings.HasSuffix(dir, "/"+d.dir)) {
			return true
		}
	}
	return false
}

func (GemMatcher) Match(req *http.Request) Match {
	if req == nil {
		return Match{}
	}
	// req.URL.Path is already percent-decoded once by Go's parser. Decoding
	// again would let a double-encoded request present the matcher a different
	// path than the upstream RubyGems server sees, and because an unmatched
	// request bypasses the firewall that is a policy-bypass vector. Match
	// against the once-decoded path the origin actually receives.
	path := strings.Trim(req.URL.Path, "/")

	if req.Method == http.MethodPost && (path == "api/v1/gems" || strings.HasSuffix(path, "/api/v1/gems")) {
		return Match{
			Matched:    true,
			Pass:       true,
			Coordinate: policy.Coordinate{Ecosystem: "gem"},
			Operation:  policy.Upload,
		}
	}

	if !strings.HasSuffix(path, gemSuffix) {
		return Match{}
	}
	file := path
	if _, after, ok := strings.CutLast(path, "/"); ok {
		file = after
	}
	// Require a download directory to be the file's immediate parent, not
	// merely present anywhere in the path, so a path like
	// "vendor/gems/subdir/rails-7.1.3.gem" does not match.
	dir := strings.TrimSuffix(strings.TrimSuffix(path, file), "/")
	if !isGemDownloadDir(dir) {
		return Match{}
	}
	splits := splitGemNameVersion(strings.TrimSuffix(file, gemSuffix))
	if len(splits) == 0 || len(splits) > gemMaxSplits {
		// The ".gem" file sits directly under a "gems/" or "downloads/"
		// directory, so it is a recognized gem download; a filename with no
		// reading, or too many to check, fails closed rather than forwarding it
		// uninspected.
		return unparseableMatch("gem", policy.Download, "unparseable gem download filename")
	}
	var alternates []policy.Coordinate
	if len(splits) > 1 {
		alternates = splits[1:]
	}
	return Match{
		Matched:    true,
		Pass:       true,
		Coordinate: splits[0],
		Operation:  policy.Download,
		Alternates: alternates,
	}
}

// gemMaxSplits bounds the policy calls one filename can cost; a filename with
// more readings than this fails closed.
const gemMaxSplits = 8

// splitGemNameVersion returns every reading of
// "<name>-<version>[-<platform>|-<content address>]" as a coordinate, leftmost
// split first. Gem filenames don't mark where the name ends, and a name may
// itself contain "-<digit>" ("acme-3d", "foo-2-bar"), so committing to one
// split can attribute the download to a package that doesn't exist, which the
// evaluate API allows. A version never contains "-" (RubyGems rewrites it to
// ".pre."), a platform starts with a non-digit token, and a RubyGems 4.1
// content address replaces the platform, which rules out most splits; the
// remaining ones are all checked.
func splitGemNameVersion(base string) []policy.Coordinate {
	var splits []policy.Coordinate
	for i := 1; i < len(base); i++ {
		if base[i] != '-' {
			continue
		}
		version, suffix, hasSuffix := strings.Cut(base[i+1:], "-")
		if isGemVersion(version) && (!hasSuffix || isGemPlatform(suffix) || isGemContentAddress(suffix)) {
			splits = append(splits, policy.Coordinate{Ecosystem: "gem", Name: base[:i], Version: version})
		}
	}
	return splits
}

func isGemPlatform(s string) bool { return s != "" && !isASCIIDigit(s[0]) }

// isGemContentAddress matches Gem::ContentAddress::PATTERN: 8 to 64 lowercase
// hex characters.
func isGemContentAddress(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for i := range len(s) {
		if !isASCIIDigit(s[i]) && (s[i] < 'a' || s[i] > 'f') {
			return false
		}
	}
	return true
}

// isGemVersion reports whether s has the shape of a gem version in a
// filename: dot-separated alphanumeric segments, the first all digits.
func isGemVersion(s string) bool {
	for i, seg := range strings.Split(s, ".") {
		if seg == "" {
			return false
		}
		for j := range len(seg) {
			if !isASCIIDigit(seg[j]) && (i == 0 || !isASCIILetter(seg[j])) {
				return false
			}
		}
	}
	return true
}

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
