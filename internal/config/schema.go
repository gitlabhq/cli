package config

import (
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

type Scope int

const (
	ScopeGlobal Scope = iota
	ScopePerHost
)

type ValueType int

const (
	TypeString ValueType = iota
	TypeBool
	TypeList
)

// KeyDef is the single source of truth for a config key. It drives
// NewBlankConfig, KnownKeys, defaultFor, ConfigKeyEquivalence,
// EnvKeyEquivalence, and keyring eligibility.
type KeyDef struct {
	Name  string
	Scope Scope
	Type  ValueType
	// Default is the YAML scalar seed value. For TypeList it's ignored
	// and an empty sequence is emitted instead.
	Default     string
	Description string
	// EnvVars overrides the default env-var (uppercase Name). The first one
	// that is set wins. CI-autologin overrides are layered on top by
	// EnvKeyEquivalence.
	EnvVars []string
	Aliases []string
	// UserSettable false keeps the key off `config set` and out of the
	// blank config, but Get and env-var lookups still resolve it.
	UserSettable bool
	// HelpHidden keeps a key the CLI maintains for itself out of generated
	// help. It stays settable.
	HelpHidden bool
	Keyring    bool
	// Fallback makes Default apply to runtime Get calls when the key is
	// missing from the config, not just to the blank-config seed.
	Fallback bool
	// Completion candidates; not enforced by config set.
	Values []string
	// GlobalOnly marks keys that live only in the global file, for two
	// reasons. Either the key is state glab maintains for itself, or a setting
	// glab also writes itself: glab writes these to the global file, so a value
	// in a repository's local file would win every read while every write went
	// somewhere that is never read. Or the key names a program glab executes
	// (editor, browser, glab_pager, *_cli_binary_path): a repository's local
	// file can arrive with an untrusted checkout or archive and must not choose
	// what runs. Reads skip the local file for these, and `config set` routes
	// them to the global one.
	//
	// Scope does not express this: ScopeGlobal means "not per host", and
	// ordinary ScopeGlobal keys such as git_protocol are meant to be set per
	// repository.
	GlobalOnly bool
	// ChoosesHost marks a global key that decides which host glab trusts with
	// credentials. Like per-host keys, a repository's local file cannot set it.
	ChoosesHost bool
}

// globalOnlyKeys holds the names and aliases of every GlobalOnly KeyDef.
// Built from KeySchema so the set cannot drift from the schema.
var globalOnlyKeys = func() map[string]struct{} {
	keys := map[string]struct{}{}

	for _, def := range KeySchema {
		if !def.GlobalOnly {
			continue
		}

		keys[def.Name] = struct{}{}
		for _, alias := range def.Aliases {
			keys[alias] = struct{}{}
		}
	}

	return keys
}()

// IsGlobalOnlyKey reports whether key names state glab maintains or writes
// itself, or a program glab runs, which lives only in the global config file.
func IsGlobalOnlyKey(key string) bool {
	_, ok := globalOnlyKeys[ConfigKeyEquivalence(key)]
	return ok
}

// IsPerHostKey reports whether key is stored per host, under hosts.<host>.
func IsPerHostKey(key string) bool {
	def := findKeyDef(ConfigKeyEquivalence(key))
	return def != nil && def.Scope == ScopePerHost
}

// hostKeys holds the names and aliases of every per-host or ChoosesHost KeyDef.
var hostKeys = func() map[string]struct{} {
	keys := map[string]struct{}{}

	for _, def := range KeySchema {
		if def.Scope != ScopePerHost && !def.ChoosesHost {
			continue
		}

		keys[def.Name] = struct{}{}
		for _, alias := range def.Aliases {
			keys[alias] = struct{}{}
		}
	}

	return keys
}()

// IsHostKey reports whether key configures how glab reaches or authenticates
// to a host. Only the global config file can set these keys.
func IsHostKey(key string) bool {
	_, ok := hostKeys[ConfigKeyEquivalence(key)]
	return ok
}

// KeySchema is the declared list of every config key glab understands.
// Order is preserved when building the blank config.
var KeySchema = []KeyDef{
	// ---------------- Global ----------------
	{
		Name: "git_protocol", Scope: ScopeGlobal, Type: TypeString,
		Default: "ssh", UserSettable: true, Fallback: true,
		EnvVars:     []string{"GLAB_GIT_PROTOCOL", "GIT_PROTOCOL"},
		Description: "What protocol to use when performing Git operations. Supported values: 'ssh', 'https'.",
		Values:      []string{"ssh", "https"},
	},
	{
		Name: "branch_prefix", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_BRANCH_PREFIX", "BRANCH_PREFIX"},
		Description:  "Prefix used by 'glab stack' when naming generated branches. Defaults to the\ncurrent user's username (from 'os/user.Current'), falling back to 'glab-stack' if unavailable.",
	},
	{
		Name: "remote_alias", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		Aliases:      []string{"git_remote_url_var", "git_remote_alias", "remote_nickname", "git_remote_nickname"},
		EnvVars:      []string{"GLAB_REMOTE_ALIAS", "GIT_REMOTE_URL_VAR", "GIT_REMOTE_ALIAS", "REMOTE_ALIAS", "REMOTE_NICKNAME", "GIT_REMOTE_NICKNAME"},
		Description:  "Name of the 'git remote' that points at the GitLab repository. Used to\nresolve which remote to operate against when multiple are configured.",
	},
	{
		Name: "editor", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		Aliases:      []string{"visual", "glab_editor"},
		EnvVars:      []string{"GLAB_EDITOR", "VISUAL", "EDITOR"},
		Description:  "What editor glab should run when creating issues, merge requests, etc. This global config cannot be overridden by hostname. A repository's local configuration cannot set it.",
		GlobalOnly:   true,
	},
	{
		Name: "browser", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_BROWSER", "BROWSER"},
		Description:  "What browser glab should run when opening links. This global config cannot be overridden by hostname. A repository's local configuration cannot set it.",
		GlobalOnly:   true,
	},
	{
		Name: "glab_pager", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		Description:  "Your desired pager command to use, such as 'less -R'. Takes precedence over the PAGER environment variable. GLAB_PAGER takes precedence over both. A repository's local configuration cannot set it.",
		GlobalOnly:   true,
	},
	{
		Name: "debug", Scope: ScopeGlobal, Type: TypeBool,
		Default: "false", UserSettable: true,
		EnvVars:     []string{"GLAB_DEBUG"},
		Description: "Output more logging information, including underlying Git commands, expanded aliases, and DNS error details.",
	},
	{
		Name: "glamour_style", Scope: ScopeGlobal, Type: TypeString,
		Default: "auto", UserSettable: true, Fallback: true,
		EnvVars:     []string{"GLAB_GLAMOUR_STYLE", "GLAMOUR_STYLE"},
		Description: "Set your desired Markdown renderer style. Available options are [auto, dark, light, notty]. 'auto' detects your terminal's background color. To set a custom style, refer to https://github.com/charmbracelet/glamour#styles",
		Values:      []string{"auto", "dark", "light", "notty"},
	},
	{
		Name: "color", Scope: ScopeGlobal, Type: TypeString,
		Default: "auto", UserSettable: true, Fallback: true,
		EnvVars:     []string{"GLAB_COLOR"},
		Description: "Set whether glab colors its output. Available options are [auto, never, always]. 'auto' detects whether the output is a terminal. This key takes precedence over the NO_COLOR environment variable; NO_COLOR applies when this is 'auto' (or unset).",
		Values:      []string{"auto", "never", "always"},
	},
	{
		Name: "glamour_style_auto_migrated", Scope: ScopeGlobal, Type: TypeBool,
		Default: "false", UserSettable: true, HelpHidden: true,
		Description: "Set by glab once it has migrated a seeded glamour_style default of \"dark\" to \"auto\". Do not set this by hand.",
	},
	{
		Name: "check_update", Scope: ScopeGlobal, Type: TypeBool,
		Default: "true", UserSettable: true,
		EnvVars:     []string{"GLAB_CHECK_UPDATE", "CHECK_UPDATE"},
		Description: "Allow glab to automatically check for updates and notify you when there are new updates.\nSetting the environment variable to true also forces a check, bypassing the once-a-day interval.",
	},
	{
		Name: "last_update_check_timestamp", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "Last update check timestamp, used for checking when the last update check was performed.",
	},
	{
		Name: "show_whats_new", Scope: ScopeGlobal, Type: TypeBool,
		Default: "true", UserSettable: true,
		EnvVars:     []string{"GLAB_SHOW_WHATS_NEW"},
		Description: "Show a one-time post-upgrade banner pointing at 'glab whatsnew' when a new version is detected. Not shown when standard error is not a terminal, or when 'CI' or 'GITLAB_CI' is true. Set 'GLAB_SHOW_WHATS_NEW=false' to turn it off.",
	},
	{
		Name: "last_seen_version", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly: true,
		// Seeded so the post-upgrade banner can surface immediately when
		// existing users upgrade to the release that ships `glab whatsnew`.
		// Bump only when intentionally re-announcing the feature.
		Default: "v1.100.0", UserSettable: true, Fallback: true, HelpHidden: true,
		Description: "Last glab version a post-upgrade banner was shown for (automatically set).",
	},
	{
		Name: "last_whatsnew_version", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly: true,
		// Same seeded default as last_seen_version so the default whatsnew
		// invocation has a non-empty baseline before the user runs it.
		Default: "v1.100.0", UserSettable: true, Fallback: true, HelpHidden: true,
		Description: "Last glab version 'glab whatsnew' rendered notes for (automatically set).",
	},
	{
		Name: "notify_skill_updates", Scope: ScopeGlobal, Type: TypeBool,
		Default: "true", UserSettable: true,
		EnvVars:     []string{"GLAB_NOTIFY_SKILL_UPDATES"},
		Description: "Show a notice when an installed agent skill (bundled or remote) has updates available.",
	},
	{
		Name: "no_minder_prompt", Scope: ScopeGlobal, Type: TypeBool,
		Default: "false", UserSettable: true, GlobalOnly: true,
		EnvVars:     []string{"GLAB_NO_MINDER_PROMPT"},
		Description: "In a project with AI Governance turned on, set to true to stop glab from prompting you to run 'glab minder setup' after a command, and from asking coding agents to have you run setup. Answering 'Never' to the prompt also sets it to true.",
	},
	{
		Name: "minder_prompt_snoozed_at", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "When glab last prompted you to run 'glab minder setup', or you ran 'glab minder setup --uninstall', which puts off the next prompt for 7 days (automatically set).",
	},
	{
		Name: "display_hyperlinks", Scope: ScopeGlobal, Type: TypeBool,
		Default: "true", UserSettable: true,
		EnvVars:     []string{"GLAB_DISPLAY_HYPERLINKS", "DISPLAY_HYPERLINKS"},
		Description: "Whether or not to display hyperlinks in terminal output. Defaults to true (enabled for TTYs). Set to false to disable. Force hyperlinks in non-TTY environments by setting FORCE_HYPERLINKS=1.",
	},
	{
		Name: "host", Scope: ScopeGlobal, Type: TypeString,
		Default: "gitlab.com", UserSettable: true,
		Aliases:     []string{"gitlab_host", "gitlab_uri", "gl_host"},
		EnvVars:     []string{"GITLAB_HOST", "GITLAB_URI", "GL_HOST"},
		Description: "Default GitLab hostname to use. Inside a repository, a Git remote on another host takes precedence over the config key. A host from an environment variable, such as 'GITLAB_HOST', always wins, and glab errors if no remote matches it. A repository's local configuration cannot set it.",
		ChoosesHost: true,
	},
	{
		Name: "no_prompt", Scope: ScopeGlobal, Type: TypeBool,
		Default: "false", UserSettable: true,
		Aliases:     []string{"prompt_disabled"},
		EnvVars:     []string{"GLAB_NO_PROMPT", "NO_PROMPT", "PROMPT_DISABLED"},
		Description: "Set to true (1) to disable prompts, or false (0) to enable them.",
	},
	{
		Name: "telemetry", Scope: ScopeGlobal, Type: TypeBool,
		Default: "true", UserSettable: true,
		EnvVars:     []string{"GLAB_SEND_TELEMETRY"},
		Description: "Set to false (0) to disable sending usage data to your GitLab instance or true (1) to enable.\nSee https://docs.gitlab.com/administration/settings/usage_statistics/\nfor more information",
	},
	// ---- Duo CLI binarymgr keys ----
	{
		Name: "duo_cli_auto_run", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_DUO_CLI_AUTO_RUN", "DUO_CLI_AUTO_RUN"},
		Description:  "Automatically run GitLab Duo CLI without prompting (true/false). Set to true to skip the confirmation prompt.",
		Values:       []string{"true", "false"},
	},
	{
		Name: "duo_cli_auto_download", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_DUO_CLI_AUTO_DOWNLOAD", "DUO_CLI_AUTO_DOWNLOAD"},
		Description:  "Automatically download Duo CLI binary without prompting (true/false).",
		Values:       []string{"true", "false"},
	},
	{
		Name: "duo_cli_binary_path", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		EnvVars:     []string{"GLAB_DUO_CLI_BINARY_PATH"},
		Description: "Path to the installed Duo CLI binary (automatically set). Default: ~/.config/glab-cli/bin/duo",
	},
	{
		Name: "duo_cli_binary_version", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "Version of the installed Duo CLI binary (automatically set).",
	},
	{
		Name: "duo_cli_binary_checksum", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "SHA256 checksum of the installed Duo CLI binary (automatically set).",
	},
	{
		Name: "duo_cli_last_update_check", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "Last time an update check was performed (automatically set).",
	},
	// ---- GitLab Orbit CLI binarymgr keys ----
	{
		Name: "orbit_cli_auto_run", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_ORBIT_CLI_AUTO_RUN", "ORBIT_CLI_AUTO_RUN"},
		Description:  "Automatically run the GitLab Orbit CLI without prompting (true/false). Set to true to skip the confirmation prompt.",
		Values:       []string{"true", "false"},
	},
	{
		Name: "orbit_cli_auto_download", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_ORBIT_CLI_AUTO_DOWNLOAD", "ORBIT_CLI_AUTO_DOWNLOAD"},
		Description:  "Automatically download the GitLab Orbit CLI binary without prompting (true/false).",
		Values:       []string{"true", "false"},
	},
	{
		Name: "orbit_cli_binary_path", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		EnvVars:     []string{"GLAB_ORBIT_CLI_BINARY_PATH"},
		Description: "Path to the installed GitLab Orbit CLI binary (automatically set). Default: ~/.config/glab-cli/bin/orbit",
	},
	{
		Name: "orbit_cli_binary_version", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "Version of the installed GitLab Orbit CLI binary (automatically set).",
	},
	{
		Name: "orbit_cli_binary_checksum", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "SHA256 checksum of the installed GitLab Orbit CLI binary (automatically set).",
	},
	{
		Name: "orbit_cli_last_update_check", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "Last time a GitLab Orbit CLI update check was performed (automatically set).",
	},
	// ---- GitLab Endpoint Agent Platform binarymgr keys ----
	{
		Name: "minder_cli_auto_run", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_MINDER_CLI_AUTO_RUN", "MINDER_CLI_AUTO_RUN"},
		Description:  "Automatically run the GitLab Endpoint Agent Platform without prompting (true/false). Set to true to skip the confirmation prompt.",
		Values:       []string{"true", "false"},
	},
	{
		Name: "minder_cli_auto_download", Scope: ScopeGlobal, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_MINDER_CLI_AUTO_DOWNLOAD", "MINDER_CLI_AUTO_DOWNLOAD"},
		Description:  "Automatically download the GitLab Endpoint Agent Platform binary without prompting (true/false).",
		Values:       []string{"true", "false"},
	},
	{
		Name: "minder_cli_binary_path", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		EnvVars:     []string{"GLAB_MINDER_CLI_BINARY_PATH"},
		Description: "Path to the installed GitLab Endpoint Agent Platform binary (automatically set). Default: ~/.config/glab-cli/bin/agent-client",
	},
	{
		Name: "minder_cli_binary_version", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "Version of the installed GitLab Endpoint Agent Platform binary (automatically set).",
	},
	{
		Name: "minder_cli_binary_checksum", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "SHA256 checksum of the installed GitLab Endpoint Agent Platform binary (automatically set).",
	},
	{
		Name: "minder_cli_last_update_check", Scope: ScopeGlobal, Type: TypeString,
		GlobalOnly:   true,
		UserSettable: true, HelpHidden: true,
		Description: "Last time a GitLab Endpoint Agent Platform update check was performed (automatically set).",
	},

	// ---------------- Per-host ----------------
	{
		Name: "api_protocol", Scope: ScopePerHost, Type: TypeString,
		Default: "https", UserSettable: true, Fallback: true,
		EnvVars:     []string{"GLAB_API_PROTOCOL", "API_PROTOCOL"},
		Description: "What protocol to use to access the API endpoint. Supported values: 'http', 'https'.",
		Values:      []string{"http", "https"},
	},
	{
		Name: "api_host", Scope: ScopePerHost, Type: TypeString,
		Default: "gitlab.com", UserSettable: true,
		Aliases:     []string{"gitlab_api_host"},
		EnvVars:     []string{"GITLAB_API_HOST"},
		Description: "Configure host for API endpoint. Defaults to the host itself.",
	},
	{
		Name: "subfolder", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		Aliases:      []string{"gitlab_subfolder"},
		EnvVars:      []string{"GITLAB_SUBFOLDER"},
		Description:  "Subfolder where GitLab is installed (e.g., 'gitlab' for https://example.com/gitlab/).\nUse this when GitLab is hosted at a subfolder rather than domain root.\nSupports nested paths (e.g., 'apps/gitlab' for https://example.com/apps/gitlab/).\nSlashes are automatically trimmed, so 'gitlab', '/gitlab', and 'gitlab/' are equivalent.\nOnly applies to HTTP/HTTPS operations (API and Git clone).",
	},
	{
		Name: "ssh_host", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		Aliases:      []string{"gitlab_ssh_host"},
		EnvVars:      []string{"GITLAB_SSH_HOST"},
		Description:  "Alternate hostname for SSH Git operations (e.g., 'ssh.example.com' or 'git.example.com').\nUse this when SSH uses a different hostname than HTTP/API operations.\nOnly affects SSH cloning and Git operations.",
	},
	{
		Name: "token", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true, Keyring: true,
		Aliases:     []string{"gitlab_token", "oauth_token"},
		EnvVars:     []string{"GITLAB_TOKEN", "GITLAB_ACCESS_TOKEN", "OAUTH_TOKEN"},
		Description: "Your GitLab access token. To get one, read https://docs.gitlab.com/user/profile/personal_access_tokens/.\nA token set through an environment variable is sent only to the host named by 'GITLAB_HOST' (or the 'host' configuration key) or 'GITLAB_REPO', and to hosts already present in your configuration file. A host named only in a command argument receives no token.",
	},
	{
		Name: "job_token", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true, Keyring: true,
		Description: "CI job token used for Job-Token authentication. Typically populated\nautomatically from CI_JOB_TOKEN when CI auto-login is enabled.",
	},
	{
		Name: "user", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true, HelpHidden: true,
		EnvVars:     []string{"GLAB_USER"},
		Description: "Username associated with the configured token. Set automatically on login.",
	},
	{
		Name: "client_id", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GITLAB_CLIENT_ID"},
		Description:  "OAuth application client ID for a self-managed or Dedicated instance.\nDefaults to glab's built-in application, if the instance has it.",
	},
	{
		Name: "use_keyring", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_USE_KEYRING", "USE_KEYRING"},
		Description:  "Store the host's credentials in the operating system's keyring (true/false).\nSet automatically by 'glab auth login', which defaults to 'true' when a keyring\nbackend is available. Empty is treated as false (plaintext file storage).",
		Values:       []string{"true", "false"},
	},
	{
		Name: "proxy", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_PROXY"},
		Description:  "Custom proxy for this host. Overrides environment proxy settings when set.",
	},
	{
		Name: "ca_cert", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_CA_CERT", "CA_CERT"},
		Description:  "Path to a CA certificate (PEM) used to verify the GitLab server's\nTLS certificate. glab dependency-firewall commands also trust it for\npackage registries and outbound proxies. Useful for self-signed or private\ncertificate authorities.",
	},
	{
		Name: "client_cert", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_CLIENT_CERT", "CLIENT_CERT"},
		Description:  "Path to a client certificate used for mutual TLS authentication. Use a PEM or DER\ncertificate with client_key, or a PKCS#12 bundle (.p12, .pfx) and leave client_key unset.\nglab dependency-firewall commands also present it to an https:// outbound\nproxy, never to package registries.",
	},
	{
		Name: "client_key", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_CLIENT_KEY", "CLIENT_KEY"},
		Description:  "Path to the private key (PEM or DER, in PKCS#8, PKCS#1, or EC format) that matches client_cert.\nLeave unset when client_cert is a PKCS#12 bundle.",
	},
	{
		Name: "client_cert_password", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true, Keyring: true,
		EnvVars:     []string{"GLAB_CLIENT_CERT_PASSWORD"},
		Description: "Password that decrypts a PKCS#12 client_cert. Stored in the operating system's\nkeyring when use_keyring is true.",
	},
	{
		Name: "skip_tls_verify", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_SKIP_TLS_VERIFY", "SKIP_TLS_VERIFY"},
		Description:  "Skip TLS certificate verification when talking to this host (true/false).\nEmpty is treated as false. Use only for development; do not enable in production.",
		Values:       []string{"true", "false"},
	},
	{
		Name: "container_registry_domains", Scope: ScopePerHost, Type: TypeString,
		Default: "gitlab.com,gitlab.com:443,registry.gitlab.com", UserSettable: true,
		EnvVars:     []string{"GLAB_CONTAINER_REGISTRY_DOMAINS", "CONTAINER_REGISTRY_DOMAINS"},
		Description: "The domains of associated container registries. These are used to configure the\nDocker credential helper.",
	},
	{
		Name: "artifact_central_domains", Scope: ScopePerHost, Type: TypeString,
		UserSettable: true,
		EnvVars:      []string{"GLAB_ARTIFACT_CENTRAL_DOMAINS", "ARTIFACT_CENTRAL_DOMAINS"},
		Description: "The domains of associated Artifact Central registries. These are used to\n" +
			"configure the Docker credential helper. Only list a domain here if it is actually\n" +
			"backed by GitLab Artifact Central: the credential helper tries this key first,\n" +
			"and a successful token exchange is used as-is, with no fallback to\n" +
			"container_registry_domains. A container-registry domain listed here by mistake\n" +
			"gets an Artifact Central token the registry rejects, and 'docker pull' hard-fails.",
	},
	{
		Name: "custom_headers", Scope: ScopePerHost, Type: TypeList,
		UserSettable: true,
		Description:  "Custom HTTP headers to add to all HTTP requests made by glab. Each header must use exactly one of value, valueFromEnv, or valueFromCommand. A command must print the complete header value on one line. glab runs it once for each process.\n- name: Proxy-Authorization\n  valueFromCommand: token-helper --audience example\n- name: Cf-Access-Client-Secret\n  valueFromEnv: MY_SECRET_VALUE",
	},

	// ---------------- CLI-managed internal state ----------------
	// These keys are written by the CLI during auth/login/refresh flows.
	// They are NOT user-settable (config set rejects them), are NOT
	// included in the blank config, but the runtime config reader still
	// resolves them via env vars in the normal way.
	{
		Name: "is_oauth2", Scope: ScopePerHost, Type: TypeString,
		UserSettable: false,
		EnvVars:      []string{"GLAB_IS_OAUTH2"},
		Description:  "CLI-managed flag indicating the host was authenticated via OAuth.",
	},
	{
		Name: "oauth2_refresh_token", Scope: ScopePerHost, Type: TypeString,
		UserSettable: false, Keyring: true,
		Description: "CLI-managed OAuth refresh token. Written by 'glab auth login'.",
	},
	{
		Name: "oauth2_expiry_date", Scope: ScopePerHost, Type: TypeString,
		UserSettable: false,
		Description:  "CLI-managed OAuth token expiry timestamp.",
	},
	{
		Name: "oauth2_issuing_client_id", Scope: ScopePerHost, Type: TypeString,
		UserSettable: false,
		Description:  "CLI-managed client ID of the OAuth application that issued the stored token.",
	},
	{
		Name: "refresh_token", Scope: ScopePerHost, Type: TypeString,
		UserSettable: false,
		Description:  "CLI-managed refresh token; superseded by oauth2_refresh_token.",
	},
}

func findKeyDef(key string) *KeyDef {
	for i := range KeySchema {
		if KeySchema[i].Name == key {
			return &KeySchema[i]
		}
	}
	return nil
}

func resolveAlias(key string) string {
	key = strings.ToLower(key)
	for i := range KeySchema {
		if KeySchema[i].Name == key {
			return key
		}
		if slices.Contains(KeySchema[i].Aliases, key) {
			return KeySchema[i].Name
		}
	}
	return key
}

var defaultAliases = []struct{ Name, Command string }{
	{"ci", "pipeline ci"},
	{"co", "mr checkout"},
}

const defaultBlankHost = "gitlab.com"

func userSettableKeys(scope Scope) []*KeyDef {
	var out []*KeyDef
	for i := range KeySchema {
		kd := &KeySchema[i]
		if kd.UserSettable && kd.Scope == scope {
			out = append(out, kd)
		}
	}
	return out
}

func rootConfig() *yaml.Node {
	top := &yaml.Node{Kind: yaml.MappingNode}

	for _, kd := range userSettableKeys(ScopeGlobal) {
		top.Content = append(top.Content, keyNode(kd), valueNode(kd))
	}

	// hosts:
	hostsKey := &yaml.Node{
		Kind:        yaml.ScalarNode,
		Value:       "hosts",
		HeadComment: "# Configuration specific for GitLab instances.",
	}
	hostsMap := &yaml.Node{Kind: yaml.MappingNode}
	hostName := &yaml.Node{Kind: yaml.ScalarNode, Value: defaultBlankHost}
	hostBody := &yaml.Node{Kind: yaml.MappingNode}
	for _, kd := range userSettableKeys(ScopePerHost) {
		hostBody.Content = append(hostBody.Content, keyNode(kd), valueNode(kd))
	}
	hostsMap.Content = []*yaml.Node{hostName, hostBody}
	top.Content = append(top.Content, hostsKey, hostsMap)

	// aliases:
	aliasesKey := &yaml.Node{
		Kind:        yaml.ScalarNode,
		Value:       "aliases",
		HeadComment: "# Use aliases to create nicknames for glab commands. Supports shell-executable aliases that may not be glab commands.",
	}
	aliasesMap := &yaml.Node{Kind: yaml.MappingNode}
	for _, a := range defaultAliases {
		aliasesMap.Content = append(aliasesMap.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: a.Name},
			&yaml.Node{Kind: yaml.ScalarNode, Value: a.Command},
		)
	}
	top.Content = append(top.Content, aliasesKey, aliasesMap)

	return &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{top}}
}

func keyNode(kd *KeyDef) *yaml.Node {
	n := &yaml.Node{Kind: yaml.ScalarNode, Value: kd.Name}
	if kd.Description != "" {
		n.HeadComment = "# " + strings.ReplaceAll(kd.Description, "\n", "\n# ")
	}
	return n
}

func valueNode(kd *KeyDef) *yaml.Node {
	if kd.Type == TypeList {
		return &yaml.Node{Kind: yaml.SequenceNode}
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Value: kd.Default}
}
