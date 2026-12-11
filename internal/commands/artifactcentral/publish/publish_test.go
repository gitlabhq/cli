//go:build !integration

package publish

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb/dirhash"
	modzip "golang.org/x/mod/zip"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
	"gitlab.com/gitlab-org/cli/internal/testing/tokenexchangetest"
)

const (
	registry = "/acme/go/modules"
	goMod    = "module example.com/Widget\n\ngo 1.22\n"
)

// upload is what the fake registry received.
type upload struct {
	method, path, password string
	entries                []string
	contentLength, size    int64
}

// fakeRegistry answers a PUT like the registry: status and the hashes of the
// zip it received, or, for an error status, body as problem+json.
func fakeRegistry(t *testing.T, status int, body string, got *upload) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path = r.Method, r.URL.EscapedPath()
		_, got.password, _ = r.BasicAuth()
		data, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		got.contentLength, got.size = r.ContentLength, int64(len(data))
		if status != http.StatusOK && status != http.StatusCreated {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}

		var res result
		got.entries, res.ZipH1, res.ModH1, err = hashZip(t.TempDir(), data)
		if !assert.NoError(t, err) {
			return
		}
		// A success body names the hash the registry disagrees on, or asks
		// for an unreadable answer.
		if body == "unreadable" {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, "<html>")
			return
		}
		switch body {
		case "nohashes":
			res = result{Module: res.Module}
		case "zip":
			res.ZipH1 = "h1:other="
		case "mod":
			res.ModH1 = "h1:other="
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(res)
	}
}

// hashZip returns a module zip's entry names, its h1 and its go.mod's h1,
// over the synthetic go.mod the registry stores when the zip has none.
func hashZip(dir string, data []byte) ([]string, string, string, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, "", "", err
	}
	var entries []string
	var modData []byte
	for _, f := range zr.File {
		entries = append(entries, f.Name)
		if modData == nil {
			modPath, _, _ := strings.Cut(f.Name, "@")
			modData = []byte("module " + modPath + "\n")
		}
		if strings.HasSuffix(f.Name, "/go.mod") {
			rc, err := f.Open()
			if err != nil {
				return nil, "", "", err
			}
			modData, err = io.ReadAll(rc)
			rc.Close()
			if err != nil {
				return nil, "", "", err
			}
		}
	}
	zipPath := filepath.Join(dir, "m.zip")
	if err := os.WriteFile(zipPath, data, 0o600); err != nil {
		return nil, "", "", err
	}
	zipH1, err := dirhash.HashZip(zipPath, dirhash.Hash1)
	if err != nil {
		return nil, "", "", err
	}
	modH1, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(modData)), nil
	})
	return entries, zipH1, modH1, err
}

// gitRepo returns a new Git repository with files committed, isolated from
// the user's Git configuration and from a Git hook's environment.
func gitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	commit(t, dir, files)
	return dir
}

// commit writes files into the repository at dir and commits them.
func commit(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	writeFiles(t, dir, files)
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "c")
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

// moduleDir returns a repository with widget.go and, unless mod is empty, a
// go.mod committed at its root.
func moduleDir(t *testing.T, mod string) string {
	t.Helper()
	files := map[string]string{"widget.go": "package widget\n"}
	if mod != "" {
		files["go.mod"] = mod
	}
	return gitRepo(t, files)
}

// rig is a token exchange server and a TLS registry, with the command wired
// to both.
type rig struct {
	exec                 cmdtest.CmdExecFunc
	registryURL, token   string
	tokenCount, regCount *atomic.Int32
}

// setup wires the command to a registry that the GitLab host's ca_cert
// trusts, as a self-managed host's CA would.
func setup(t *testing.T, handler http.HandlerFunc) rig {
	t.Helper()
	return setupWithHostConfig(t, handler, "    ca_cert: CA_FILE\n")
}

// setupWithHostConfig wires the command to a registry with a certificate
// only CA_FILE trusts. hostConfig holds the GitLab host's config lines, with
// CA_FILE standing for that file.
func setupWithHostConfig(t *testing.T, handler http.HandlerFunc, hostConfig string) rig {
	t.Helper()
	tokenexchangetest.ClearJobEnv(t)
	r := rig{regCount: &atomic.Int32{}}
	r.token = tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{
		Issuer:    "https://gitlab.example.com",
		Subject:   "gid://gitlab/User/1",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(artifactcentral.DefaultDuration)),
	})
	var body tokenexchangetest.WireRequest
	tokenSrv, tokenCount := tokenexchangetest.NewTokenExchangeServer(t, r.token, &body)
	r.tokenCount = tokenCount

	regSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.regCount.Add(1)
		handler(w, req)
	}))
	t.Cleanup(regSrv.Close)
	r.registryURL = regSrv.URL + registry

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: regSrv.Certificate().Raw}), 0o600))
	cfg := config.NewFromString("---\nhosts:\n  " + glinstance.DefaultHostname + ":\n" + strings.ReplaceAll(hostConfig, "CA_FILE", caFile))

	apiClient := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tokenexchangetest.NewTestClient(t, tokenSrv.URL)))
	r.exec = cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClient(apiClient), cmdtest.WithConfig(cfg))
	return r
}

func TestPublish_Success(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		mod     string
		module  string
		wantLog string
	}{
		{name: "new version", status: http.StatusCreated, mod: goMod, wantLog: "Published example.com/Widget@v1.2.0"},
		{name: "retry with the same content", status: http.StatusOK, mod: goMod, wantLog: "already published with the same content"},
		{name: "matching --module", status: http.StatusCreated, mod: goMod, module: "--module example.com/Widget ", wantLog: "Published"},
		{name: "no go.mod", status: http.StatusCreated, module: "--module example.com/Widget ", wantLog: "Published"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got upload
			r := setup(t, fakeRegistry(t, tc.status, "", &got))

			out, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + tc.module + moduleDir(t, tc.mod))
			require.NoError(t, err)

			assert.Equal(t, http.MethodPut, got.method)
			assert.Equal(t, registry+"/example.com/!widget/@v/v1.2.0.zip", got.path)
			assert.Equal(t, r.token, got.password)
			require.NotEmpty(t, got.entries)
			for _, name := range got.entries {
				assert.True(t, strings.HasPrefix(name, "example.com/Widget@v1.2.0/"), name)
			}
			assert.Contains(t, got.entries, "example.com/Widget@v1.2.0/widget.go")
			assert.Equal(t, got.size, got.contentLength, "the upload carries its Content-Length")
			// stdout carries only the go.sum lines, so it can be appended to go.sum.
			assert.Regexp(t, `^example.com/Widget v1.2.0 h1:\S+\nexample.com/Widget v1.2.0/go.mod h1:\S+\n$`, out.OutBuf.String())
			assert.Contains(t, out.ErrBuf.String(), tc.wantLog)
		})
	}
}

func TestPublish_ErrorResponses(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{name: "401", status: http.StatusUnauthorized, wantErr: "refused the token (401)"},
		{name: "404", status: http.StatusNotFound, body: `{"code":"not_found"}`, wantErr: "(404 not_found): the repository does not exist"},
		{name: "403 without a body", status: http.StatusForbidden, wantErr: "refused the upload (403): the repository does not exist"},
		{name: "409", status: http.StatusConflict, body: `{"code":"version_exists"}`, wantErr: "example.com/Widget@v1.2.0 is already published with different content"},
		{name: "422", status: http.StatusUnprocessableEntity, body: `{"code":"invalid_module_zip","detail":"zip has a vendor entry"}`, wantErr: "refused example.com/Widget@v1.2.0 (422 invalid_module_zip): zip has a vendor entry"},
		{name: "503 without a body", status: http.StatusServiceUnavailable, wantErr: "refused example.com/Widget@v1.2.0 (503)"},
		{name: "registry zip hash differs", status: http.StatusCreated, body: "zip", wantErr: "the registry stored example.com/Widget@v1.2.0 (201), but its hashes differ from the local ones: zip h1:other=, go.mod h1:"},
		{name: "registry go.mod hash differs", status: http.StatusOK, body: "mod", wantErr: "the registry stored example.com/Widget@v1.2.0 (200), but its hashes differ from the local ones: zip h1:"},
		{name: "registry go.mod hash differs names it", status: http.StatusCreated, body: "mod", wantErr: "go.mod h1:other=; local zip h1:"},
		{name: "answer without hashes", status: http.StatusCreated, body: "nohashes", wantErr: "the registry answered 201 for example.com/Widget@v1.2.0, but its answer has no hashes"},
		{name: "403 for a blocked namespace gives the reason", status: http.StatusForbidden, body: `{"code":"namespace_suspended","detail":"the namespace is suspended"}`, wantErr: "refused example.com/Widget@v1.2.0 (403 namespace_suspended): the namespace is suspended"},
		{name: "403 forbidden", status: http.StatusForbidden, body: `{"code":"forbidden","detail":"x"}`, wantErr: "(403 forbidden): the repository does not exist"},
		{name: "unreadable answer", status: http.StatusCreated, body: "unreadable", wantErr: "the registry stored example.com/Widget@v1.2.0 (201), but its answer is unreadable, so its hashes are unknown"},
		{name: "unreadable answer gives the local hashes", status: http.StatusOK, body: "unreadable", wantErr: "Versions cannot change; the local hashes are zip h1:"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got upload
			r := setup(t, fakeRegistry(t, tc.status, tc.body, &got))

			out, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + moduleDir(t, goMod))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.NotContains(t, err.Error(), r.token)
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

func TestPublish_Refusals(t *testing.T) {
	tests := []struct {
		name    string
		args    string
		mod     string
		plain   bool
		wantErr string
	}{
		{name: "not in a Git repository", args: "--go --registry REG --version v1.2.0", mod: goMod, plain: true, wantErr: "could not find the Git repository of "},
		{name: "unknown --revision", args: "--go --registry REG --version v1.2.0 --revision nope", mod: goMod, wantErr: `--revision "nope" does not name a commit`},
		{name: "option-like --revision", args: "--go --registry REG --version v1.2.0 --revision=--all", mod: goMod, wantErr: `invalid --revision "--all"`},
		{name: "bad hostname", args: "--go --registry REG --version v1.2.0 --hostname gitlab.example.com/x", mod: goMod, wantErr: "error parsing --hostname"},
		{name: "registry without a scheme", args: "--go --registry ar.example.com/x --version v1.2.0", mod: goMod, wantErr: "must be a URL with a scheme and host"},
		{name: "http registry", args: "--go --registry http://ar.example.com/x --version v1.2.0", mod: goMod, wantErr: "must be an https URL"},
		{name: "missing --go", args: "--registry REG --version v1.2.0", mod: goMod, wantErr: `"go" not set`},
		{name: "--go=false", args: "--go=false --registry REG --version v1.2.0", mod: goMod, wantErr: "specify the package format"},
		{name: "not semver", args: "--go --registry REG --version 1.2.0", mod: goMod, wantErr: "invalid --version"},
		{name: "pseudo-version", args: "--go --registry REG --version v0.0.0-20200101000000-000000000000", mod: goMod, wantErr: "pseudo-versions are not published"},
		{name: "pre-release pseudo-version", args: "--go --registry REG --version v1.2.4-0.20200101000000-000000000000", mod: goMod, wantErr: "pseudo-versions are not published"},
		{name: "not canonical", args: "--go --registry REG --version v1.2", mod: goMod, wantErr: "invalid --version"},
		{name: "invalid --module", args: "--go --registry REG --version v1.2.0 --module Example.com/w", mod: goMod, wantErr: "invalid --module"},
		{name: "major mismatch", args: "--go --registry REG --version v2.0.0", mod: goMod, wantErr: "invalid version"},
		{name: "invalid path in go.mod", args: "--go --registry REG --version v1.2.0", mod: "module Example.com/w\n", wantErr: "malformed module path"},
		{name: "--module mismatches go.mod", args: "--go --registry REG --version v1.2.0 --module example.com/other", mod: goMod, wantErr: `does not match the module path "example.com/Widget"`},
		{name: "no go.mod, no --module", args: "--go --registry REG --version v1.2.0", wantErr: "has no go.mod: pass --module to name the module"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got upload
			r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))

			dir := t.TempDir()
			if !tc.plain {
				dir = moduleDir(t, tc.mod)
			}
			out, err := r.exec(strings.ReplaceAll(tc.args, "REG", r.registryURL) + " " + dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.EqualValues(t, 0, r.tokenCount.Load(), "refused before any token exchange")
			assert.EqualValues(t, 0, r.regCount.Load(), "refused before any upload")
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

// TestPublish_GoCommandLayout covers the checks of codeRepo.convert and
// codeRepo.findDir in cmd/go/internal/modfetch. Each case gives the result
// go mod download has for the same commit and version.
func TestPublish_GoCommandLayout(t *testing.T) {
	const v1Mod, v2Mod = "module example.com/w\n", "module example.com/w/v2\n"
	tests := []struct {
		name    string
		files   map[string]string
		dir     string
		args    string
		wantErr string
	}{
		{name: "+incompatible without go.mod", args: "--module example.com/w --version v2.0.0+incompatible"},
		{name: "+incompatible with a v2 go.mod in v2", files: map[string]string{"v2/go.mod": v2Mod}, args: "--module example.com/w --version v2.0.0+incompatible"},
		{name: "v2 go.mod at the root", files: map[string]string{"go.mod": v2Mod}, args: "--version v2.0.0"},
		{name: "v2 go.mod in v2", files: map[string]string{"go.mod": v1Mod, "v2/go.mod": v2Mod, "v2/widget.go": "package widget\n"}, dir: "v2", args: "--version v2.0.0"},
		{name: "subdirectory with go.mod", files: map[string]string{"tools/go.mod": "module example.com/w/tools\n", "tools/widget.go": "package widget\n"}, dir: "tools", args: "--version v1.2.0"},
		{name: "v2 go.mod in v2 with a v3 go.mod at the root", files: map[string]string{"go.mod": "module example.com/w/v3\n", "v2/go.mod": v2Mod, "v2/widget.go": "package widget\n"}, dir: "v2", args: "--version v2.0.0"},
		{name: "gopkg.in path without go.mod", args: "--module gopkg.in/w.v2 --version v2.0.0"},
		{
			name: "+incompatible with go.mod", files: map[string]string{"go.mod": v1Mod}, args: "--version v2.0.0+incompatible",
			wantErr: "invalid --version v2.0.0+incompatible: the go command refuses +incompatible for a module with a go.mod; publish it as example.com/w/v2 with --version v2.0.0",
		},
		{
			name: "+incompatible on v1", args: "--module example.com/w --version v1.2.0+incompatible",
			wantErr: "invalid --version v1.2.0+incompatible: +incompatible is only for major version v2 or later",
		},
		{
			name: "+incompatible on a v2 path", files: map[string]string{"go.mod": v2Mod}, args: "--version v2.0.0+incompatible",
			wantErr: "+incompatible is only for major version v2 or later of a module path without a major version suffix; publish v2.0.0",
		},
		{
			name: "subdirectory without go.mod", files: map[string]string{"tools/widget.go": "package widget\n"}, dir: "tools", args: "--module example.com/w/tools --version v1.2.0",
			wantErr: "has no tools/go.mod: the go command requires a go.mod for a module in a subdirectory",
		},
		{
			name: "subdirectory without go.mod or --module", files: map[string]string{"tools/widget.go": "package widget\n"}, dir: "tools", args: "--version v1.2.0",
			wantErr: "has no tools/go.mod: a module in a subdirectory needs a committed go.mod; pass the module's directory, or commit its go.mod",
		},
		{
			name: "v2 path without go.mod", args: "--module example.com/w/v2 --version v2.0.0",
			wantErr: `has no go.mod: the go command requires a go.mod for a module in a subdirectory or with a major version suffix; commit one with the line "module example.com/w/v2"`,
		},
		{
			name: "v2 go.mod in v2 and at the root", files: map[string]string{"go.mod": v2Mod, "v2/go.mod": v2Mod}, dir: "v2", args: "--version v2.0.0",
			wantErr: "has go.mod and v2/go.mod, both with a /v2 module path, so the go command refuses both",
		},
		{
			name: "v2 go.mod at the root with v2/go.mod", files: map[string]string{"go.mod": v2Mod, "v2/go.mod": "module example.com/other\n"}, args: "--version v2.0.0",
			wantErr: "has v2/go.mod, and the go command refuses a /v2 module whose v2 subdirectory has a go.mod",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"widget.go": "package widget\n"}
			maps.Copy(files, tc.files)
			repo := gitRepo(t, files)
			var got upload
			r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))

			out, err := r.exec("--go --registry " + r.registryURL + " " + tc.args + " " + filepath.Join(repo, tc.dir))
			if tc.wantErr == "" {
				require.NoError(t, err)
				assert.EqualValues(t, 1, r.regCount.Load())
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.EqualValues(t, 0, r.regCount.Load(), "refused before any upload")
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

func TestPublish_FromGit(t *testing.T) {
	const prefix = "example.com/Widget@v1.2.0/"
	tests := []struct {
		name string
		// prepare returns the module directory and any extra arguments.
		prepare     func(t *testing.T) (string, string)
		wantFiles   []string
		wantWarning bool
	}{
		{
			name: "untracked and ignored files are left out",
			prepare: func(t *testing.T) (string, string) {
				t.Helper()
				dir := gitRepo(t, map[string]string{".gitignore": "ignored.txt\n", "go.mod": goMod, "widget.go": "package widget\n"})
				writeFiles(t, dir, map[string]string{"untracked.txt": "x", "ignored.txt": "secret"})
				return dir, ""
			},
			wantFiles: []string{".gitignore", "go.mod", "widget.go"},
		},
		{
			name: "module in a subdirectory gets the root LICENSE",
			prepare: func(t *testing.T) (string, string) {
				t.Helper()
				dir := gitRepo(t, map[string]string{"LICENSE": "MIT\n", "root.go": "package root\n", "tools/go.mod": goMod, "tools/widget.go": "package widget\n"})
				return filepath.Join(dir, "tools"), ""
			},
			wantFiles: []string{"LICENSE", "go.mod", "widget.go"},
		},
		{
			name: "uncommitted change is warned about and not published",
			prepare: func(t *testing.T) (string, string) {
				t.Helper()
				dir := moduleDir(t, goMod)
				require.NoError(t, os.Remove(filepath.Join(dir, "widget.go")))
				return dir, ""
			},
			wantFiles:   []string{"go.mod", "widget.go"},
			wantWarning: true,
		},
		{
			name: "change outside the module directory is not warned about",
			prepare: func(t *testing.T) (string, string) {
				t.Helper()
				dir := gitRepo(t, map[string]string{"root.go": "package root\n", "tools/go.mod": goMod, "tools/widget.go": "package widget\n"})
				require.NoError(t, os.Remove(filepath.Join(dir, "root.go")))
				return filepath.Join(dir, "tools"), ""
			},
			wantFiles: []string{"go.mod", "widget.go"},
		},
		{
			name: "--revision builds an earlier commit",
			prepare: func(t *testing.T) (string, string) {
				t.Helper()
				dir := moduleDir(t, goMod)
				commit(t, dir, map[string]string{"extra.go": "package widget\n", "go.mod": goMod + "\nrequire example.com/dep v1.0.0\n"})
				require.NoError(t, os.Remove(filepath.Join(dir, "widget.go")))
				return dir, "--revision HEAD~1 "
			},
			wantFiles: []string{"go.mod", "widget.go"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got upload
			r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))
			dir, args := tc.prepare(t)

			out, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + args + dir)
			require.NoError(t, err)

			want := make([]string, len(tc.wantFiles))
			for i, f := range tc.wantFiles {
				want[i] = prefix + f
			}
			assert.ElementsMatch(t, want, got.entries)
			if tc.wantWarning {
				assert.Contains(t, out.ErrBuf.String(), "has uncommitted changes")
			} else {
				assert.NotContains(t, out.ErrBuf.String(), "has uncommitted changes")
			}
		})
	}
}

func TestPublish_GitDiffFailure(t *testing.T) {
	dir := moduleDir(t, goMod)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "index"), []byte("corrupt"), 0o600))
	var got upload
	r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))

	out, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "git diff")
	assert.NotContains(t, out.ErrBuf.String(), "has uncommitted changes")
	assert.EqualValues(t, 0, r.regCount.Load(), "refused before any upload")
}

// The go command turns off export-ignore and export-subst before git archive,
// so the zip must hash like the files of a checkout of the commit.
func TestPublish_ExportAttributesIgnored(t *testing.T) {
	dir := gitRepo(t, map[string]string{
		".gitattributes":  "testdata export-ignore\nwidget.go export-subst\n",
		"go.mod":          goMod,
		"widget.go":       "package widget // $Format:%H$\n",
		"testdata/in.txt": "x\n",
	})
	checkout := filepath.Join(t.TempDir(), "checkout")
	runGit(t, dir, "clone", "-q", dir, checkout)
	var want bytes.Buffer
	require.NoError(t, modzip.CreateFromDir(&want, module.Version{Path: "example.com/Widget", Version: "v1.2.0"}, checkout))
	_, wantH1, _, err := hashZip(t.TempDir(), want.Bytes())
	require.NoError(t, err)
	var got upload
	r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))

	out, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + dir)
	require.NoError(t, err)
	assert.Contains(t, got.entries, "example.com/Widget@v1.2.0/testdata/in.txt")
	assert.Contains(t, out.OutBuf.String(), "example.com/Widget v1.2.0 "+wantH1+"\n")
}

func TestPublish_FromWorktree(t *testing.T) {
	dir := moduleDir(t, goMod)
	worktree := filepath.Join(t.TempDir(), "wt")
	runGit(t, dir, "worktree", "add", "-q", worktree)
	var got upload
	r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))

	_, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + worktree)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"example.com/Widget@v1.2.0/go.mod", "example.com/Widget@v1.2.0/widget.go"}, got.entries)
}

// TestPublish_RegistryTLS guards the upload from the GitLab host's
// skip_tls_verify: on an unverified connection, anyone on the path could take
// the token and store their own zip.
func TestPublish_RegistryTLS(t *testing.T) {
	tests := []struct {
		name       string
		hostConfig string
		wantErr    string
	}{
		{name: "skip_tls_verify does not reach the registry", hostConfig: "    skip_tls_verify: \"true\"\n", wantErr: "certificate"},
		{name: "ca_cert reaches the registry", hostConfig: "    skip_tls_verify: \"true\"\n    ca_cert: CA_FILE\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got upload
			r := setupWithHostConfig(t, fakeRegistry(t, http.StatusCreated, "", &got), tc.hostConfig)

			out, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + moduleDir(t, goMod))
			if tc.wantErr == "" {
				require.NoError(t, err)
				assert.Equal(t, r.token, got.password)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.EqualValues(t, 0, r.regCount.Load(), "the token never reaches the registry")
			assert.Empty(t, got.password)
			assert.Empty(t, out.OutBuf.String())
		})
	}
}

// git archive applies eol attributes, so the zip's go.mod can differ from the
// committed one the go command hashes for mod_h1.
func TestPublish_GoModConverted(t *testing.T) {
	dir := gitRepo(t, map[string]string{
		".gitattributes": "go.mod eol=crlf\n",
		"go.mod":         goMod,
		"widget.go":      "package widget\n",
	})
	var got upload
	r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))

	out, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the zip's go.mod differs from the committed one")
	assert.EqualValues(t, 0, r.tokenCount.Load(), "refused before any token exchange")
	assert.EqualValues(t, 0, r.regCount.Load(), "refused before any upload")
	assert.Empty(t, out.OutBuf.String())
}

// TestPublish_CIToken pins that publish gets its token like get-token: the
// template's token, then the job's ID token, then CI_JOB_TOKEN, and that
// requiring build attribution stops the upload.
func TestPublish_CIToken(t *testing.T) {
	const idToken, jobToken = "id-token-for-tests", "job-token-for-tests"
	claims := jwt.RegisteredClaims{Issuer: "https://gitlab.example.com", Subject: "gid://gitlab/User/1", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}
	withJob := tokenexchangetest.MakeJWTWithJob(t, claims)
	withoutJob := tokenexchangetest.MakeJWT(t, claims)

	tests := []struct {
		name         string
		idStatus     int
		env          map[string]string
		args         string
		wantPassword func(s *tokenexchangetest.JobServer) string
		wantAuth     []string // Authorization or Job-Token of each exchange
		wantStderr   string
		wantErr      string
	}{
		{name: "no job variables", wantPassword: func(s *tokenexchangetest.JobServer) string { return s.PlainJWT }, wantAuth: []string{""}},
		{name: "template token", env: map[string]string{artifactcentral.TokenEnv: withJob}, wantPassword: func(*tokenexchangetest.JobServer) string { return withJob }},
		{name: "template token without attribution", env: map[string]string{artifactcentral.TokenEnv: withoutJob}, wantPassword: func(*tokenexchangetest.JobServer) string { return withoutJob }},
		{name: "ID token", env: map[string]string{artifactcentral.IDTokenEnv: idToken}, wantPassword: func(s *tokenexchangetest.JobServer) string { return s.IDJWT }, wantAuth: []string{"Bearer " + idToken}},
		{name: "strict with ID token", args: "--require-build-attribution ", env: map[string]string{artifactcentral.IDTokenEnv: idToken}, wantPassword: func(s *tokenexchangetest.JobServer) string { return s.IDJWT }, wantAuth: []string{"Bearer " + idToken}},
		{name: "ID token fails, CI_JOB_TOKEN", idStatus: http.StatusUnauthorized, env: map[string]string{artifactcentral.IDTokenEnv: idToken, "CI_JOB_TOKEN": jobToken}, wantPassword: func(s *tokenexchangetest.JobServer) string { return s.PlainJWT }, wantAuth: []string{"Bearer " + idToken, jobToken}, wantStderr: "Using CI_JOB_TOKEN"},
		{name: "strict refuses the CI_JOB_TOKEN fallback", args: "--require-build-attribution ", idStatus: http.StatusUnauthorized, env: map[string]string{artifactcentral.IDTokenEnv: idToken, "CI_JOB_TOKEN": jobToken}, wantErr: "build attribution"},
		{name: "strict by environment refuses a template token without attribution", env: map[string]string{artifactcentral.TokenEnv: withoutJob, artifactcentral.RequireBuildAttributionEnv: "true"}, wantErr: artifactcentral.IDTokenEnv + " is not set"},
		{name: "strict without job variables", args: "--require-build-attribution ", wantErr: artifactcentral.IDTokenEnv + " is not set"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			idStatus := tc.idStatus
			if idStatus == 0 {
				idStatus = http.StatusCreated
			}
			s := tokenexchangetest.NewJobServer(t, idStatus, http.StatusCreated)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			var got upload
			var regCount atomic.Int32
			regSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				regCount.Add(1)
				fakeRegistry(t, http.StatusCreated, "", &got)(w, req)
			}))
			t.Cleanup(regSrv.Close)
			caFile := filepath.Join(t.TempDir(), "ca.pem")
			require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: regSrv.Certificate().Raw}), 0o600))
			cfg := config.NewBlankConfig()
			require.NoError(t, cfg.Set(s.Host, "api_protocol", "http"))
			require.NoError(t, cfg.Set(s.Host, "ca_cert", caFile))

			legacy := cmdtest.NewTestApiClient(t, nil, "stored-credential", "", api.WithGitLabClient(tokenexchangetest.NewTestClient(t, s.Server.URL)))
			// With job variables, the host comes from CI_SERVER_URL, not the
			// configured default.
			defaultHost := s.Host
			if len(tc.env) > 0 {
				defaultHost = "unrelated.example.com"
			}
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false,
				cmdtest.WithConfig(cfg),
				cmdtest.WithDefaultHostname(defaultHost),
				cmdtest.WithApiClientFunc(func(string) (*api.Client, error) { return legacy, nil }),
			)

			out, err := exec(tc.args + "--go --registry " + regSrv.URL + registry + " --version v1.2.0 " + moduleDir(t, goMod))

			for _, secret := range []string{idToken, jobToken, withJob, withoutJob} {
				assert.NotContains(t, out.ErrBuf.String(), secret)
			}
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.EqualValues(t, 0, regCount.Load(), "nothing is uploaded")
				assert.Empty(t, out.OutBuf.String())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantPassword(s), got.password)

			var auth []string
			for _, r := range s.Recorded() {
				a := r.Header.Get("Authorization")
				if a == "" {
					a = r.Header.Get("Job-Token")
				}
				auth = append(auth, a)
				assert.Equal(t, int(artifactcentral.DefaultDuration/time.Second), r.Body.ExpiresIn, "the token lives for one upload")
			}
			assert.Equal(t, tc.wantAuth, auth)
			if tc.wantStderr != "" {
				assert.Contains(t, out.ErrBuf.String(), tc.wantStderr)
			}
		})
	}
}

// corruptObject overwrites the loose object that name resolves to in the
// repository at dir, so git finds the name but cannot read the object.
func corruptObject(t *testing.T, dir, name string) string {
	t.Helper()
	cmd := exec.Command("git", "rev-parse", name)
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	sha := strings.TrimSpace(string(out))
	file := filepath.Join(dir, ".git", "objects", sha[:2], sha[2:])
	require.NoError(t, os.Chmod(file, 0o600))
	require.NoError(t, os.WriteFile(file, []byte("corrupt"), 0o600))
	return sha
}

// TestPublish_GitFailures pins that only a missing name counts as absent: a
// git failure is reported, never read as "no go.mod" or "not a commit".
func TestPublish_GitFailures(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		corrupt string
		args    string
		subdir  string
		wantErr string
	}{
		{name: "commit", files: map[string]string{"go.mod": goMod, "widget.go": "package widget\n"}, corrupt: "HEAD", wantErr: "git rev-parse"},
		{name: "go.mod with --module", files: map[string]string{"go.mod": goMod, "widget.go": "package widget\n"}, corrupt: "HEAD:go.mod", args: "--module example.com/Widget ", wantErr: "reading go.mod at "},
		{name: "parent go.mod of a /vN directory", files: map[string]string{"go.mod": "module example.com/w/v2\n\n// root\n", "v2/go.mod": "module example.com/w/v2\n", "v2/w.go": "package w\n"}, corrupt: "HEAD:go.mod", subdir: "v2", wantErr: "reading go.mod at "},
		{name: "vN go.mod below a /vN module", files: map[string]string{"go.mod": "module example.com/w/v2\n", "v2/go.mod": "module example.com/w/v2\n\n// nested\n", "w.go": "package w\n"}, corrupt: "HEAD:v2/go.mod", wantErr: "reading v2/go.mod at "},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := gitRepo(t, tc.files)
			sha := corruptObject(t, dir, tc.corrupt)
			var got upload
			r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))

			version := "v1.2.0"
			if strings.Contains(tc.files["go.mod"], "/v2") {
				version = "v2.0.0"
			}
			_, err := r.exec(tc.args + "--go --registry " + r.registryURL + " --version " + version + " " + filepath.Join(dir, tc.subdir))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.Contains(t, err.Error(), sha, "git's stderr, which names the object, is kept")
			assert.NotContains(t, err.Error(), "does not name a commit")
			assert.NotContains(t, err.Error(), "has no")
			assert.EqualValues(t, 0, r.regCount.Load(), "nothing is uploaded")
		})
	}
}

// TestPublish_Hostname pins that --hostname picks both the instance the
// token comes from and the host settings the upload uses.
func TestPublish_Hostname(t *testing.T) {
	tokenexchangetest.ClearJobEnv(t)
	const other = "other.example.com"
	token := tokenexchangetest.MakeJWT(t, jwt.RegisteredClaims{Issuer: "https://gitlab.example.com", Subject: "gid://gitlab/User/1", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))})
	var body tokenexchangetest.WireRequest
	tokenSrv, _ := tokenexchangetest.NewTokenExchangeServer(t, token, &body)

	var got upload
	regSrv := httptest.NewTLSServer(fakeRegistry(t, http.StatusCreated, "", &got))
	t.Cleanup(regSrv.Close)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: regSrv.Certificate().Raw}), 0o600))
	// Only the --hostname host trusts the registry's certificate.
	cfg := config.NewFromString("---\nhosts:\n  " + other + ":\n    ca_cert: " + caFile + "\n")

	var hosts []string
	apiClient := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tokenexchangetest.NewTestClient(t, tokenSrv.URL)))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false,
		cmdtest.WithConfig(cfg),
		cmdtest.WithApiClientFunc(func(host string) (*api.Client, error) {
			hosts = append(hosts, host)
			return apiClient, nil
		}),
	)

	_, err := exec("--go --hostname " + other + " --registry " + regSrv.URL + registry + " --version v1.2.0 " + moduleDir(t, goMod))
	require.NoError(t, err)
	assert.Equal(t, []string{other}, hosts)
	assert.Equal(t, token, got.password)
}

// TestPublish_SHA256Repository pins that the temporary repository the zip is
// built from uses the object format of the user's repository.
func TestPublish_SHA256Repository(t *testing.T) {
	// gitRepo sets up the git environment; the repository is then replaced.
	dir := moduleDir(t, goMod)
	require.NoError(t, os.RemoveAll(filepath.Join(dir, ".git")))
	runGit(t, dir, "init", "-q", "--object-format=sha256")
	commit(t, dir, map[string]string{"go.mod": goMod, "widget.go": "package widget\n"})
	var got upload
	r := setup(t, fakeRegistry(t, http.StatusCreated, "", &got))

	_, err := r.exec("--go --registry " + r.registryURL + " --version v1.2.0 " + dir)
	require.NoError(t, err)
	assert.Contains(t, got.entries, "example.com/Widget@v1.2.0/widget.go")
}
