//go:build !integration

package pm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// pnpmCase is one precedence case with the proxy pnpm 10, 11 and 12 use for
// it, in that order. A zero upstreamProxy means pnpm has none beyond its
// environment defaults.
type pnpmCase struct {
	name  string
	files map[string]string
	env   []string
	want  [3]upstreamProxy
}

func same(u upstreamProxy) [3]upstreamProxy { return [3]upstreamProxy{u, u, u} }

// The expectations were observed with pnpm 10.34.9, 11.28.9 and 12.16.1
// installing a package through logging proxies.
var pnpmCases = []pnpmCase{
	{
		name: "npm_config_* applies only to pnpm 10",
		env:  []string{"npm_config_https_proxy=http://p1:1"},
		want: [3]upstreamProxy{{Source: "npm_config_https_proxy", URL: "http://p1:1"}},
	},
	{
		name: "PNPM_CONFIG_* applies from pnpm 11",
		env:  []string{"PNPM_CONFIG_HTTPS_PROXY=http://p1:1"},
		want: [3]upstreamProxy{
			{},
			{Source: "PNPM_CONFIG_HTTPS_PROXY", URL: "http://p1:1"},
			{Source: "PNPM_CONFIG_HTTPS_PROXY", URL: "http://p1:1"},
		},
	},
	{
		name: "PNPM_CONFIG_* variables are read in one case only",
		env:  []string{"pnpm_config_HTTPS_PROXY=http://p1:1", "HTTPS_PROXY=http://p2:2"},
		want: same(upstreamProxy{Source: "HTTPS_PROXY", URL: "http://p2:2"}),
	},
	{
		name: "pnpm 12 reads HTTPS_PROXY before https_proxy",
		env:  []string{"https_proxy=http://p1:1", "HTTPS_PROXY=http://p2:2"},
		want: [3]upstreamProxy{
			{Source: "https_proxy", URL: "http://p1:1"},
			{Source: "https_proxy", URL: "http://p1:1"},
			{Source: "HTTPS_PROXY", URL: "http://p2:2"},
		},
	},
	{
		name: "an empty proxy variable hides the other spelling",
		env:  []string{"HTTPS_PROXY=", "https_proxy=http://p1:1"},
		want: [3]upstreamProxy{
			{Source: "https_proxy", URL: "http://p1:1"},
			{Source: "https_proxy", URL: "http://p1:1"},
			{Source: "HTTPS_PROXY"},
		},
	},
}

func TestPnpmUpstreamProxyByVersion(t *testing.T) {
	t.Parallel()
	for i, major := range []int{10, 11, 12} {
		t.Run(fmt.Sprintf("pnpm %d", major), func(t *testing.T) {
			t.Parallel()
			cases := make([]configCase, 0, len(pnpmCases))
			for _, c := range pnpmCases {
				// The pin settles the version without running a pnpm binary.
				files := map[string]string{"proj/package.json": fmt.Sprintf(`{"packageManager": "pnpm@%d.0.0"}`, major)}
				maps.Copy(files, c.files)
				cases = append(cases, configCase{
					name:   c.name,
					files:  files,
					env:    c.env,
					want:   c.want[i],
					wantOK: c.want[i].Source != "",
				})
			}
			runConfigCases(t, Pnpm(), cases)
		})
	}
}

// pnpmVersionExecutor answers pnpm --dir <dir> --version with what version
// returns for dir and the command's environment.
type pnpmVersionExecutor func(dir string, env []string) (string, error)

func (pnpmVersionExecutor) LookPath(string) (string, error) { return "", exec.ErrNotFound }

func (f pnpmVersionExecutor) ExecWithIO(_ context.Context, _ string, args, env []string, _ io.Reader, stdout, _ io.Writer) error {
	if len(args) != 3 || args[0] != "--dir" || args[2] != "--version" {
		return fmt.Errorf("unexpected pnpm arguments %q", args)
	}
	version, err := f(args[1], env)
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, version+"\n")
	return err
}

func pnpmReports(version string) pnpmVersionExecutor {
	return func(string, []string) (string, error) { return version, nil }
}

func TestPnpmUpstreamProxyFollowsTheVersionThatRuns(t *testing.T) {
	t.Parallel()
	pnpmBin := "tools/bin/pnpm"
	if runtime.GOOS == "windows" {
		pnpmBin += ".cmd"
	}
	files := func(more ...string) map[string]string {
		f := map[string]string{pnpmBin: ""}
		for i := 0; i+1 < len(more); i += 2 {
			f[more[i]] = more[i+1]
		}
		return f
	}
	// pnpm 10 reads npm_config_*, later versions PNPM_CONFIG_*.
	env := []string{"PATH=$ROOT/tools/bin", "PNPM_CONFIG_HTTPS_PROXY=http://pnpm:2", "npm_config_https_proxy=http://npm:1"}
	pnpm10 := upstreamProxy{Source: "npm_config_https_proxy", URL: "http://npm:1"}
	pnpm11 := upstreamProxy{Source: "PNPM_CONFIG_HTTPS_PROXY", URL: "http://pnpm:2"}
	runConfigCases(t, Pnpm(), []configCase{
		{
			name:   "the pnpm on PATH reports version 10",
			files:  files(),
			env:    env,
			exec:   pnpmReports("10.34.9"),
			want:   pnpm10,
			wantOK: true,
		},
		{
			name:   "the pnpm on PATH reports version 11",
			files:  files(),
			env:    env,
			exec:   pnpmReports("11.28.9"),
			want:   pnpm11,
			wantOK: true,
		},
		{
			name:  "pnpm reports the version for the run's directory",
			files: files(),
			env:   env,
			exec: pnpmVersionExecutor(func(dir string, _ []string) (string, error) {
				if filepath.Base(dir) == "proj" {
					return "10.0.0", nil
				}
				return "12.0.0", nil
			}),
			want:   pnpm10,
			wantOK: true,
		},
		{
			name:  "pnpm runs without downloading a release",
			files: files(),
			env:   env,
			exec: pnpmVersionExecutor(func(_ string, env []string) (string, error) {
				for _, offline := range []string{"COREPACK_ENABLE_NETWORK=0", "PNPM_CONFIG_OFFLINE=true", "npm_config_offline=true"} {
					if !slices.Contains(env, offline) {
						return "12.0.0", nil
					}
				}
				return "10.0.0", nil
			}),
			want:   pnpm10,
			wantOK: true,
		},
		{
			name:   "a packageManager pin wins over the pnpm on PATH",
			files:  files("proj/package.json", `{"packageManager": "pnpm@10.34.9+sha512.abc"}`),
			env:    env,
			exec:   pnpmReports("12.16.1"),
			want:   pnpm10,
			wantOK: true,
		},
		{
			name:   "--dir picks the pin of the directory pnpm switches to",
			files:  files("proj/package.json", `{"packageManager": "pnpm@12.16.1"}`, "proj/sub/package.json", `{"packageManager": "pnpm@10.34.9"}`),
			env:    env,
			args:   []string{"--dir", "sub", "install"},
			exec:   pnpmReports("12.16.1"),
			want:   pnpm10,
			wantOK: true,
		},
		{
			name:   "-C skips an older pin in the working directory",
			files:  files("proj/package.json", `{"packageManager": "pnpm@10.34.9"}`, "proj/sub/package.json", `{"packageManager": "pnpm@12.16.1"}`),
			env:    env,
			args:   []string{"-C", "sub", "install"},
			exec:   pnpmReports("10.34.9"),
			want:   pnpm11,
			wantOK: true,
		},
		{
			name:   "the oldest pnpm decides when pnpm may stay in the working directory",
			files:  files("proj/package.json", `{"packageManager": "pnpm@10.34.9"}`, "proj/sub/package.json", `{"packageManager": "pnpm@12.16.1"}`),
			env:    env,
			args:   []string{"install", "--dir", "sub"},
			exec:   pnpmReports("10.34.9"),
			want:   pnpm10,
			wantOK: true,
		},
		{
			name:  "a failing pnpm means the latest release line",
			files: files(),
			env:   env,
			exec: pnpmVersionExecutor(func(string, []string) (string, error) {
				return "", errors.New("exit status 1")
			}),
			want:   pnpm11,
			wantOK: true,
		},
		{
			name:   "no pnpm on PATH means the latest release line",
			files:  files(),
			env:    []string{"PNPM_CONFIG_HTTPS_PROXY=http://pnpm:2", "npm_config_https_proxy=http://npm:1"},
			exec:   pnpmReports("10.0.0"),
			want:   pnpm11,
			wantOK: true,
		},
	})
}
