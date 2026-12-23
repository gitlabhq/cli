//go:build !integration

package login

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"git.sr.ht/~timofurrer/ugh"
	"github.com/google/shlex"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zalando/go-keyring"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

// currentUserFactoryOption stubs the username lookup that a token login makes
// after storing the token.
func currentUserFactoryOption(t *testing.T) cmdtest.FactoryOption {
	t.Helper()

	tc := gitlabtesting.NewTestClient(t)
	tc.MockUsers.EXPECT().
		CurrentUser(gomock.Any()).
		Return(&gitlab.User{Username: "john_smith"}, nil, nil).
		AnyTimes()

	return cmdtest.WithApiClient(cmdtest.NewTestApiClient(t, nil, "", "gitlab.com", api.WithGitLabClient(tc.Client)))
}

func TestMain(m *testing.M) {
	cmdtest.InitTest(m, "auth_login_test")
}

func Test_NewCmdLogin(t *testing.T) {
	tests := []struct {
		name     string
		cli      string
		stdin    string
		wants    LoginOptions
		stdinTTY bool
		wantsErr bool
		err      string
	}{
		{
			name:  "nontty, stdin",
			stdin: "abc123\n",
			cli:   "--stdin",
			wants: LoginOptions{
				Hostname: "gitlab.com",
				Token:    "abc123",
			},
		},
		{
			name:  "tty, stdin",
			stdin: "def456",
			cli:   "--stdin",
			wants: LoginOptions{
				Hostname: "gitlab.com",
				Token:    "def456",
			},
			stdinTTY: true,
		},
		{
			name:     "tty, stdin, empty token",
			stdin:    "  \n",
			cli:      "--stdin",
			stdinTTY: true,
			wantsErr: true,
			err:      "'--stdin' received an empty token",
		},
		{
			name: "nontty, hostname",
			cli:  "--hostname salsa.debian.org --token dummy-token",
			wants: LoginOptions{
				Hostname: "salsa.debian.org",
				Token:    "dummy-token",
			},
			stdinTTY: false,
		},
		{
			name: "nontty",
			cli:  "--token dummy-token",
			wants: LoginOptions{
				Hostname: "gitlab.com",
				Token:    "dummy-token",
			},
			stdinTTY: false,
		},
		{
			name:  "nontty, stdin, hostname",
			cli:   "--hostname db.org --stdin",
			stdin: "abc123\n",
			wants: LoginOptions{
				Hostname: "db.org",
				Token:    "abc123",
			},
		},
		{
			name:  "tty, stdin, hostname",
			stdin: "gli789",
			cli:   "--stdin --hostname gl.io",
			wants: LoginOptions{
				Hostname: "gl.io",
				Token:    "gli789",
			},
			stdinTTY: true,
		},
		{
			name: "non-interactive hostname, token, api-host",
			cli:  "--hostname gl.io --token foo --api-host api.gitlab.com",
			wants: LoginOptions{
				Hostname: "gl.io",
				Token:    "foo",
				ApiHost:  "api.gitlab.com",
			},
		},
		{
			name: "non-interactive hostname, token, api-host, api-protocol, git-protocol",
			cli:  "--hostname gl.io --token foo --api-host gl.io:3443 --api-protocol https --git-protocol ssh",
			wants: LoginOptions{
				Hostname:    "gl.io",
				Token:       "foo",
				ApiHost:     "gl.io:3443",
				ApiProtocol: "https",
				GitProtocol: "ssh",
			},
		},
		{
			name:  "non-interactive hostname, api-host, api-protocol, git-protocol with stdin token",
			cli:   "--hostname gl.io --api-host gl.io:3443 --api-protocol https --git-protocol ssh --stdin",
			stdin: "gli789",
			wants: LoginOptions{
				Hostname:    "gl.io",
				Token:       "gli789",
				ApiHost:     "gl.io:3443",
				ApiProtocol: "https",
				GitProtocol: "ssh",
			},
			stdinTTY: true,
		},
		{
			name: "api-host with token",
			cli:  "--hostname gl.io --api-host api.gitlab.com --token foo",
			wants: LoginOptions{
				Hostname: "gl.io",
				Token:    "foo",
				ApiHost:  "api.gitlab.com",
			},
			stdinTTY: true,
		},
		{
			name: "api-protocol with token",
			cli:  "--hostname gl.io --api-protocol http --token foo",
			wants: LoginOptions{
				Hostname:    "gl.io",
				Token:       "foo",
				ApiProtocol: "http",
			},
			stdinTTY: true,
		},
		{
			name: "git-protocol with token",
			cli:  "--hostname gl.io --git-protocol ssh --token foo",
			wants: LoginOptions{
				Hostname:    "gl.io",
				Token:       "foo",
				GitProtocol: "ssh",
			},
			stdinTTY: true,
		},
		{
			name:     "web with token",
			cli:      "--hostname gl.io --web --token foo",
			wantsErr: true,
			err:      "none of the others can be",
		},
		{
			name:     "web with stdin",
			cli:      "--hostname gl.io --web --stdin",
			stdin:    "abc123\n",
			wantsErr: true,
			err:      "none of the others can be",
		},
		{
			name:     "web with job-token",
			cli:      "--hostname gl.io --web --job-token foo",
			wantsErr: true,
			err:      "none of the others can be",
		},
		{
			name:     "web with device",
			cli:      "--hostname gl.io --web --device",
			wantsErr: true,
			err:      "none of the others can be",
		},
		{
			name:     "device with token",
			cli:      "--hostname gl.io --device --token foo",
			wantsErr: true,
			err:      "none of the others can be",
		},
		{
			name:     "device with stdin",
			cli:      "--hostname gl.io --device --stdin",
			stdin:    "abc123\n",
			wantsErr: true,
			err:      "none of the others can be",
		},
		{
			name:     "device with job-token",
			cli:      "--hostname gl.io --device --job-token foo",
			wantsErr: true,
			err:      "none of the others can be",
		},
		// TODO: how to test survey
		//{
		//	name:     "tty, hostname",
		//	cli:      "--hostname local.dev",
		//	wants: LoginOptions{
		//		Hostname:    "local.dev",
		//		Token:       "",
		//		Interactive: true,
		//	},
		//	stdinTTY: true,
		// },
		//{
		//	name:     "tty",
		//	cli:      "",
		//	wants: LoginOptions{
		//		Hostname:    "",
		//		Token:       "",
		//		Interactive: true,
		//	},
		//	stdinTTY: true,
		// },
		{
			name:     "token and stdin",
			cli:      "--token xxxx --stdin",
			wantsErr: true,
			err:      "none of the others can be",
		},
		{
			name: "no keyring, token",
			cli:  "--token glpat-123",
			wants: LoginOptions{
				Hostname:   "gitlab.com",
				Token:      "glpat-123",
				UseKeyring: false,
			},
		},
		{
			name: "keyring, token",
			cli:  "--token glpat-123 --use-keyring",
			wants: LoginOptions{
				Hostname:   "gitlab.com",
				Token:      "glpat-123",
				UseKeyring: true,
			},
		},
		{
			name: "non-interactive hostname, jobToken, api-host",
			cli:  "--hostname gl.io --job-token foo --api-host api.gitlab.com",
			wants: LoginOptions{
				Hostname: "gl.io",
				JobToken: "foo",
				ApiHost:  "api.gitlab.com",
			},
		},
		{
			name: "non-interactive hostname, jobToken, api-host, api-protocol, git-protocol",
			cli:  "--hostname gl.io --job-token foo --api-host gl.io:3443 --api-protocol https --git-protocol ssh",
			wants: LoginOptions{
				Hostname:    "gl.io",
				JobToken:    "foo",
				ApiHost:     "gl.io:3443",
				ApiProtocol: "https",
				GitProtocol: "ssh",
			},
		},
		{
			name:     "stdin not a terminal, no flags",
			cli:      "",
			wantsErr: true,
			err:      "required when not running interactively",
		},
		{
			name: "container-registry-domains flag",
			cli:  "--hostname gl.io --token foo --container-registry-domains a.com,b.com",
			wants: LoginOptions{
				Hostname:                 "gl.io",
				Token:                    "foo",
				ContainerRegistryDomains: "a.com,b.com",
			},
		},
		{
			name: "ssh-hostname flag",
			cli:  "--hostname gl.io --token foo --ssh-hostname ssh.gl.io",
			wants: LoginOptions{
				Hostname:    "gl.io",
				Token:       "foo",
				SSHHostname: "ssh.gl.io",
			},
		},
		{
			name: "all new flags combined with token",
			cli:  "--hostname gl.io --token foo --ssh-hostname ssh.gl.io --container-registry-domains a.com,b.com --git-protocol ssh",
			wants: LoginOptions{
				Hostname:                 "gl.io",
				Token:                    "foo",
				SSHHostname:              "ssh.gl.io",
				ContainerRegistryDomains: "a.com,b.com",
				GitProtocol:              "ssh",
			},
		},
	}

	// Enable keyring mocking, so no changes are made to it accidentally and to prevent failing in some environments
	keyring.MockInit()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := t.TempDir()
			t.Setenv("GLAB_CONFIG_DIR", d)

			io, stdin, _, _ := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(true), iostreams.WithStdin(nil, tt.stdinTTY))
			f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))

			if tt.stdin != "" {
				stdin.WriteString(tt.stdin)
			}

			argv, err := shlex.Split(tt.cli)
			require.NoError(t, err)

			cmd := NewCmdLogin(f)
			// TODO cobra hack-around
			cmd.Flags().BoolP("help", "x", false, "")

			cmd.SetArgs(argv)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			_, err = cmd.ExecuteC()

			if tt.wantsErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.err)
				return
			}
			require.NoError(t, err)

			assert.Equal(t, tt.wants.Token, opts.Token)
			assert.Equal(t, tt.wants.JobToken, opts.JobToken)
			assert.Equal(t, tt.wants.Hostname, opts.Hostname)
			assert.Equal(t, tt.wants.Interactive, opts.Interactive)
			assert.Equal(t, tt.wants.ApiHost, opts.ApiHost)
			assert.Equal(t, tt.wants.ApiProtocol, opts.ApiProtocol)
			assert.Equal(t, tt.wants.GitProtocol, opts.GitProtocol)
			assert.Equal(t, tt.wants.WebLogin, opts.WebLogin)
			assert.Equal(t, tt.wants.DeviceLogin, opts.DeviceLogin)
			assert.Equal(t, tt.wants.SSHHostname, opts.SSHHostname)
			assert.Equal(t, tt.wants.ContainerRegistryDomains, opts.ContainerRegistryDomains)
		})
	}
}

func Test_hostnameValidator(t *testing.T) {
	t.Parallel()

	testMap := make(map[string]string)
	testMap["profclems"] = "glab"

	testCases := []struct {
		name     string
		hostname any
		expected string
	}{
		{
			name:     "valid",
			hostname: "localhost",
		},
		{
			name:     "valid-default-value",
			hostname: "gitlab.com",
		},
		{
			name:     "valid-external-instance-alpine",
			hostname: "gitlab.alpinelinux.org",
		},
		{
			name:     "valid-external-instance-freedesktop",
			hostname: "gitlab.freedesktop.org",
		},
		{
			name:     "valid-external-instance-gnome",
			hostname: "gitlab.gnome.org",
		},
		{
			name:     "valid-external-instance-debian",
			hostname: "salsa.debian.org",
		},
		{
			name:     "valid-external-instance-ip",
			hostname: "1.1.1.1",
		},
		{
			name:     "valid-external-instance-ip-with-port",
			hostname: "1.1.1.1:8080",
		},
		{
			name:     "empty",
			hostname: "",
			expected: "hostname cannot be empty",
		},
		{
			name:     "only whitespaces",
			hostname: " ",
			expected: "hostname cannot be empty",
		},
		{
			name:     "valid-hostname-slash",
			hostname: "localhost:9999/host",
		},
		{
			name:     "hostname-with-valid-port",
			hostname: "gitlab.mycompany.com:4000",
		},
		{
			name:     "hostname-with-invalid-port",
			hostname: "local:host",
			expected: `invalid hostname: parse "https://local:host": invalid port ":host" after host`,
		},
		{
			name:     "valid-hostname-with-path-and-dash",
			hostname: "internal.hostname.com/gitlab-licensed",
		},
	}
	for _, tC := range testCases {
		t.Run(tC.name, func(t *testing.T) {
			t.Parallel()

			err := hostnameValidator(tC.hostname)
			if tC.expected == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tC.expected)
			}
		})
	}
}

func Test_keyringLogin(t *testing.T) {
	keyring.MockInit()

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	token, err := keyring.Get("glab:gitlab.com:token", "")
	require.Error(t, err)
	assert.Empty(t, token)

	io, _, _, _ := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")

	cmd.SetArgs([]string{"--use-keyring", "--token", "glpat-1234"})

	_, err = cmd.ExecuteC()
	require.NoError(t, err)

	token, err = keyring.Get("glab:gitlab.com:token", "")
	require.NoError(t, err)
	assert.Equal(t, "glpat-1234", token)
}

func Test_defaultKeyringLogin(t *testing.T) {
	keyring.MockInit()
	// Exercise the non-CI default-keyring path even when the test suite runs
	// inside CI (where GITLAB_CI/CI would otherwise route storage to the file).
	t.Setenv("GITLAB_CI", "")
	t.Setenv("CI", "")

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	io, _, _, _ := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	cfg := config.NewBlankConfigInDir(d)
	f.ConfigStub = func() config.Config { return cfg }
	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")

	cmd.SetArgs([]string{"--token", "glpat-default"})

	_, err := cmd.ExecuteC()
	require.NoError(t, err)

	// With a keyring available, the token is stored there by default even
	// without passing --use-keyring.
	got, err := keyring.Get("glab:gitlab.com:token", "")
	require.NoError(t, err)
	assert.Equal(t, "glpat-default", got)

	// The config file records the preference and holds no plaintext token.
	useKeyring, _ := cfg.Get("gitlab.com", "use_keyring")
	assert.Equal(t, "true", useKeyring)
	data, err := os.ReadFile(filepath.Join(d, "config.yml"))
	require.NoError(t, err)
	assert.NotContains(t, string(data), "glpat-default")
}

func Test_insecureStorageLogin(t *testing.T) {
	keyring.MockInit()

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	io, _, _, _ := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	cfg := config.NewBlankConfigInDir(d)
	f.ConfigStub = func() config.Config { return cfg }
	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")

	cmd.SetArgs([]string{"--insecure-storage", "--token", "glpat-plain"})

	_, err := cmd.ExecuteC()
	require.NoError(t, err)

	// --insecure-storage keeps the token out of the keyring entirely.
	_, err = keyring.Get("glab:gitlab.com:token", "")
	require.Error(t, err)

	// The token is stored as plaintext in the config file.
	data, err := os.ReadFile(filepath.Join(d, "config.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "glpat-plain")
}

func Test_keyringUnavailableFallsBackToFile(t *testing.T) {
	keyring.MockInitWithError(errors.New("keyring unavailable"))
	t.Cleanup(keyring.MockInit)
	// Exercise the non-CI warning path. In CI the fallback is silent, so clear
	// GITLAB_CI/CI in case the suite itself runs inside CI.
	t.Setenv("GITLAB_CI", "")
	t.Setenv("CI", "")
	t.Setenv("SNAP_NAME", "")

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	io, _, _, stderr := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	cfg := config.NewBlankConfigInDir(d)
	f.ConfigStub = func() config.Config { return cfg }
	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")

	cmd.SetArgs([]string{"--token", "glpat-fallback"})

	_, err := cmd.ExecuteC()
	require.NoError(t, err)

	assert.Contains(t, stderr.String(), "The operating system keyring is unavailable. Storing credentials as plaintext in the configuration file.")
	assert.NotContains(t, stderr.String(), "sudo snap connect")
	data, err := os.ReadFile(filepath.Join(d, "config.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "glpat-fallback")
}

func Test_keyringUnavailableUnderSnapShowsConnectHint(t *testing.T) {
	keyring.MockInitWithError(errors.New("keyring unavailable"))
	t.Cleanup(keyring.MockInit)
	t.Setenv("GITLAB_CI", "")
	t.Setenv("CI", "")
	t.Setenv("SNAP_NAME", "glab")

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	io, _, _, stderr := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	cfg := config.NewBlankConfigInDir(d)
	f.ConfigStub = func() config.Config { return cfg }
	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")

	cmd.SetArgs([]string{"--token", "glpat-snap"})

	_, err := cmd.ExecuteC()
	require.NoError(t, err)

	assert.Contains(t, stderr.String(), "The operating system keyring is unavailable")
	assert.Contains(t, stderr.String(), "sudo snap connect glab:password-manager-service")
}

func Test_ciLoginDefaultsToFile(t *testing.T) {
	// A working keyring is available, but in CI we default to file storage
	// unless --use-keyring is passed explicitly.
	keyring.MockInit()
	t.Setenv("GITLAB_CI", "true")

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	io, _, _, _ := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	cfg := config.NewBlankConfigInDir(d)
	f.ConfigStub = func() config.Config { return cfg }
	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")

	cmd.SetArgs([]string{"--token", "glpat-ci"})

	_, err := cmd.ExecuteC()
	require.NoError(t, err)

	// Token is stored in the config file, not the keyring.
	_, err = keyring.Get("glab:gitlab.com:token", "")
	require.Error(t, err)
	data, err := os.ReadFile(filepath.Join(d, "config.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "glpat-ci")
}

func Test_ciLoginHonorsExplicitUseKeyring(t *testing.T) {
	keyring.MockInit()
	t.Setenv("GITLAB_CI", "true")

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	io, _, _, _ := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	cfg := config.NewBlankConfigInDir(d)
	f.ConfigStub = func() config.Config { return cfg }
	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")

	cmd.SetArgs([]string{"--use-keyring", "--token", "glpat-ci-explicit"})

	_, err := cmd.ExecuteC()
	require.NoError(t, err)

	// Explicit --use-keyring overrides the CI default and stores in the keyring.
	got, err := keyring.Get("glab:gitlab.com:token", "")
	require.NoError(t, err)
	assert.Equal(t, "glpat-ci-explicit", got)
}

func Test_useKeyringDeprecatedFallsBackToFileWhenUnavailable(t *testing.T) {
	keyring.MockInitWithError(errors.New("keyring unavailable"))
	t.Cleanup(keyring.MockInit)
	t.Setenv("GITLAB_CI", "")
	t.Setenv("CI", "")
	t.Setenv("SNAP_NAME", "")

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	io, _, _, stderr := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	cfg := config.NewBlankConfigInDir(d)
	f.ConfigStub = func() config.Config { return cfg }
	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")

	cmd.SetArgs([]string{"--use-keyring", "--token", "glpat-deprecated"})

	_, err := cmd.ExecuteC()

	// The deprecated --use-keyring no longer errors when the keyring is
	// unavailable; it warns and falls back to plaintext file storage like the
	// default does.
	require.NoError(t, err)
	assert.Contains(t, stderr.String(), "The operating system keyring is unavailable")
	data, err := os.ReadFile(filepath.Join(d, "config.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "glpat-deprecated")
}

func Test_tokenLogin_persistsUsername(t *testing.T) {
	keyring.MockInit()

	login := func(t *testing.T, cfg config.Config, opts ...cmdtest.FactoryOption) (*bytes.Buffer, error) {
		t.Helper()
		t.Setenv("GLAB_CONFIG_DIR", t.TempDir())

		io, _, _, stderr := cmdtest.TestIOStreams()
		cmd := NewCmdLogin(cmdtest.NewTestFactory(io, append([]cmdtest.FactoryOption{cmdtest.WithConfig(cfg)}, opts...)...))
		cmd.Flags().BoolP("help", "x", false, "")
		cmd.SetArgs([]string{"--hostname", "gitlab.com", "--token", "glpat-1234"})

		_, err := cmd.ExecuteC()
		return stderr, err
	}

	t.Run("records the account the token belongs to", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())

		stderr, err := login(t, cfg, currentUserFactoryOption(t))
		require.NoError(t, err)

		user, err := cfg.Get("gitlab.com", "user")
		require.NoError(t, err)
		assert.Equal(t, "john_smith", user)
		assert.Contains(t, stderr.String(), "Logged in as john_smith")
	})

	// The lookup is best-effort so that `--token` keeps working for scripted
	// and CI logins that cannot reach the API.
	t.Run("still stores the token when the lookup fails", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())

		tc := gitlabtesting.NewTestClient(t)
		tc.MockUsers.EXPECT().
			CurrentUser(gomock.Any()).
			Return(nil, nil, errors.New("no such host")).
			AnyTimes()
		apiClient := cmdtest.NewTestApiClient(t, nil, "", "gitlab.com", api.WithGitLabClient(tc.Client))

		stderr, err := login(t, cfg, cmdtest.WithApiClient(apiClient))
		require.NoError(t, err)

		token, err := cfg.Get("gitlab.com", "token")
		require.NoError(t, err)
		assert.Equal(t, "glpat-1234", token)

		user, err := cfg.Get("gitlab.com", "user")
		require.NoError(t, err)
		assert.Empty(t, user, "the credential helper falls back to a placeholder for this case")
		assert.Contains(t, stderr.String(), "Could not look up the username for this token")
	})
}

func Test_tokenLogin_persistsContainerRegistryDomains(t *testing.T) {
	for _, storageFlag := range []string{"--use-keyring", "--insecure-storage"} {
		for _, tt := range []struct {
			name  string
			saved string
			flag  string
			want  string
		}{
			{
				name: "explicit domains",
				flag: "registry.example.com,registry.example.com:5000",
				want: "registry.example.com,registry.example.com:5000",
			},
			{
				name:  "flag overrides saved domains",
				saved: "old.example.com",
				flag:  "registry.example.com",
				want:  "registry.example.com",
			},
			{
				name:  "preserves saved domains without flag",
				saved: "saved.example.com",
				want:  "saved.example.com",
			},
			{
				name: "defaults without flag",
				want: "gitlab.example.com,gitlab.example.com:443,registry.gitlab.example.com",
			},
		} {
			t.Run(storageFlag+"/"+tt.name, func(t *testing.T) {
				keyring.MockInit()
				dir := t.TempDir()
				t.Setenv("GLAB_CONFIG_DIR", dir)
				cfg := config.NewBlankConfigInDir(dir)
				if tt.saved != "" {
					require.NoError(t, cfg.Set("gitlab.example.com", "container_registry_domains", tt.saved))
				}

				exec := cmdtest.SetupCmdForTest(t, NewCmdLogin, false,
					cmdtest.WithConfig(cfg), currentUserFactoryOption(t))
				args := "--hostname gitlab.example.com --token test-token " + storageFlag
				if tt.flag != "" {
					args += " --container-registry-domains " + tt.flag
				}
				_, err := exec(args)
				require.NoError(t, err)

				data, err := os.ReadFile(filepath.Join(dir, "config.yml"))
				require.NoError(t, err)
				saved := config.NewFromString(string(data))
				domains, err := saved.Get("gitlab.example.com", "container_registry_domains")
				require.NoError(t, err)
				assert.Equal(t, tt.want, domains)
			})
		}
	}
}

func Test_tokenLogin_warnsWhenEnvTokenTakesPrecedence(t *testing.T) {
	keyring.MockInit()

	login := func(t *testing.T) *bytes.Buffer {
		t.Helper()
		t.Setenv("GLAB_CONFIG_DIR", t.TempDir())
		cfg := config.NewBlankConfigInDir(t.TempDir())

		io, _, _, stderr := cmdtest.TestIOStreams()
		cmd := NewCmdLogin(cmdtest.NewTestFactory(io, cmdtest.WithConfig(cfg), currentUserFactoryOption(t)))
		cmd.Flags().BoolP("help", "x", false, "")
		cmd.SetArgs([]string{"--hostname", "gitlab.com", "--token", "glpat-1234"})

		_, err := cmd.ExecuteC()
		require.NoError(t, err)
		return stderr
	}

	t.Run("warns and points at removing the variable", func(t *testing.T) {
		t.Setenv("GITLAB_TOKEN", "glpat-from-env")

		stderr := login(t)

		assert.Contains(t, stderr.String(), "The environment variable GITLAB_TOKEN is set and takes precedence")
		assert.Contains(t, stderr.String(), "Run type glab to find the source: an alias such as 'op plugin run -- glab' means a wrapper (for example, a 1Password shell plugin) is injecting it, which is expected and needs no action.")
		assert.Contains(t, stderr.String(), "remove it there so glab uses your stored credentials")
	})

	t.Run("stays quiet when no token environment variable is set", func(t *testing.T) {
		// Clear every env var that maps to the "token" key. Setting them to the
		// empty string is equivalent to unsetting them here: GetFromEnvWithSource
		// only treats a non-empty value as a source.
		for _, e := range config.EnvKeyEquivalence("token") {
			t.Setenv(e, "")
		}

		stderr := login(t)

		assert.NotContains(t, stderr.String(), "takes precedence")
	})
}

func Test_initialAPIHostname(t *testing.T) {
	t.Run("flag wins over saved value", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gl.io", "api_host", "saved.gl.io"))

		got := initialAPIHostname(cfg, "gl.io", "flag.gl.io")

		assert.Equal(t, "flag.gl.io", got)
	})

	t.Run("saved value wins over hostname when flag empty", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gl.io", "api_host", "saved.gl.io"))

		got := initialAPIHostname(cfg, "gl.io", "")

		assert.Equal(t, "saved.gl.io", got)
	})

	t.Run("falls back to hostname when nothing saved and flag empty", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())

		got := initialAPIHostname(cfg, "gl.io", "")

		assert.Equal(t, "gl.io", got)
	})
}

func Test_initialSSHHostname(t *testing.T) {
	t.Run("saved value is used", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gl.io", "ssh_host", "ssh.gl.io"))

		got := initialSSHHostname(cfg, "gl.io")

		assert.Equal(t, "ssh.gl.io", got)
	})

	t.Run("uses SSH host detected from git remotes when nothing saved", func(t *testing.T) {
		t.Chdir(t.TempDir())
		require.NoError(t, exec.Command("git", "init").Run())
		require.NoError(t, exec.Command("git", "remote", "add", "origin", "ssh://ssh.gl.io/owner/repo.git").Run())
		cfg := config.NewBlankConfigInDir(t.TempDir())

		got := initialSSHHostname(cfg, "gl.io")

		assert.Equal(t, "ssh.gl.io", got)
	})

	t.Run("falls back to hostname when nothing saved and no git detection", func(t *testing.T) {
		t.Chdir(t.TempDir())
		cfg := config.NewBlankConfigInDir(t.TempDir())

		got := initialSSHHostname(cfg, "gl.io")

		assert.Equal(t, "gl.io", got)
	})
}

func Test_initialContainerRegistryDomains(t *testing.T) {
	t.Run("saved value is used", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gitlab.com", "container_registry_domains", "my.custom.registry"))

		got := initialContainerRegistryDomains(cfg, "gitlab.com", "")

		assert.Equal(t, "my.custom.registry", got)
	})

	t.Run("falls back to hostname-derived default when nothing saved", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())

		got := initialContainerRegistryDomains(cfg, "gitlab.com", "")

		assert.Equal(t, "gitlab.com,gitlab.com:443,registry.gitlab.com", got)
	})

	t.Run("flag wins over the saved value", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gitlab.com", "container_registry_domains", "my.custom.registry"))

		got := initialContainerRegistryDomains(cfg, "gitlab.com", "none")

		assert.Equal(t, "none", got)
	})

	// A login that does not reach the prompt, which is every non-interactive
	// login, must not clear domains the host already has.
	t.Run("never resolves to empty", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("example.com", "container_registry_domains", "registry.example.com"))

		assert.Equal(t, "registry.example.com", initialContainerRegistryDomains(cfg, "example.com", ""))
		assert.Equal(t, defaultContainerRegistryDomainsString("other.example.com"),
			initialContainerRegistryDomains(cfg, "other.example.com", ""))
	})
}

func Test_persistProtocolFlags(t *testing.T) {
	t.Run("both flags set writes both keys lowercased", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())

		err := persistProtocolFlags(cfg, "gl.io", "SSH", "HTTPS")
		require.NoError(t, err)

		gitProto, _ := cfg.Get("gl.io", "git_protocol")
		assert.Equal(t, "ssh", gitProto)
		apiProto, _ := cfg.Get("gl.io", "api_protocol")
		assert.Equal(t, "https", apiProto)
	})

	t.Run("only git flag set leaves api untouched", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gl.io", "api_protocol", "http"))

		err := persistProtocolFlags(cfg, "gl.io", "ssh", "")
		require.NoError(t, err)

		gitProto, _ := cfg.Get("gl.io", "git_protocol")
		assert.Equal(t, "ssh", gitProto)
		apiProto, _ := cfg.Get("gl.io", "api_protocol")
		assert.Equal(t, "http", apiProto)
	})

	t.Run("only api flag set leaves git untouched", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gl.io", "git_protocol", "ssh"))

		err := persistProtocolFlags(cfg, "gl.io", "", "http")
		require.NoError(t, err)

		gitProto, _ := cfg.Get("gl.io", "git_protocol")
		assert.Equal(t, "ssh", gitProto)
		apiProto, _ := cfg.Get("gl.io", "api_protocol")
		assert.Equal(t, "http", apiProto)
	})

	t.Run("neither flag set leaves config untouched", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gl.io", "git_protocol", "ssh"))
		require.NoError(t, cfg.Set("gl.io", "api_protocol", "https"))

		err := persistProtocolFlags(cfg, "gl.io", "", "")
		require.NoError(t, err)

		gitProto, _ := cfg.Get("gl.io", "git_protocol")
		assert.Equal(t, "ssh", gitProto)
		apiProto, _ := cfg.Get("gl.io", "api_protocol")
		assert.Equal(t, "https", apiProto)
	})
}

func Test_getAccessTokenTip(t *testing.T) {
	const (
		current = "https://gitlab.example.com/-/user_settings/personal_access_tokens/legacy/new?scopes=api,write_repository"
		older   = "https://gitlab.example.com/-/user_settings/personal_access_tokens?scopes=api,write_repository"
	)

	tip := getAccessTokenTip("gitlab.example.com")

	assert.Contains(t, tip, "The minimum required scopes are 'api' and 'write_repository'.")
	assert.Contains(t, tip, current)
	assert.Contains(t, tip, older)
	assert.Less(t, strings.Index(tip, current), strings.Index(tip, older),
		"the URL for supported versions should come first")
}

// A non-interactive login with no --hostname used to fall back to the
// gitlab.com constant, storing credentials under the wrong host for anyone who
// had pointed glab at another instance with GITLAB_HOST.
func Test_nonInteractiveLoginDefaultsToTheResolvedHost(t *testing.T) {
	keyring.MockInit()

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)

	io, _, _, _ := cmdtest.TestIOStreams()
	f := cmdtest.NewTestFactory(io, currentUserFactoryOption(t))
	f.DefaultHostnameStub = "gitlab.example.com"
	cfg := config.NewBlankConfigInDir(d)
	f.ConfigStub = func() config.Config { return cfg }

	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")
	cmd.SetArgs([]string{"--job-token", "job-abc"})

	_, err := cmd.ExecuteC()
	require.NoError(t, err)

	got, err := cfg.Get("gitlab.example.com", "job_token")
	require.NoError(t, err)
	assert.Equal(t, "job-abc", got)

	onDefault, _ := cfg.Get("gitlab.com", "job_token")
	assert.Empty(t, onDefault, "credentials should not land on gitlab.com")
}

// loginRun stores use_keyring before the OAuth2 flow has a token, so the
// client for that flow must not depend on a stored token.
func Test_deviceLoginWithKeyringAndNoStoredToken(t *testing.T) {
	keyring.MockInit()
	t.Setenv("GITLAB_CI", "")
	t.Setenv("CI", "")
	t.Setenv("GITLAB_TOKEN", "")
	t.Setenv("GITLAB_ACCESS_TOKEN", "")
	t.Setenv("OAUTH_TOKEN", "")

	requests := make(chan string, 10)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Path
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(server.Close)
	hostname := strings.TrimPrefix(server.URL, "https://")

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)
	cfg := config.NewBlankConfigInDir(d)
	require.NoError(t, cfg.Set(hostname, "client_id", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"))
	require.NoError(t, cfg.Set(hostname, "skip_tls_verify", "true"))

	var debug bytes.Buffer
	exec := cmdtest.SetupCmdForTest(t, NewCmdLogin, false,
		cmdtest.WithConfig(cfg),
		cmdtest.WithHTTPDebugWriter(&debug),
		cmdtest.WithApiClientFunc(func(repoHost string) (*api.Client, error) {
			return api.NewClientFromConfig(repoHost, cfg, false, "test-agent")
		}),
	)

	_, err := exec("--hostname " + hostname + " --device")
	require.ErrorContains(t, err, "failed to start device authorization")
	require.Len(t, requests, 1)
	assert.Equal(t, "/oauth/authorize_device", <-requests)
	assert.Contains(t, debug.String(), "/oauth/authorize_device")

	useKeyring, _ := cfg.Get(hostname, "use_keyring")
	assert.Equal(t, "true", useKeyring)
}

// With stdout and stderr on a terminal but stdin not, a prompt could never be
// answered, so --device must skip the login prompts (such as the API hostname
// prompt for a self-managed host) and fail fast with the client_id hint.
func Test_deviceLoginWithoutStdinTTYDoesNotPrompt(t *testing.T) {
	keyring.MockInit()
	clearDefaultHostEnv(t)
	t.Setenv("GITLAB_CLIENT_ID", "")

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	t.Cleanup(server.Close)
	hostname := strings.TrimPrefix(server.URL, "https://")

	d := t.TempDir()
	t.Setenv("GLAB_CONFIG_DIR", d)
	cfg := config.NewBlankConfigInDir(d)
	require.NoError(t, cfg.Set(hostname, "skip_tls_verify", "true"))

	io, _, stdout, stderr := cmdtest.TestIOStreams(cmdtest.WithTestIOStreamsAsTTY(true), iostreams.WithStdin(nil, false))
	f := cmdtest.NewTestFactory(io, cmdtest.WithConfig(cfg), currentUserFactoryOption(t))

	cmd := NewCmdLogin(f)
	cmd.Flags().BoolP("help", "x", false, "")
	cmd.SetArgs([]string{"--hostname", hostname, "--device"})
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	_, err := cmd.ExecuteContextC(ctx)
	require.ErrorContains(t, err, "glab config set client_id")
	require.NoError(t, ctx.Err(), "login should fail fast instead of waiting on a prompt")
	assert.NotContains(t, stdout.String()+stderr.String(), "API hostname")
}

// clearDefaultHostEnv unsets what updateDefaultHost skips on, so a test does not
// inherit them from the developer's shell or the CI job running it.
func clearDefaultHostEnv(t *testing.T) {
	t.Helper()

	for _, e := range []string{"GITLAB_CI", "CI", "GITLAB_HOST", "GITLAB_URI", "GL_HOST", "GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN"} {
		t.Setenv(e, "")
	}
}

func defaultHost(t *testing.T, cfg config.Config) string {
	t.Helper()

	host, _, err := cfg.GetWithSource("", "host", false)
	require.NoError(t, err)
	return host
}

// defaultHostFailingConfig fails reading the default host, or writing the
// config once the default host has been set, so the token saved before it
// still persists.
type defaultHostFailingConfig struct {
	config.Config
	failRead bool
	hostSet  bool
}

func (c *defaultHostFailingConfig) GetWithSource(hostname, key string, searchENVVars bool) (string, string, error) {
	if c.failRead && hostname == "" && key == "host" {
		return "", "", errors.New("read failed")
	}
	return c.Config.GetWithSource(hostname, key, searchENVVars)
}

func (c *defaultHostFailingConfig) Set(hostname, key, value string) error {
	if hostname == "" && key == "host" {
		c.hostSet = true
	}
	return c.Config.Set(hostname, key, value)
}

func (c *defaultHostFailingConfig) Write() error {
	if c.hostSet {
		return errors.New("write failed")
	}
	return c.Config.Write()
}

func Test_tokenLogin_updatesDefaultHost(t *testing.T) {
	clearDefaultHostEnv(t)

	login := func(t *testing.T, cfg config.Config, args ...string) string {
		t.Helper()
		keyring.MockInit()
		t.Setenv("GLAB_CONFIG_DIR", t.TempDir())

		io, _, _, stderr := cmdtest.TestIOStreams()
		cmd := NewCmdLogin(cmdtest.NewTestFactory(io, cmdtest.WithConfig(cfg), currentUserFactoryOption(t)))
		cmd.Flags().BoolP("help", "x", false, "")
		cmd.SetArgs(args)

		_, err := cmd.ExecuteC()
		require.NoError(t, err)
		return stderr.String()
	}

	t.Run("sets the default when gitlab.com has no credentials", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())

		stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

		assert.Equal(t, "gitlab.example.com", defaultHost(t, cfg))
		assert.Contains(t, stderr, "Default host set to gitlab.example.com")
	})

	t.Run("keeps gitlab.com when it has credentials", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gitlab.com", "token", "glpat-existing"))

		stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

		assert.Equal(t, "gitlab.com", defaultHost(t, cfg))
		assert.Contains(t, stderr, "glab config set --global host gitlab.example.com")
	})

	// Repointing the default would send the environment token, which glab uses
	// for every host, to the new instance.
	t.Run("keeps gitlab.com when an environment token is set", func(t *testing.T) {
		t.Setenv("GITLAB_TOKEN", "glpat-from-env")
		cfg := config.NewBlankConfigInDir(t.TempDir())

		stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

		assert.Equal(t, "gitlab.com", defaultHost(t, cfg))
		assert.Contains(t, stderr, "glab config set --global host gitlab.example.com")
	})

	t.Run("keeps a default the user set", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("", "host", "gitlab.other.com"))

		stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

		assert.Equal(t, "gitlab.other.com", defaultHost(t, cfg))
		assert.Contains(t, stderr, "glab config set --global host gitlab.example.com")
	})

	t.Run("suggests gitlab.com when the default is another instance", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("", "host", "gitlab.example.com"))

		stderr := login(t, cfg, "--hostname", "gitlab.com", "--token", "glpat-1234")

		assert.Equal(t, "gitlab.example.com", defaultHost(t, cfg))
		assert.Contains(t, stderr, "glab uses the default host gitlab.example.com")
		assert.Contains(t, stderr, "glab config set --global host gitlab.com")
		assert.NotContains(t, stderr, "Default host set")
	})

	for _, host := range []string{"https://gitlab.example.com", "http://gitlab.example.com/"} {
		t.Run("keeps a URL-form default for the same instance: "+host, func(t *testing.T) {
			cfg := config.NewBlankConfigInDir(t.TempDir())
			require.NoError(t, cfg.Set("", "host", host))

			stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

			assert.Equal(t, host, defaultHost(t, cfg))
			assert.NotContains(t, stderr, "Default host")
			assert.NotContains(t, stderr, "glab config set")
		})
	}

	t.Run("treats a URL-form gitlab.com as the default", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("", "host", "https://gitlab.com"))

		stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

		assert.Equal(t, "gitlab.example.com", defaultHost(t, cfg))
		assert.Contains(t, stderr, "Default host set to gitlab.example.com")
	})

	t.Run("warns and succeeds when the default host cannot be read", func(t *testing.T) {
		cfg := &defaultHostFailingConfig{Config: config.NewBlankConfigInDir(t.TempDir()), failRead: true}

		stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

		assert.Contains(t, stderr, "Could not set the default host: read failed")
		assert.Contains(t, stderr, "glab config set --global host gitlab.example.com")
	})

	t.Run("warns and succeeds when the default host cannot be written", func(t *testing.T) {
		cfg := &defaultHostFailingConfig{Config: config.NewBlankConfigInDir(t.TempDir())}

		stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

		assert.Contains(t, stderr, "Could not set the default host: write failed")
		assert.Contains(t, stderr, "glab config set --global host gitlab.example.com")
		assert.NotContains(t, stderr, "Default host set")
	})

	t.Run("does nothing for gitlab.com", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())

		stderr := login(t, cfg, "--hostname", "gitlab.com", "--token", "glpat-1234")

		assert.Equal(t, "gitlab.com", defaultHost(t, cfg))
		assert.NotContains(t, stderr, "Default host")
		assert.NotContains(t, stderr, "glab config set")
	})

	for _, env := range []string{"GITLAB_HOST", "GITLAB_URI", "GL_HOST"} {
		t.Run("does nothing when "+env+" is set", func(t *testing.T) {
			t.Setenv(env, "gitlab.env.com")
			cfg := config.NewBlankConfigInDir(t.TempDir())

			stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

			assert.Equal(t, "gitlab.com", defaultHost(t, cfg))
			assert.NotContains(t, stderr, "Default host")
		})
	}

	t.Run("does nothing in CI", func(t *testing.T) {
		t.Setenv("GITLAB_CI", "true")
		cfg := config.NewBlankConfigInDir(t.TempDir())

		login(t, cfg, "--hostname", "gitlab.example.com", "--token", "glpat-1234")

		assert.Equal(t, "gitlab.com", defaultHost(t, cfg))
	})

	t.Run("does nothing for a job token", func(t *testing.T) {
		cfg := config.NewBlankConfigInDir(t.TempDir())

		stderr := login(t, cfg, "--hostname", "gitlab.example.com", "--job-token", "job-abc")

		assert.Equal(t, "gitlab.com", defaultHost(t, cfg))
		assert.NotContains(t, stderr, "Default host")
	})
}

func TestShowTokenPrompt(t *testing.T) {
	t.Run("re-prompts after an empty token", func(t *testing.T) {
		console := ugh.New(t)
		console.Expect(ugh.Input("Paste your authentication token:")).Do(ugh.Type(""))
		console.Expect(ugh.Text("required")).Do(ugh.Type("test-token"))
		streams, cleanup := cmdtest.TestIOStreamsWithConsole(t, console)
		defer cleanup()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		token, err := showTokenPrompt(ctx, streams, "gitlab.example.com")

		require.NoError(t, err)
		assert.Equal(t, "test-token", token)
	})

	t.Run("returns a cancellation without a token", func(t *testing.T) {
		console := ugh.New(t)
		console.Expect(ugh.Input("Paste your authentication token:")).Do(func(r *ugh.Response) {
			r.Send(ugh.CtrlC)
		})
		streams, cleanup := cmdtest.TestIOStreamsWithConsole(t, console)
		defer cleanup()
		var stderr bytes.Buffer
		streams.StdErr = &stderr

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		token, err := showTokenPrompt(ctx, streams, "gitlab.example.com")

		require.ErrorIs(t, err, iostreams.ErrUserCancelled)
		assert.Empty(t, token)
		assert.Contains(t, stderr.String(), "https://gitlab.example.com/-/user_settings/personal_access_tokens/legacy/new?scopes=api,write_repository")
	})
}

func Test_updateDefaultHost_prompt(t *testing.T) {
	clearDefaultHostEnv(t)
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())

	run := func(t *testing.T, answer ugh.Action) (config.Config, string) {
		t.Helper()

		cfg := config.NewBlankConfigInDir(t.TempDir())
		require.NoError(t, cfg.Set("gitlab.com", "token", "glpat-existing"))

		c := ugh.New(t)
		// The full title wraps differently depending on the terminal layout, so
		// match only a prefix that always fits on the first line.
		c.Expect(ugh.Confirm("Outside a Git repository, glab uses the default host gitlab.com.")).Do(answer)

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		wait := c.Start(t.Context(), outR, inW)
		var stderr bytes.Buffer
		ios := iostreams.New(
			iostreams.WithStdin(inR, true),
			iostreams.WithStdout(outW, true),
			iostreams.WithStderr(&stderr, true),
			iostreams.WithProgramOptions(tea.WithWindowSize(cmdtest.ConsoleWidth, cmdtest.ConsoleHeight)),
		)

		// Fail with ugh's screen dump before the package timeout if the prompt
		// is never matched.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		err := updateDefaultHost(ctx, &LoginOptions{IO: ios, Interactive: true}, cfg, "gitlab.example.com")
		inW.Close()
		outW.Close()
		outR.Close()
		wait()
		require.NoError(t, err)
		return cfg, stderr.String()
	}

	t.Run("sets the default when the user accepts", func(t *testing.T) {
		cfg, stderr := run(t, ugh.Affirm)
		assert.Equal(t, "gitlab.example.com", defaultHost(t, cfg))
		assert.Contains(t, stderr, "Default host set to gitlab.example.com")
	})

	t.Run("keeps the default when the user declines", func(t *testing.T) {
		cfg, stderr := run(t, ugh.Reject)
		assert.Equal(t, "gitlab.com", defaultHost(t, cfg))
		assert.NotContains(t, stderr, "Default host set")
	})

	t.Run("keeps the default when the user cancels", func(t *testing.T) {
		cfg, _ := run(t, func(r *ugh.Response) { r.Send(ugh.CtrlC) })
		assert.Equal(t, "gitlab.com", defaultHost(t, cfg))
	})
}

// The interactive token flow ends at the same call site as the web and device
// flows, so it covers that call site without a browser.
func Test_interactiveLogin_updatesDefaultHost(t *testing.T) {
	keyring.MockInit()
	clearDefaultHostEnv(t)
	t.Setenv("GLAB_CONFIG_DIR", t.TempDir())

	c := ugh.New(t)
	c.Expect(ugh.Select("How would you like to sign in?")).
		Do(ugh.SelectOption(promptLoginTypeToken))
	c.Expect(ugh.Input("Paste your authentication token:")).
		Do(ugh.Type("glpat-1234"))

	cfg := config.NewBlankConfigInDir(t.TempDir())
	exec := cmdtest.SetupCmdForTest(t, NewCmdLogin, true,
		cmdtest.WithConfig(cfg), currentUserFactoryOption(t), cmdtest.WithConsole(t, c))
	out, err := exec("--hostname gitlab.example.com --api-host gitlab.example.com --ssh-hostname gitlab.example.com " +
		"--git-protocol ssh --api-protocol https --container-registry-domains registry.example.com")
	require.NoError(t, err)

	assert.Equal(t, "gitlab.example.com", defaultHost(t, cfg))
	assert.Contains(t, out.Stderr(), "Default host set to gitlab.example.com")
}
