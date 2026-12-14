package session

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// WrappersDir is the state directory's subdirectory for the wrappers that
// package-managers scope puts first on PATH.
const WrappersDir = "package-manager-wrappers"

// wrappedVars are the job variables every HTTP client or TLS library reads,
// not one package manager. In package-managers scope the job doesn't get them;
// only the wrapped managers' download commands do. NO_PROXY stays in the job,
// because managers that keep their own proxy variables, such as cargo, still
// need its additions. A runner's own HTTP(S)_PROXY also stays, so the job's
// requests to the hosts NO_PROXY adds skip the runner's proxy too.
var wrappedVars = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy",
	"SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE",
}

// wrapper is a package manager that reads only wrappedVars to reach and trust
// the proxy, so in package-managers scope a wrapper on PATH sets them for it.
type wrapper struct {
	// names are the executables the wrapper stands in for.
	names []string
	// runs are the subcommands that run the project's own code, which run
	// without wrappedVars. Any other subcommand gets them.
	runs []string
	// valueOptions are the options before the subcommand that take a value
	// as the next argument, so that value isn't read as the subcommand.
	valueOptions []string
}

var wrappers = []wrapper{
	{names: []string{"bundle", "bundler"}, runs: []string{"exec", "e", "ex", "exe", "console"}, valueOptions: []string{"-r", "--retry"}},
	{names: []string{"gem"}},
	{
		names: []string{"uv"}, runs: []string{"run"},
		valueOptions: []string{"--directory", "--project", "--config-file", "--cache-dir", "--color", "--allow-insecure-host", "--python-preference"},
	},
	{names: []string{"uvx"}},
	{names: []string{"twine"}},
	{names: []string{"poetry"}, runs: []string{"run", "shell"}, valueOptions: []string{"-C", "--directory", "-P", "--project"}},
	{names: []string{"pipenv"}, runs: []string{"run", "shell"}, valueOptions: []string{"--python", "--pypi-mirror"}},
	{
		// dotnet app.dll runs the app, after host options such as --roll-forward.
		names: []string{"dotnet"}, runs: []string{"run", "test", "watch", "exec", "vstest", "*.dll"},
		valueOptions: []string{"--additionalprobingpath", "--additional-deps", "--depsfile", "--fx-version", "--roll-forward", "--runtimeconfig"},
	},
}

// WrappedCommands lists the executables package-managers scope wraps.
func WrappedCommands() []string {
	var names []string
	for _, w := range wrappers {
		names = append(names, w.names...)
	}
	return names
}

// SplitWrapped separates wrappedVars from the rest of env, returning the rest
// first.
func SplitWrapped(env []string) ([]string, []string) {
	var job, wrapped []string
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		if slices.Contains(wrappedVars, k) {
			wrapped = append(wrapped, e)
		} else {
			job = append(job, e)
		}
	}
	return job, wrapped
}

// WriteWrappers replaces dir with one wrapper script for each executable in
// WrappedCommands. A wrapper runs the next executable of its name on PATH,
// with wrapped exported unless the subcommand runs the project's own code.
func WriteWrappers(dir string, wrapped []string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // other users in the job run the wrappers
		return err
	}
	for _, w := range wrappers {
		for _, name := range w.names {
			if err := writeShared(filepath.Join(dir, name), []byte(w.script(name, wrapped)), 0o755); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w wrapper) script(name string, wrapped []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "#!/bin/sh\n# Written by glab dependency-firewall job-proxy start. It runs %s with the job proxy's\n# proxy and CA variables, except for subcommands that run the project's own code.\n", name)
	b.WriteString("wrapper_dir=$(cd \"$(dirname \"$0\")\" && pwd -P)\n")
	b.WriteString("subcommand=\nskip_value=\nfor arg in \"$@\"; do\n")
	b.WriteString("  if [ -n \"$skip_value\" ]; then skip_value=; continue; fi\n")
	b.WriteString("  case \"$arg\" in\n    --) break ;;\n")
	if len(w.valueOptions) > 0 {
		fmt.Fprintf(&b, "    %s) skip_value=1 ;;\n", strings.Join(w.valueOptions, "|"))
	}
	// RubyGems binstubs take _VERSION_ as the first argument, as in
	// bundle _2.4.22_ exec.
	b.WriteString("    -*|_*_) ;;\n    *) subcommand=$arg; break ;;\n  esac\ndone\n")
	if len(w.runs) > 0 {
		fmt.Fprintf(&b, "case \"$subcommand\" in\n  %s) ;;\n  *)\n", strings.Join(w.runs, "|"))
	} else {
		b.WriteString("case \"$subcommand\" in\n  *)\n")
	}
	for _, e := range wrapped {
		k, v, _ := strings.Cut(e, "=")
		fmt.Fprintf(&b, "    export %s=%s\n", k, singleQuote(v))
	}
	b.WriteString("    ;;\nesac\n")
	fmt.Fprintf(&b, `set -f
old_ifs=$IFS
IFS=:
for path_dir in $PATH; do
  [ -n "$path_dir" ] || path_dir=.
  [ "$(cd "$path_dir" 2>/dev/null && pwd -P)" = "$wrapper_dir" ] && continue
  if [ -f "$path_dir/%[1]s" ] && [ -x "$path_dir/%[1]s" ]; then
    IFS=$old_ifs
    set +f
    exec "$path_dir/%[1]s" "$@"
  fi
done
echo "%[1]s: command not found (looked up by the Dependency Firewall wrapper $0)" >&2
exit 127
`, name)
	return b.String()
}
