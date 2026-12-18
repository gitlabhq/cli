//go:build !integration

package main

import (
	"bytes"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"
	"go.uber.org/goleak"
	"go.uber.org/mock/gomock"

	"gitlab.com/gitlab-org/cli/internal/commands"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// Test started when the test binary is started
// and calls the main function
func TestGlab(t *testing.T) {
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
	keyring.MockInit()
	t.Cleanup(keyring.MockInit)
	main()
}

func TestGlabExitCodes(t *testing.T) {
	const childEnv = "GLAB_TEST_EXIT_CODES_CHILD"
	if os.Getenv(childEnv) == "1" {
		// The child runs the real entry point so os.Exit can end the process.
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		os.Exit(0)
	}

	testBinary, err := os.Executable()
	require.NoError(t, err)

	for _, tt := range []struct {
		name       string
		args       []string
		exitCode   int
		wantStdout string
		wantStderr string
		silent     bool
		// config is written to the child's config.yml when set.
		config string
	}{
		{
			name:       "success",
			args:       []string{"version"},
			wantStdout: "glab ",
		},
		{
			name:     "silent error",
			args:     []string{"auth", "git-credential", "store"},
			exitCode: 1,
			silent:   true,
		},
		{
			name:       "ordinary error",
			args:       []string{"alias", "delete", "unknown-test-alias"},
			exitCode:   1,
			wantStderr: "no such alias",
		},
		{
			name:       "the policy hook with a configuration glab cannot read",
			args:       []string{"minder", "policy", "pre-tool-use"},
			config:     "hosts: [\n",
			exitCode:   1,
			wantStderr: "failed to read configuration",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configDir := t.TempDir()
			if tt.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.yml"), []byte(tt.config), 0o600))
			}
			args := append([]string{"-test.run=^TestGlabExitCodes$", "--"}, tt.args...)
			cmd := exec.CommandContext(t.Context(), testBinary, args...)
			cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
				key, _, _ := strings.Cut(entry, "=")
				switch strings.ToUpper(key) {
				case "DEBUG", "NO_PROMPT", "FORCE_HYPERLINKS", "GLAB_DEBUG":
					return true
				default:
					return false
				}
			})
			cmd.Env = append(cmd.Env,
				childEnv+"=1",
				"GLAB_CONFIG_DIR="+configDir,
				"GLAB_CHECK_UPDATE=false",
				"GLAB_SEND_TELEMETRY=false",
				"NO_COLOR=1",
			)

			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()

			if tt.exitCode == 0 {
				require.NoError(t, err, stderr.String())
			} else {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				assert.Equal(t, tt.exitCode, exitErr.ExitCode(), stderr.String())
			}
			if tt.silent {
				assert.Empty(t, stdout.String())
				assert.Empty(t, stderr.String())
			}
			if tt.wantStdout != "" {
				assert.Contains(t, stdout.String(), tt.wantStdout)
			}
			if tt.wantStderr != "" {
				assert.Contains(t, stderr.String(), tt.wantStderr)
			}
		})
	}
}

func TestMain(m *testing.M) {
	// Telemetry caches instance versions in ~/.cache/glab-cli. The
	// TestGlabExitCodes child exits before cleanup, so it uses its parent's
	// isolated directories and only its own GLAB_CONFIG_DIR.
	cleanup := func() {}
	if os.Getenv("GLAB_TEST_EXIT_CODES_CHILD") != "1" {
		cleanup = cmdtest.IsolateConfig()
	}
	goleak.VerifyTestMain(m,
		goleak.IgnoreTopFunction("internal/poll.runtime_pollWait"), // HTTP keep-alive connections
		goleak.Cleanup(func(code int) {
			cleanup()
			os.Exit(code)
		}),
	)
}

func TestMain_isUpdateCheckEnabled(t *testing.T) {
	tests := []struct {
		name           string
		envValue       string
		config         config.Config
		expectedResult bool
		description    string
	}{
		{
			name:           "env var enabled true",
			envValue:       "true",
			config:         config.NewFromString(""),
			expectedResult: true,
			description:    "GLAB_CHECK_UPDATE=true should return true",
		},
		{
			name:           "env var enabled 1",
			envValue:       "1",
			config:         config.NewFromString(""),
			expectedResult: true,
			description:    "GLAB_CHECK_UPDATE=1 should return true",
		},
		{
			name:           "env var disabled false",
			envValue:       "false",
			config:         config.NewFromString(""),
			expectedResult: false,
			description:    "GLAB_CHECK_UPDATE=false should return false",
		},
		{
			name:           "env var disabled 0",
			envValue:       "0",
			config:         config.NewFromString(""),
			expectedResult: false,
			description:    "GLAB_CHECK_UPDATE=0 should return false",
		},
		{
			name:           "config enabled true",
			envValue:       "",
			config:         config.NewFromString("check_update: true"),
			expectedResult: true,
			description:    "check_update=true in config should return true",
		},
		{
			name:           "config enabled 1",
			envValue:       "",
			config:         config.NewFromString("check_update: 1"),
			expectedResult: true,
			description:    "check_update=1 in config should return true",
		},
		{
			name:           "config disabled false",
			envValue:       "",
			config:         config.NewFromString("check_update: false"),
			expectedResult: false,
			description:    "check_update=false in config should return false",
		},
		{
			name:           "config disabled 0",
			envValue:       "",
			config:         config.NewFromString("check_update: 0"),
			expectedResult: false,
			description:    "check_update=0 in config should return false",
		},
		{
			name:           "env var overrides config",
			envValue:       "false",
			config:         config.NewFromString("check_update: true"),
			expectedResult: false,
			description:    "Environment variable should take precedence over config",
		},
		{
			name:           "default when no config",
			envValue:       "",
			config:         config.NewFromString(""),
			expectedResult: true,
			description:    "Should default to true when no config is set",
		},
		{
			name:           "invalid config value returns false",
			envValue:       "",
			config:         config.NewFromString("check_update: invalid"),
			expectedResult: false,
			description:    "Invalid config value should return false (strconv.ParseBool zero value)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Set environment variable if specified
			if tt.envValue != "" {
				t.Setenv("GLAB_CHECK_UPDATE", tt.envValue)
			} else {
				cmdtest.UnsetEnv(t, "GLAB_CHECK_UPDATE")
			}

			ios, _, _, _ := cmdtest.TestIOStreams()
			factory := cmdtest.NewTestFactory(ios, cmdtest.WithConfig(tt.config))

			result := isUpdateCheckEnabled(factory)

			assert.Equal(t, tt.expectedResult, result, tt.description)
		})
	}
}

func TestMain_configureHyperlinks(t *testing.T) {
	tests := []struct {
		name        string
		envValue    string
		envName     string
		config      config.Config
		expected    string
		description string
	}{
		{
			name:        "config unset, no env",
			config:      config.NewFromString(""),
			expected:    "never",
			description: "configureHyperlinks should not override the IOStreams default when config and env are unset",
		},
		{
			name:        "config=true, no env",
			config:      config.NewFromString("display_hyperlinks: true"),
			expected:    "auto",
			description: "display_hyperlinks=true should map to auto (TTY-only)",
		},
		{
			name:        "config=false, no env",
			config:      config.NewFromString("display_hyperlinks: false"),
			expected:    "never",
			description: "display_hyperlinks=false should map to never",
		},
		{
			name:        "FORCE_HYPERLINKS=1, config unset",
			envName:     "FORCE_HYPERLINKS",
			envValue:    "1",
			config:      config.NewFromString(""),
			expected:    "always",
			description: "FORCE_HYPERLINKS=1 should force always when config is unset",
		},
		{
			name:        "FORCE_HYPERLINKS=1, config=false",
			envName:     "FORCE_HYPERLINKS",
			envValue:    "1",
			config:      config.NewFromString("display_hyperlinks: false"),
			expected:    "always",
			description: "FORCE_HYPERLINKS=1 should override display_hyperlinks=false",
		},
		{
			name:        "FORCE_HYPERLINKS=0, config unset",
			envName:     "FORCE_HYPERLINKS",
			envValue:    "0",
			config:      config.NewFromString(""),
			expected:    "never",
			description: "a falsy FORCE_HYPERLINKS should fall through to the config check, leaving the IOStreams default in place",
		},
		{
			name:        "FORCE_HYPERLINKS=0, config=false",
			envName:     "FORCE_HYPERLINKS",
			envValue:    "0",
			config:      config.NewFromString("display_hyperlinks: false"),
			expected:    "never",
			description: "a falsy FORCE_HYPERLINKS should fall through and let display_hyperlinks=false win",
		},
		{
			name:        "GLAB_FORCE_HYPERLINKS=1, config=false",
			envName:     "GLAB_FORCE_HYPERLINKS",
			envValue:    "1",
			config:      config.NewFromString("display_hyperlinks: false"),
			expected:    "always",
			description: "GLAB_FORCE_HYPERLINKS=1 should override display_hyperlinks=false",
		},
		{
			name:        "GLAB_FORCE_HYPERLINKS=0, config=false",
			envName:     "GLAB_FORCE_HYPERLINKS",
			envValue:    "0",
			config:      config.NewFromString("display_hyperlinks: false"),
			expected:    "never",
			description: "a falsy GLAB_FORCE_HYPERLINKS should fall through and let display_hyperlinks=false win",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear both env vars first so each subtest is hermetic regardless
			// of the surrounding shell environment.
			t.Setenv("FORCE_HYPERLINKS", "")
			t.Setenv("GLAB_FORCE_HYPERLINKS", "")
			os.Unsetenv("FORCE_HYPERLINKS")
			os.Unsetenv("GLAB_FORCE_HYPERLINKS")

			if tt.envName != "" {
				t.Setenv(tt.envName, tt.envValue)
			}

			ios, _, _, _ := cmdtest.TestIOStreams()
			configureHyperlinks(ios, tt.config)

			assert.Equal(t, tt.expected, ios.DisplayHyperlinks(), tt.description)
		})
	}
}

func TestPreprocessCommandLinks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		displayHyperlinks string
		isTTY             bool
		input             string
		expected          string
	}{
		{
			name:              "shows the URL when output is not a terminal",
			displayHyperlinks: "auto",
			input:             "See [docs](https://example.com).",
			expected:          "See docs (https://example.com).",
		},
		{
			name:              "shows the URL when hyperlinks are turned off",
			displayHyperlinks: "never",
			isTTY:             true,
			input:             "See [docs](https://example.com).",
			expected:          "See docs (https://example.com).",
		},
		{
			name:              "does not repeat a URL used as the link text",
			displayHyperlinks: "never",
			input:             "See [https://example.com](https://example.com).",
			expected:          "See https://example.com.",
		},
		{
			name:              "emits a hyperlink in a terminal",
			displayHyperlinks: "auto",
			isTTY:             true,
			input:             "See [docs](https://example.com).",
			expected:          "See \x1b]8;;https://example.com\x1b\\docs\x1b]8;;\x1b\\.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			io := iostreams.New(
				iostreams.WithStdout(&bytes.Buffer{}, tt.isTTY),
				iostreams.WithDisplayHyperLinks(tt.displayHyperlinks),
			)
			sub := &cobra.Command{Use: "sub", Long: tt.input, Example: tt.input}
			root := &cobra.Command{Use: "root"}
			root.AddCommand(sub)

			preprocessCommandLinks(root, io)

			assert.Equal(t, tt.expected, sub.Long)
			assert.Equal(t, tt.expected, sub.Example)
		})
	}
}

func TestMain_configureColorMode(t *testing.T) {
	tests := []struct {
		name        string
		envValue    string
		config      config.Config
		expected    iostreams.ColorMode
		description string
	}{
		{
			name:        "config unset, no env",
			config:      config.NewFromString(""),
			expected:    iostreams.ColorModeAuto,
			description: "the color key's schema default (auto) applies when nothing is set",
		},
		{
			name:        "config=never",
			config:      config.NewFromString("color: never"),
			expected:    iostreams.ColorModeNever,
			description: "color: never should force color off",
		},
		{
			name:        "config=always",
			config:      config.NewFromString("color: always"),
			expected:    iostreams.ColorModeAlways,
			description: "color: always should force color on",
		},
		{
			name:        "GLAB_COLOR=never, config=always",
			envValue:    "never",
			config:      config.NewFromString("color: always"),
			expected:    iostreams.ColorModeNever,
			description: "GLAB_COLOR should take precedence over the config file, per the color key's declared EnvVars",
		},
		{
			name:        "config=bogus falls back to auto",
			config:      config.NewFromString("color: bogus"),
			expected:    iostreams.ColorModeAuto,
			description: "an unrecognized color value should fall back to auto rather than failing the command",
		},
		{
			name:        "config=truecolor (a removed depth value) falls back to auto",
			config:      config.NewFromString("color: truecolor"),
			expected:    iostreams.ColorModeAuto,
			description: "color only takes whether values; color: truecolor falls back to auto",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GLAB_COLOR", "")
			os.Unsetenv("GLAB_COLOR")
			if tt.envValue != "" {
				t.Setenv("GLAB_COLOR", tt.envValue)
			}

			ios, _, _, _ := cmdtest.TestIOStreams()
			configureColorMode(ios, tt.config)

			assert.Equal(t, tt.expected, ios.ColorMode(), tt.description)
		})
	}
}

// An unrecognized color value falls back to auto and is logged under
// GLAB_DEBUG; an unset value logs nothing.
func TestMain_configureColorMode_LogsUnrecognizedValue(t *testing.T) {
	t.Setenv("GLAB_DEBUG", "true")
	t.Setenv("GLAB_COLOR", "")
	os.Unsetenv("GLAB_COLOR")

	var logOutput bytes.Buffer
	log.SetOutput(&logOutput)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	ios, _, _, _ := cmdtest.TestIOStreams()
	configureColorMode(ios, config.NewFromString("color: bogus"))

	assert.Contains(t, logOutput.String(), "bogus", "an unrecognized color value should be logged via internal/dbg, not eaten silently")

	logOutput.Reset()
	ios2, _, _, _ := cmdtest.TestIOStreams()
	configureColorMode(ios2, config.NewFromString(""))
	assert.Empty(t, logOutput.String(), "an unset color value is not an error and must not log anything")
}

func TestFangColorEnv_Apply(t *testing.T) {
	tests := []struct {
		name         string
		mode         iostreams.ColorMode
		noColor      string
		cliForce     string
		wantNoColor  string
		wantCLIForce string
	}{
		{name: "never disables color for fang", mode: iostreams.ColorModeNever, wantNoColor: "1"},
		{name: "never drops CLICOLOR_FORCE, which wins on a non-TTY", mode: iostreams.ColorModeNever, cliForce: "1", wantNoColor: "1"},
		{name: "always forces color for fang", mode: iostreams.ColorModeAlways, wantCLIForce: "1"},
		{name: "always overrides NO_COLOR", mode: iostreams.ColorModeAlways, noColor: "1", wantCLIForce: "1"},
		{name: "auto leaves the environment alone", mode: iostreams.ColorModeAuto, noColor: "1", cliForce: "0", wantNoColor: "1", wantCLIForce: "0"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setColorEnv(t, tt.noColor, tt.cliForce)

			newFangColorEnv(tt.mode).apply()

			gotNoColor, hasNoColor := os.LookupEnv("NO_COLOR")
			gotForce, hasForce := os.LookupEnv("CLICOLOR_FORCE")
			assert.Equal(t, tt.wantNoColor != "", hasNoColor)
			assert.Equal(t, tt.wantNoColor, gotNoColor)
			assert.Equal(t, tt.wantCLIForce != "", hasForce)
			assert.Equal(t, tt.wantCLIForce, gotForce)
		})
	}
}

func TestFangColorEnv_RestoreBringsBackTheOriginalEnvironment(t *testing.T) {
	setColorEnv(t, "yes", "")

	e := newFangColorEnv(iostreams.ColorModeAlways)
	e.apply()
	e.restore()

	got, ok := os.LookupEnv("NO_COLOR")
	assert.True(t, ok)
	assert.Equal(t, "yes", got)
	_, ok = os.LookupEnv("CLICOLOR_FORCE")
	assert.False(t, ok, "a variable that was unset stays unset")
}

// Children that glab starts (git, pagers, editors, alias shells) must not
// inherit the variables meant for fang's rendering.
func TestScopeColorEnvToFang_CommandsRunWithTheOriginalEnvironment(t *testing.T) {
	setColorEnv(t, "", "")

	var duringRun, duringRunE []string
	root := &cobra.Command{Use: "glab"}
	root.AddCommand(&cobra.Command{Use: "run", Run: func(*cobra.Command, []string) { duringRun = colorEnvSnapshot() }})
	nested := &cobra.Command{Use: "group"}
	nested.AddCommand(&cobra.Command{Use: "rune", RunE: func(*cobra.Command, []string) error {
		duringRunE = colorEnvSnapshot()
		return errors.New("boom")
	}})
	root.AddCommand(nested)

	e := newFangColorEnv(iostreams.ColorModeAlways)
	e.apply()
	scopeColorEnvToFang(root, e)

	root.SetArgs([]string{"run"})
	require.NoError(t, root.Execute())
	assert.Empty(t, duringRun, "Run sees the original environment")
	assert.Equal(t, []string{"CLICOLOR_FORCE=1"}, colorEnvSnapshot(), "fang's error rendering sees the exported value again afterwards")

	root.SetArgs([]string{"group", "rune"})
	root.SilenceErrors, root.SilenceUsage = true, true
	require.Error(t, root.Execute())
	assert.Empty(t, duringRunE, "nested RunE sees the original environment")
	assert.Equal(t, []string{"CLICOLOR_FORCE=1"}, colorEnvSnapshot(), "re-applied even when the command fails")
}

func setColorEnv(t *testing.T, noColor, cliForce string) {
	t.Helper()
	t.Setenv("NO_COLOR", noColor)
	t.Setenv("CLICOLOR_FORCE", cliForce)
	if noColor == "" {
		os.Unsetenv("NO_COLOR")
	}
	if cliForce == "" {
		os.Unsetenv("CLICOLOR_FORCE")
	}
}

func colorEnvSnapshot() []string {
	var out []string
	for _, k := range []string{"NO_COLOR", "CLICOLOR_FORCE"} {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

func TestMain_configureGlamourStyle(t *testing.T) {
	tests := []struct {
		name          string
		config        config.Config
		env           map[string]string
		expectedCalls int
	}{
		{name: "config unset probes the terminal", config: config.NewFromString(""), expectedCalls: 1},
		{name: "config=auto probes the terminal", config: config.NewFromString("glamour_style: auto"), expectedCalls: 1},
		{name: "config=dark skips the probe", config: config.NewFromString("glamour_style: dark"), expectedCalls: 0},
		{name: "config=light skips the probe", config: config.NewFromString("glamour_style: light"), expectedCalls: 0},
		{name: "GLAB_GLAMOUR_STYLE=dark skips the probe", config: config.NewFromString(""), env: map[string]string{"GLAB_GLAMOUR_STYLE": "dark"}, expectedCalls: 0},
		{name: "GLAMOUR_STYLE=light skips the probe", config: config.NewFromString(""), env: map[string]string{"GLAMOUR_STYLE": "light"}, expectedCalls: 0},
		{name: "GLAB_GLAMOUR_STYLE=auto overrides config=dark", config: config.NewFromString("glamour_style: dark"), env: map[string]string{"GLAB_GLAMOUR_STYLE": "auto"}, expectedCalls: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GLAB_GLAMOUR_STYLE", "")
			t.Setenv("GLAMOUR_STYLE", "")
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			calls := 0

			ios, _, _, _ := cmdtest.TestIOStreams(
				cmdtest.WithTestIOStreamsAsTTY(true),
				iostreams.WithColorEnabled(true),
				iostreams.WithBackgroundDetector(func() bool { calls++; return true }),
			)
			configureGlamourStyle(ios, tt.config)
			ios.Color()

			assert.Equal(t, tt.expectedCalls, calls)
		})
	}
}

func Test_runMinderSetup(t *testing.T) {
	glab, err := os.Executable()
	require.NoError(t, err)
	mExec := cmdtest.NewMockExecutor(gomock.NewController(t))
	mExec.EXPECT().
		ExecWithIO(gomock.Any(), glab, []string{"minder", "setup", "--agents", "codex,cursor"}, nil, os.Stdin, os.Stderr, os.Stderr).
		Return(nil)

	require.NoError(t, runMinderSetup(t.Context(), mExec, []string{"codex", "cursor"}))
}

func Test_privilegesElevated(t *testing.T) {
	tests := []struct {
		name                 string
		uid, euid, gid, egid int
		want                 bool
	}{
		{name: "regular user", uid: 1000, euid: 1000, gid: 1000, egid: 1000},
		{name: "root", uid: 0, euid: 0, gid: 0, egid: 0},
		{name: "windows", uid: -1, euid: -1, gid: -1, egid: -1},
		{name: "setuid root", uid: 1000, euid: 0, gid: 1000, egid: 1000, want: true},
		{name: "setuid other user", uid: 1000, euid: 1001, gid: 1000, egid: 1000, want: true},
		{name: "setgid", uid: 1000, euid: 1000, gid: 1000, egid: 0, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, privilegesElevated(tt.uid, tt.euid, tt.gid, tt.egid))
		})
	}
}

func Test_machineInvoked(t *testing.T) {
	newRoot := func() *cobra.Command {
		root := &cobra.Command{Use: "glab"}
		auth := &cobra.Command{Use: "auth"}
		mr := &cobra.Command{Use: "mr"}
		minder := &cobra.Command{Use: "minder"}
		ac := &cobra.Command{Use: "artifact-central", Aliases: []string{"ac"}}
		ar := &cobra.Command{Use: "artifact-registry", Aliases: []string{"ar"}, Hidden: true}
		root.AddCommand(auth, mr, minder, ac, ar, &cobra.Command{Use: "completion"})
		auth.AddCommand(&cobra.Command{Use: "git-credential"}, &cobra.Command{Use: "credential-helper"}, &cobra.Command{Use: "login"})
		ac.AddCommand(&cobra.Command{Use: "go-auth"}, &cobra.Command{Use: "get-token"})
		ar.AddCommand(&cobra.Command{Use: "go-auth"}, &cobra.Command{Use: "get-token"})
		mr.AddCommand(&cobra.Command{Use: "list"})
		minder.AddCommand(&cobra.Command{Use: "setup-prompt-check"}, &cobra.Command{Use: "setup"})
		return root
	}
	tests := []struct {
		args []string
		want bool
	}{
		{args: []string{"auth", "git-credential", "get"}, want: true},
		{args: []string{"auth", "credential-helper"}, want: true},
		{args: []string{"completion", "-s", "zsh"}, want: true},
		{args: []string{"minder", "setup-prompt-check", "/work"}, want: true},
		{args: []string{"artifact-registry", "go-auth", "--registry", "https://ar.example.com"}, want: true},
		{args: []string{"artifact-central", "go-auth", "--registry", "https://ar.example.com"}, want: true},
		{args: []string{"ac", "go-auth", "--registry", "https://ar.example.com"}, want: true},
		{args: []string{"ar", "go-auth", "--registry", "https://ar.example.com"}, want: true},
		{args: []string{"ac", "get-token"}},
		{args: []string{"ar", "get-token"}},
		{args: []string{"minder", "setup"}},
		{args: []string{"auth", "login"}},
		{args: []string{"mr", "list"}},
		{args: []string{"no-such-command"}},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			assert.Equal(t, tt.want, machineInvoked(newRoot(), tt.args))
		})
	}
}

// Test_machineInvoked_goAuth mounts the real command tree, so renaming the
// group fails here until telemetrySkippedCommands follows the new path.
func Test_machineInvoked_goAuth(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	root := commands.NewCmdRoot(cmdtest.NewTestFactory(ios))

	var paths []string
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if cmd.Name() == "go-auth" {
			paths = append(paths, cmd.CommandPath())
		}
		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(root)
	require.NotEmpty(t, paths)

	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			assert.True(t, machineInvoked(root, strings.Fields(path)[1:]))
		})
	}
}

// Test_machineInvoked_sessionHooks mounts the real command tree, so that the
// session hooks and headers helper skip the update check under either name.
func Test_machineInvoked_sessionHooks(t *testing.T) {
	ios, _, _, _ := cmdtest.TestIOStreams()
	root := commands.NewCmdRoot(cmdtest.NewTestFactory(ios))

	for _, path := range []string{"minder session attribution-headers", "minder session start", "minder session end", "govern session attribution-headers", "govern session start", "govern session end"} {
		t.Run(path, func(t *testing.T) {
			assert.True(t, machineInvoked(root, strings.Fields(path)), "Claude Code waits for its hooks")
		})
	}
}

func TestMain_configError(t *testing.T) {
	for _, name := range []string{"minder", "govern"} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			code := configError([]string{name, "session", "attribution-headers"}, &stdout, &stderr, errors.New("config.yml requires 600"))
			assert.Equal(t, 0, code, "Claude Code reads the headers, not an exit code")
			assert.Equal(t, "{}\n", stdout.String())
			assert.Contains(t, stderr.String(), "config.yml requires 600")

			stdout.Reset()
			assert.Equal(t, 1, configError([]string{name, "session", "start"}, &stdout, &stderr, errors.New("bad")))
			assert.Empty(t, stdout.String())
		})
	}
}
