// Package publish implements `glab artifact-central publish`, which uploads
// a package to a GitLab Artifact Central repository.
package publish

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"golang.org/x/mod/sumdb/dirhash"
	modzip "golang.org/x/mod/zip"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/api/artifactcentral"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

// basicAuthUser is the user name in the Basic credential. The registry reads
// only the password.
const basicAuthUser = "glab"

// maxResponseBody bounds how much of a registry response is read.
const maxResponseBody = 64 << 10

type options struct {
	io        *iostreams.IOStreams
	apiClient func(repoHost string) (*api.Client, error)
	// registryClient builds the client for the upload from the GitLab host's
	// settings: its proxy, CA and client certificate, but never its
	// skip_tls_verify, which was never meant for the registry.
	registryClient func(repoHost string) (*api.Client, error)
	// bareClient builds the client that presents the job's ID token.
	bareClient      func(repoHost string) (*api.Client, error)
	defaultHostname string

	goFormat           bool
	requireAttribution bool
	registry           string
	hostname           string
	version            string
	modulePath         string
	revision           string
	dir                string

	// registryURL is registry parsed by validate.
	registryURL *url.URL
}

// result is the registry's JSON answer to a successful publish.
type result struct {
	Module  string `json:"module"`
	Version string `json:"version"`
	ZipH1   string `json:"zip_h1"`
	ModH1   string `json:"mod_h1"`
}

// source is the commit a module zip is built from.
type source struct {
	// root is the repository's top-level directory.
	root string
	// subdir is the module directory relative to root, in slash form with a
	// trailing slash, or empty for a module at the root.
	subdir string
	// commit is the full commit ID the revision resolves to.
	commit string
}

// problem is the part of an RFC 9457 problem+json body the command reads.
type problem struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

// NewCmd returns the `glab artifact-central publish` command.
func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:        f.IO(),
		apiClient: f.ApiClient,
		registryClient: func(repoHost string) (*api.Client, error) {
			if repoHost == "" {
				repoHost = f.DefaultHostname()
			}
			return api.NewClientFromConfig(repoHost, f.Config(), false, f.BuildInfo().UserAgent(), api.WithoutAuthentication(), api.WithVerifiedTLS(), api.WithHTTPDebugWriter(f.HTTPDebugWriter()))
		},
		bareClient: func(repoHost string) (*api.Client, error) {
			return artifactcentral.NewBareClient(repoHost, f.Config(), f.BuildInfo().UserAgent(), api.WithHTTPDebugWriter(f.HTTPDebugWriter()))
		},
		defaultHostname: f.DefaultHostname(),
	}

	cmd := &cobra.Command{
		Use:   "publish --go --registry <url> --version <version> [--module <path>] [--revision <rev>] [<directory>]",
		Short: "Publish a package to GitLab Artifact Central. (EXPERIMENTAL)",
		Long: heredoc.Docf(`
			With %[1]s--go%[1]s, the command builds a Go module zip and uploads it to the Go repository at %[1]s--registry%[1]s. %[1]s<directory>%[1]s, the current directory by default, must be in a Git repository. The zip holds the module's files as committed at %[1]s--revision%[1]s, %[1]sHEAD%[1]s by default, built with the same rules as the go command, so its hash matches the one the go command computes for that commit. Like the go command, it ignores the %[1]sexport-ignore%[1]s and %[1]sexport-subst%[1]s Git attributes. Untracked and ignored files, and uncommitted changes, are never published. Subdirectories with their own %[1]sgo.mod%[1]s and vendored packages are left out. A module in a subdirectory gets the repository's root %[1]sLICENSE%[1]s when it has none of its own.

			The module path comes from the committed %[1]sgo.mod%[1]s. Pass %[1]s--module%[1]s to check it, or to name a module at the repository root that has no %[1]sgo.mod%[1]s. Like the go command, the command refuses a module without a %[1]sgo.mod%[1]s in a subdirectory or with a major version suffix such as %[1]s/v2%[1]s, a %[1]s+incompatible%[1]s version of a module with a %[1]sgo.mod%[1]s, and a %[1]s/vN%[1]s module whose directory and %[1]svN%[1]s subdirectory both have a %[1]sgo.mod%[1]s.

			The command prints the two %[1]sgo.sum%[1]s lines the registry returns on %[1]sstdout%[1]s, and its status on %[1]sstderr%[1]s, so the output can be appended to %[1]sgo.sum%[1]s. It fails if their hashes differ from the ones it computed. Publishing a version again with the same content succeeds. Publishing it with different content fails.

			The command gets its token like %[1]sglab artifact-central get-token%[1]s: in a CI/CD job it uses %[1]sARTIFACT_CENTRAL_TOKEN%[1]s or %[1]sARTIFACT_CENTRAL_ID_TOKEN%[1]s when set, and otherwise exchanges your GitLab credential. To fail instead of uploading with a token without build attribution, pass %[1]s--require-build-attribution%[1]s or set %[1]sARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION%[1]s to %[1]strue%[1]s.

			The command requires a GitLab Enterprise Edition (EE) instance on GitLab 19.4 or later.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			# Publish the module in the current directory as v1.2.0
			glab artifact-central publish --go --registry https://ar.example.com/acme/go/modules --version v1.2.0

			# Publish the module in the tools subdirectory from a pipeline for the tag tools/v1.2.0
			glab artifact-central publish --go --registry https://ar.example.com/acme/go/modules --version "${CI_COMMIT_TAG#tools/}" ./tools
		`),
		Args: cobra.MaximumNArgs(1),
		Annotations: map[string]string{
			mcpannotations.Destructive: "true",
			"help:environment": heredoc.Doc(`
				ARTIFACT_CENTRAL_TOKEN: the token the GitLab Artifact Central CI/CD template exports. When it is valid, publish uploads with it and exchanges nothing.
				ARTIFACT_CENTRAL_ID_TOKEN: the job's CI/CD ID token, presented to the CI_SERVER_URL instance to exchange for a token with build attribution.
				ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION: when set to "true", has the same effect as --require-build-attribution. Any value other than "true" or "false" is an error.
				CI_SERVER_URL: the job's GitLab instance. The only instance that receives the ID token, and the default host when ARTIFACT_CENTRAL_ID_TOKEN or ARTIFACT_CENTRAL_TOKEN is set.
				CI_SERVER_TLS_CA_FILE: a CA bundle trusted for the ID token exchange, in addition to the system certificates, when the host has no ca_cert configured.
				CI_JOB_TOKEN: exchanged for a token when the ID token exchange fails and build attribution isn't required.
			`),
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.complete(args)
			if err := opts.validate(); err != nil {
				return err
			}
			return opts.run(cmd.Context())
		},
	}

	fl := cmd.Flags()
	fl.BoolVar(&opts.goFormat, "go", false, "Publish a Go module.")
	cobra.CheckErr(cmd.MarkFlagRequired("go"))
	fl.StringVar(&opts.registry, "registry", "", "Repository URL. Must use https.")
	cobra.CheckErr(cmd.MarkFlagRequired("registry"))
	fl.StringVar(&opts.version, "version", "", "Version to publish, a canonical semantic version such as v1.2.0. Pseudo-versions are refused.")
	cobra.CheckErr(cmd.MarkFlagRequired("version"))
	fl.StringVar(&opts.modulePath, "module", "", "Module path. Defaults to the module path in go.mod, and must match it. Required for a module at the repository root without a go.mod.")
	fl.StringVar(&opts.revision, "revision", "HEAD", "Git revision to build the zip from, such as a tag or commit.")
	fl.StringVar(&opts.hostname, "hostname", "", "GitLab hostname to request the token from. Defaults to the configured GitLab instance, or to the host of CI_SERVER_URL in a CI/CD job with ARTIFACT_CENTRAL_ID_TOKEN or ARTIFACT_CENTRAL_TOKEN set.")
	fl.BoolVar(&opts.requireAttribution, "require-build-attribution", false, "Fail instead of uploading with a token without build attribution. Also enabled by ARTIFACT_CENTRAL_REQUIRE_BUILD_ATTRIBUTION=true.")

	return cmd
}

// complete sets the inputs the command takes from its arguments.
func (o *options) complete(args []string) {
	o.dir = "."
	if len(args) == 1 {
		o.dir = args[0]
	}
}

func (o *options) validate() error {
	if !o.goFormat {
		return &cmdutils.FlagError{Err: errors.New("specify the package format: --go")}
	}
	if o.hostname != "" {
		if err := glinstance.HostnameValidator(o.hostname); err != nil {
			return &cmdutils.FlagError{Err: fmt.Errorf("error parsing --hostname: %w", err)}
		}
	}
	u, err := url.Parse(o.registry)
	if err != nil || u.Host == "" {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must be a URL with a scheme and host, for example https://registry.example.com (got %q)", o.registry)}
	}
	if u.Scheme != "https" {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --registry: must be an https URL (got %q); glab sends the token only over HTTPS", o.registry)}
	}
	o.registryURL = u
	if o.version == "" || module.CanonicalVersion(o.version) != o.version {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --version %q: must be a canonical semantic version such as v1.2.0", o.version)}
	}
	// The go command checks a pseudo-version's timestamp and commit hash
	// against the commit it names; publish does not, so it refuses them.
	if module.IsPseudoVersion(o.version) {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --version %q: pseudo-versions are not published; tag the commit and publish a release version", o.version)}
	}
	// A revision starting with "-" would reach git as an option.
	if o.revision == "" || strings.HasPrefix(o.revision, "-") {
		return &cmdutils.FlagError{Err: fmt.Errorf("invalid --revision %q", o.revision)}
	}
	if o.modulePath != "" {
		if err := module.Check(o.modulePath, o.version); err != nil {
			return &cmdutils.FlagError{Err: fmt.Errorf("invalid --module: %w", err)}
		}
	}
	return nil
}

func (o *options) run(ctx context.Context) error {
	src, err := o.locate(ctx)
	if err != nil {
		return err
	}
	m, goMod, err := o.readModule(ctx, src)
	if err != nil {
		return err
	}
	// git diff exits 1 when the module directory differs from HEAD, and 128 when git fails.
	if o.revision == "HEAD" {
		if _, err := git(ctx, src.root, "diff", "--quiet", "HEAD", "--", path.Join(".", src.subdir)); err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				return err
			}
			o.io.LogErrorf("%s %s has uncommitted changes. They are not published: the zip holds commit %s.\n", o.io.Color().WarnIcon(), o.dir, src.commit)
		}
	}

	zipFile, err := os.CreateTemp("", "glab-go-module-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(zipFile.Name())
	defer zipFile.Close()
	repo, err := archiveRepo(ctx, src.root)
	if err != nil {
		return err
	}
	defer os.RemoveAll(repo)
	if err := modzip.CreateFromVCS(zipFile, m, repo, src.commit, src.subdir); err != nil {
		return err
	}
	if err := checkZipGoMod(zipFile.Name(), m, goMod); err != nil {
		return err
	}
	zipH1, err := dirhash.HashZip(zipFile.Name(), dirhash.Hash1)
	if err != nil {
		return err
	}
	modH1, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(goMod)), nil
	})
	if err != nil {
		return err
	}
	if _, err := zipFile.Seek(0, io.SeekStart); err != nil {
		return err
	}

	host := o.hostname
	if host == "" {
		host = artifactcentral.DefaultHostname(o.defaultHostname)
	}
	registryClient, err := o.registryClient(host)
	if err != nil {
		return err
	}
	// The token is needed for this one upload, so it asks for the default
	// lifetime rather than the job's timeout.
	out, err := artifactcentral.Obtain(ctx, artifactcentral.Options{
		BareClient:         func() (*api.Client, error) { return o.bareClient(host) },
		Legacy:             func() (*api.Client, error) { return o.apiClient(host) },
		LegacyDuration:     artifactcentral.DefaultDuration,
		Duration:           artifactcentral.DefaultDuration,
		DurationSet:        true,
		RequireAttribution: o.requireAttribution,
		Warn: func(msg string) {
			o.io.LogErrorf("%s %s\n", o.io.Color().WarnIcon(), msg)
		},
	})
	if err != nil {
		return fmt.Errorf("failed to get Artifact Central token: %w", err)
	}
	token := out.Result

	// CreateFromVCS succeeded, so m passed module.Check and escapes.
	escPath, _ := module.EscapePath(m.Path)
	escVersion, _ := module.EscapeVersion(m.Version)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, o.registryURL.JoinPath(escPath, "@v", escVersion+".zip").String(), zipFile)
	if err != nil {
		return err
	}
	zipInfo, err := zipFile.Stat()
	if err != nil {
		return err
	}
	// A proxy in front of the registry may need the size up front; a file body is otherwise sent chunked.
	req.ContentLength = zipInfo.Size()
	req.SetBasicAuth(basicAuthUser, token.Token)
	req.Header.Set("Content-Type", "application/zip")
	resp, err := registryClient.HTTPClient().Do(req)
	if err != nil {
		return fmt.Errorf("failed to upload %s@%s: %w", m.Path, m.Version, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return responseError(resp, m)
	}
	var res result
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBody)).Decode(&res); err != nil {
		return fmt.Errorf("the registry stored %s@%s (%d), but its answer is unreadable, so its hashes are unknown: %w. Versions cannot change; the local hashes are zip %s, go.mod %s", m.Path, m.Version, resp.StatusCode, err, zipH1, modH1)
	}
	if res.ZipH1 == "" || res.ModH1 == "" {
		return fmt.Errorf("the registry answered %d for %s@%s, but its answer has no hashes, so glab cannot check them: check that --registry is the URL of a Go repository. The local hashes are zip %s, go.mod %s", resp.StatusCode, m.Path, m.Version, zipH1, modH1)
	}
	if res.ZipH1 != zipH1 || res.ModH1 != modH1 {
		return fmt.Errorf("the registry stored %s@%s (%d), but its hashes differ from the local ones: zip %s, go.mod %s; local zip %s, go.mod %s. Versions cannot change, so publishing it again gives the same result", m.Path, m.Version, resp.StatusCode, res.ZipH1, res.ModH1, zipH1, modH1)
	}

	if resp.StatusCode == http.StatusCreated {
		o.io.LogErrorf("%s Published %s@%s.\n", o.io.Color().GreenCheck(), m.Path, m.Version)
	} else {
		o.io.LogErrorf("%s %s@%s was already published with the same content.\n", o.io.Color().GreenCheck(), m.Path, m.Version)
	}
	_, err = fmt.Fprintf(o.io.StdOut, "%s %s %s\n%s %s/go.mod %s\n", m.Path, m.Version, res.ZipH1, m.Path, m.Version, res.ModH1) //nolint:forbidigo // go.sum lines
	return err
}

// locate finds the repository and module subdirectory of o.dir, and the
// commit o.revision names.
func (o *options) locate(ctx context.Context) (source, error) {
	out, err := git(ctx, o.dir, "rev-parse", "--show-toplevel", "--show-prefix")
	if err != nil {
		return source{}, fmt.Errorf("could not find the Git repository of %s, and publish --go builds the zip from a Git commit: %w", o.dir, err)
	}
	root, prefix, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\n")
	commit, err := git(ctx, root, "rev-parse", "--verify", "--quiet", o.revision+"^{commit}")
	if isNotFound(err) {
		return source{}, fmt.Errorf("--revision %q does not name a commit in %s", o.revision, root)
	}
	if err != nil {
		return source{}, err
	}
	return source{root: root, subdir: prefix, commit: strings.TrimSpace(commit)}, nil
}

// readModule returns the module to publish and the go.mod content its mod_h1
// is computed over: the committed go.mod, or, without one, the file the
// registry synthesizes.
func (o *options) readModule(ctx context.Context, src source) (module.Version, string, error) {
	goModPath := path.Join(src.subdir, "go.mod")
	goMod, hasGoMod, err := readBlob(ctx, src.root, src.commit, goModPath)
	if err != nil {
		return module.Version{}, "", err
	}
	if !hasGoMod {
		if o.modulePath == "" {
			if src.subdir != "" {
				return module.Version{}, "", fmt.Errorf("commit %s has no %s: a module in a subdirectory needs a committed go.mod; pass the module's directory, or commit its go.mod", src.commit, goModPath)
			}
			return module.Version{}, "", fmt.Errorf("commit %s has no %s: pass --module to name the module", src.commit, goModPath)
		}
		goMod = "module " + o.modulePath + "\n"
	} else {
		modPath := modfile.ModulePath([]byte(goMod))
		if o.modulePath != "" && o.modulePath != modPath {
			return module.Version{}, "", fmt.Errorf("--module %q does not match the module path %q in %s", o.modulePath, modPath, goModPath)
		}
		o.modulePath = modPath
	}
	m := module.Version{Path: o.modulePath, Version: o.version}
	if err := checkLayout(ctx, src, m, hasGoMod); err != nil {
		return module.Version{}, "", err
	}
	return m, goMod, nil
}

// checkLayout refuses a module that the go command refuses when it fetches m
// from the repository at src.commit, in codeRepo.convert and codeRepo.findDir
// of cmd/go/internal/modfetch. It assumes that, as the go command requires,
// the module path ends in the path of src.subdir below the repository.
func checkLayout(ctx context.Context, src source, m module.Version, hasGoMod bool) error {
	if err := module.Check(m.Path, m.Version); err != nil {
		return err
	}
	_, pathMajor, _ := module.SplitPathVersion(m.Path)
	if base, ok := strings.CutSuffix(m.Version, "+incompatible"); ok {
		if module.MatchPathMajor(base, pathMajor) {
			return fmt.Errorf("invalid --version %s: +incompatible is only for major version v2 or later of a module path without a major version suffix; publish %s", m.Version, base)
		}
		if hasGoMod {
			return fmt.Errorf("invalid --version %s: the go command refuses +incompatible for a module with a go.mod; publish it as %s/%s with --version %s", m.Version, m.Path, semver.Major(base), base)
		}
	}
	if !hasGoMod && (src.subdir != "" || strings.HasPrefix(pathMajor, "/")) {
		return fmt.Errorf("commit %s has no %s: the go command requires a go.mod for a module in a subdirectory or with a major version suffix; commit one with the line \"module %s\"", src.commit, path.Join(src.subdir, "go.mod"), m.Path)
	}
	if !strings.HasPrefix(pathMajor, "/") {
		return nil
	}
	// A /vN module is either the go.mod of its directory or of its vN
	// subdirectory, never both.
	dir := strings.TrimSuffix(src.subdir, "/")
	if path.Base(dir) == pathMajor[1:] {
		parent := path.Join(path.Dir(dir), "go.mod")
		parentMod, ok, err := readBlob(ctx, src.root, src.commit, parent)
		if err != nil {
			return err
		}
		if ok {
			if _, major, ok := module.SplitPathVersion(modfile.ModulePath([]byte(parentMod))); ok && major != "" && major[1:] == pathMajor[1:] {
				return fmt.Errorf("commit %s has %s and %s, both with a %s module path, so the go command refuses both: change the module path in %s", src.commit, parent, path.Join(src.subdir, "go.mod"), pathMajor, parent)
			}
		}
		return nil
	}
	nested := path.Join(dir, pathMajor[1:], "go.mod")
	if _, ok, err := readBlob(ctx, src.root, src.commit, nested); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("commit %s has %s, and the go command refuses a %s module whose %s subdirectory has a go.mod: remove that go.mod", src.commit, nested, pathMajor, pathMajor[1:])
	}
	return nil
}

// readBlob returns the file name in commit, and false when the commit has no
// such file. Any other git failure, such as a safe.directory refusal or a
// corrupt object, is an error.
func readBlob(ctx context.Context, root, commit, name string) (string, bool, error) {
	_, err := git(ctx, root, "rev-parse", "--verify", "--quiet", commit+":"+name)
	if isNotFound(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading %s at %s: %w", name, commit, err)
	}
	content, err := git(ctx, root, "cat-file", "blob", commit+":"+name)
	if err != nil {
		return "", false, fmt.Errorf("reading %s at %s: %w", name, commit, err)
	}
	return content, true, nil
}

// isNotFound reports whether err is git rev-parse --verify --quiet exiting
// with 1, which it does only when the name does not resolve.
func isNotFound(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1
}

// checkZipGoMod refuses a zip whose go.mod differs from the committed one,
// such as one an eol=crlf attribute converted. The registry computes mod_h1
// over the zip's go.mod and the go command over the committed one, so they
// would never match.
func checkZipGoMod(name string, m module.Version, goMod string) error {
	zr, err := zip.OpenReader(name)
	if err != nil {
		return err
	}
	defer zr.Close()
	f, err := zr.Open(m.Path + "@" + m.Version + "/go.mod")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	if string(data) != goMod {
		return fmt.Errorf("the zip's go.mod differs from the committed one, so the registry's go.mod hash would not match the go command's; check the Git attributes for go.mod, such as eol=crlf or text")
	}
	return nil
}

// archiveRepo returns a temporary repository that reads the objects of the
// repository at root, with export-ignore and export-subst turned off for git
// archive. The go command turns them off the same way, in ensureGitAttributes
// of cmd/go/internal/modfetch/codehost, so both build the same zip.
func archiveRepo(ctx context.Context, root string) (_ string, err error) {
	out, err := git(ctx, root, "rev-parse", "--path-format=absolute", "--git-path", "objects", "--show-object-format")
	if err != nil {
		return "", err
	}
	objects, format, _ := strings.Cut(strings.TrimSuffix(out, "\n"), "\n")
	dir, err := os.MkdirTemp("", "glab-go-module-*")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()
	if _, err := git(ctx, dir, "init", "--quiet", "--template=", "--object-format="+format); err != nil {
		return "", err
	}
	gitDir := filepath.Join(dir, ".git")
	for name, content := range map[string]string{
		"objects/info/alternates": objects + "\n",
		"info/attributes":         "* -export-subst -export-ignore\n",
	} {
		p := filepath.Join(gitDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// git runs git in dir and returns its stdout.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// responseError turns a failed publish response into an error. The registry
// answers 401 without a body and every other error as problem+json.
func responseError(resp *http.Response, m module.Version) error {
	var p problem
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxResponseBody)).Decode(&p)
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("the registry refused the token (401): check that --hostname is the GitLab instance this registry trusts")
	case http.StatusNotFound, http.StatusForbidden:
		// Other codes, such as namespace_suspended, carry their reason in
		// Detail.
		if p.Code != "" && p.Code != "forbidden" && p.Code != "not_found" {
			break
		}
		return fmt.Errorf("the registry refused the upload (%s): the repository does not exist, is not a Go repository, or you lack permission to publish to it", strings.TrimSpace(fmt.Sprintf("%d %s", resp.StatusCode, p.Code)))
	case http.StatusConflict:
		return fmt.Errorf("%s@%s is already published with different content: versions cannot change, so publish a new version", m.Path, m.Version)
	}
	msg := fmt.Sprintf("the registry refused %s@%s (%d", m.Path, m.Version, resp.StatusCode)
	if p.Code != "" {
		msg += " " + p.Code
	}
	msg += ")"
	if p.Detail != "" {
		msg += ": " + p.Detail
	}
	return errors.New(msg)
}
