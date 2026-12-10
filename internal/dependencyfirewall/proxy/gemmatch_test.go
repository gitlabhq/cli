//go:build !integration

package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"gitlab.com/gitlab-org/cli/internal/dependencyfirewall/policy"
)

func rubygem(method, path string) *http.Request {
	return httptest.NewRequest(method, "https://rubygems.org"+path, http.NoBody)
}

func TestGemMatchDownload(t *testing.T) {
	t.Parallel()
	m := GemMatcher{}.Match(rubygem(http.MethodGet, "/gems/rails-7.1.3.gem"))
	assert.True(t, m.Matched)
	assert.Equal(t, policy.Coordinate{Ecosystem: "gem", Name: "rails", Version: "7.1.3"}, m.Coordinate)
	assert.Equal(t, policy.Download, m.Operation)
}

func TestGemMatchDownloadFromDownloadsDir(t *testing.T) {
	t.Parallel()
	// rubygems.org serves the same gem file from "/downloads/" as from
	// "/gems/", so a download there carries the same coordinate.
	m := GemMatcher{}.Match(rubygem(http.MethodGet, "/downloads/rails-7.1.3.gem"))
	assert.True(t, m.Matched)
	assert.Equal(t, policy.Coordinate{Ecosystem: "gem", Name: "rails", Version: "7.1.3"}, m.Coordinate)
	assert.Equal(t, policy.Download, m.Operation)
}

func TestGemDownloadDirMustBeImmediateParent(t *testing.T) {
	t.Parallel()
	// As with "gems", "downloads" must be the .gem file's immediate parent
	// directory, not merely an ancestor.
	m := GemMatcher{}.Match(rubygem(http.MethodGet, "/downloads/subdir/rails-7.1.3.gem"))
	assert.False(t, m.Matched, "downloads must be the immediate parent directory of the .gem file")
}

func TestGemDownloadsDirIsRootOnly(t *testing.T) {
	t.Parallel()
	// rubygems.org serves "downloads/" only at the root. GemMatcher is part of
	// DefaultMatchers, so the job-wide proxy runs it against every host the job
	// talks to: a "downloads" directory under a mirror prefix, or inside a
	// GitLab release asset path, is not a gem download and must not be claimed
	// as one.
	for _, path := range []string{
		"/mirror/rubygems/downloads/rails-7.1.3.gem",
		"/-/releases/v1.0/downloads/mytool-1.0.0.gem",
		"/-/releases/v1.0/downloads/mytool-latest.gem",
	} {
		m := GemMatcher{}.Match(rubygem(http.MethodGet, path))
		assert.False(t, m.Matched, path)
	}
}

func TestGemMatchPlatformSuffix(t *testing.T) {
	t.Parallel()
	m := GemMatcher{}.Match(rubygem(http.MethodGet, "/gems/nokogiri-1.16.0-x86_64-linux.gem"))
	assert.True(t, m.Matched)
	assert.Equal(t, "nokogiri", m.Coordinate.Name)
	assert.Equal(t, "1.16.0", m.Coordinate.Version)
}

func TestGemInfoEndpointIsNoMatch(t *testing.T) {
	t.Parallel()
	m := GemMatcher{}.Match(rubygem(http.MethodGet, "/info/rails"))
	assert.False(t, m.Matched)
}

func TestGemUploadIsMatchWithoutVersion(t *testing.T) {
	t.Parallel()
	m := GemMatcher{}.Match(rubygem(http.MethodPost, "/api/v1/gems"))
	assert.True(t, m.Matched)
	assert.Equal(t, policy.Upload, m.Operation)
	assert.Empty(t, m.Coordinate.Name)
}

func TestGemDownloadRequiresGemsAsImmediateParent(t *testing.T) {
	t.Parallel()
	// "gems" must be the .gem file's immediate parent directory. A path where
	// "gems" is only an ancestor (here, a "subdir" sits between) is not a
	// genuine RubyGems download coordinate and must not match, otherwise
	// unrelated ".gem" traffic under any "gems/" ancestor bypasses the check.
	m := GemMatcher{}.Match(rubygem(http.MethodGet, "/vendor/gems/subdir/rails-7.1.3.gem"))
	assert.False(t, m.Matched, "gems must be the immediate parent directory of the .gem file")
}

func TestGemDownloadUnparseableFilenameFailsClosed(t *testing.T) {
	t.Parallel()
	// The ".gem" file sits directly under a "gems/" directory, so it is a
	// recognized gem download; a filename with no name/version boundary must
	// fail closed rather than being forwarded uninspected.
	m := GemMatcher{}.Match(rubygem(http.MethodGet, "/gems/rails.gem"))
	assert.True(t, m.Matched)
	assert.False(t, m.Pass, "an unparseable gem filename must fail closed (Pass = false)")
	assert.Equal(t, "gem", m.Coordinate.Ecosystem)
	assert.Equal(t, policy.Download, m.Operation)
}

func TestGemDownloadAllowsMountPrefix(t *testing.T) {
	t.Parallel()
	// An arbitrary mount prefix before "gems/" is still a valid download as
	// long as "gems" is the immediate parent of the .gem file.
	m := GemMatcher{}.Match(rubygem(http.MethodGet, "/mirror/rubygems/gems/rails-7.1.3.gem"))
	assert.True(t, m.Matched)
	assert.Equal(t, policy.Coordinate{Ecosystem: "gem", Name: "rails", Version: "7.1.3"}, m.Coordinate)
}

func TestGemDoesNotDoubleDecodePath(t *testing.T) {
	t.Parallel()
	// req.URL.Path is already decoded once by Go's parser. The matcher must
	// evaluate that once-decoded path and not decode it a second time. Simulate
	// a parser output where the file segment still contains a literal "%2e":
	// upstream sees "...rails-7.1.3%2egem" (not a ".gem"), so it must not match.
	// A second PathUnescape would turn "%2egem" into ".gem" and wrongly match.
	req := rubygem(http.MethodGet, "/gems/rails-7.1.3.gem")
	req.URL.Path = "/gems/rails-7.1.3%2egem"
	m := GemMatcher{}.Match(req)
	assert.False(t, m.Matched, "matcher must not perform a second percent-decode of req.URL.Path")
}

func TestGemUploadPathBoundary(t *testing.T) {
	t.Parallel()
	// The upload match must anchor on a path-segment boundary: a path that
	// merely ends in "api/v1/gems" without a preceding "/" (or being the whole
	// path) is not the upload endpoint and must not match.
	m := GemMatcher{}.Match(rubygem(http.MethodPost, "/notapi/v1/gems"))
	assert.False(t, m.Matched)
}

func TestGemDownloadNameVersionSplit(t *testing.T) {
	t.Parallel()
	gem := func(name, version string) policy.Coordinate {
		return policy.Coordinate{Ecosystem: "gem", Name: name, Version: version}
	}
	tests := []struct {
		file       string
		want       policy.Coordinate
		alternates []policy.Coordinate
	}{
		{file: "acme-3d-1.0.0.gem", want: gem("acme-3d", "1.0.0")},
		{file: "a1-2fast-0.1.gem", want: gem("a1-2fast", "0.1")},
		{file: "foo-2-1.0.0.gem", want: gem("foo-2", "1.0.0")},
		{file: "foo-2-bar-1.0.0.gem", want: gem("foo", "2"), alternates: []policy.Coordinate{gem("foo-2-bar", "1.0.0")}},
		{file: "nokogiri-1.16.0-x86_64-linux.gem", want: gem("nokogiri", "1.16.0")},
		{file: "ffi-1.17.0-x64-mingw-ucrt.gem", want: gem("ffi", "1.17.0")},
		{file: "rails-7.1.0.rc1.gem", want: gem("rails", "7.1.0.rc1")},
		{file: "rails-1.0.0.pre.rc1.gem", want: gem("rails", "1.0.0.pre.rc1")},
		{file: "rubydex-0.4.2-04da877c.gem", want: gem("rubydex", "0.4.2")},
		{file: "rubydex-0.4.2-73114088.gem", want: gem("rubydex", "0.4.2"), alternates: []policy.Coordinate{gem("rubydex-0.4.2", "73114088")}},
		{file: "rubydex-0.4.2-a1b2c3d4.gem", want: gem("rubydex", "0.4.2")},
	}
	for _, tc := range tests {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			m := GemMatcher{}.Match(rubygem(http.MethodGet, "/gems/"+tc.file))
			assert.True(t, m.Matched)
			assert.True(t, m.Pass)
			assert.Equal(t, tc.want, m.Coordinate)
			assert.Equal(t, tc.alternates, m.Alternates)
		})
	}
}

func TestGemDownloadWithoutVersionTokenFailsClosed(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"acme-3d.gem", "-1.0.0.gem", "foo-1.0.0-.gem", strings.Repeat("a-1-", gemMaxSplits+1) + "a.gem"} {
		m := GemMatcher{}.Match(rubygem(http.MethodGet, "/gems/"+file))
		assert.True(t, m.Matched, file)
		assert.False(t, m.Pass, file)
	}
}

func TestGemDownloadDirs(t *testing.T) {
	t.Parallel()
	// Every directory rubygems.org serves gem downloads from must behave the
	// same way: a plain download matches, a download below a subdirectory does
	// not match, and an unparseable filename fails closed. A directory matches
	// under a mirror prefix only when gemDownloadDirs says it does, since
	// rubygems.org serves "downloads/" only at the root. Driving the table from
	// gemDownloadDirs means a directory added later is covered too.
	for _, d := range gemDownloadDirs {
		t.Run(d.dir, func(t *testing.T) {
			t.Parallel()
			want := policy.Coordinate{Ecosystem: "gem", Name: "rails", Version: "7.1.3"}
			for _, tc := range []struct {
				name    string
				path    string
				matched bool
				pass    bool
				want    policy.Coordinate
			}{
				{name: "plain download", path: "/" + d.dir + "/rails-7.1.3.gem", matched: true, pass: true, want: want},
				{name: "under mount prefix", path: "/mirror/rubygems/" + d.dir + "/rails-7.1.3.gem", matched: d.mirrorPrefix, pass: d.mirrorPrefix, want: want},
				{name: "below subdirectory", path: "/" + d.dir + "/subdir/rails-7.1.3.gem", matched: false},
				{name: "unparseable filename fails closed", path: "/" + d.dir + "/rails.gem", matched: true, pass: false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					m := GemMatcher{}.Match(rubygem(http.MethodGet, tc.path))
					assert.Equal(t, tc.matched, m.Matched, tc.path)
					if !tc.matched {
						return
					}
					assert.Equal(t, tc.pass, m.Pass, tc.path)
					if tc.pass {
						assert.Equal(t, tc.want, m.Coordinate, tc.path)
						assert.Equal(t, policy.Download, m.Operation, tc.path)
					}
				})
			}
		})
	}
}
