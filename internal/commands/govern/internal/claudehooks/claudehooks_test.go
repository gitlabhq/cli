//go:build !integration

package claudehooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteSettings_PreservesFilePermissions(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/settings.json"

	// Create file with 0644
	require.NoError(t, os.WriteFile(path, []byte(`{"model":"test"}`), 0o644))
	info, _ := os.Stat(path)
	before := info.Mode()

	raw := map[string]json.RawMessage{"model": json.RawMessage(`"test"`)}
	require.NoError(t, WriteSettings(path, raw))

	info, _ = os.Stat(path)
	after := info.Mode()

	assert.Equal(t, before, after, "file permissions should be preserved")
}

func TestSyncHookInstalled(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "settings.json")

	installed, err := SyncHookInstalled(path)
	require.NoError(t, err)
	assert.False(t, installed, "a missing settings file has no hooks")

	hooks := map[string][]HookGroup{}
	AddHook(hooks, "Stop", StopHookCommand)
	hooksJSON, err := json.Marshal(hooks)
	require.NoError(t, err)
	require.NoError(t, WriteSettings(path, map[string]json.RawMessage{"hooks": hooksJSON}))

	installed, err = SyncHookInstalled(path)
	require.NoError(t, err)
	assert.True(t, installed)

	hooks = map[string][]HookGroup{}
	AddHook(hooks, "Stop", "glab "+legacyStopHookArgs)
	hooksJSON, err = json.Marshal(hooks)
	require.NoError(t, err)
	require.NoError(t, WriteSettings(path, map[string]json.RawMessage{"hooks": hooksJSON}))

	installed, err = SyncHookInstalled(path)
	require.NoError(t, err)
	assert.True(t, installed, "a Stop hook from before the rename to glab minder still syncs")

	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o644))
	_, err = SyncHookInstalled(path)
	require.Error(t, err)
}

func TestHooks_RoundTripKeepsUnknownFields(t *testing.T) {
	t.Parallel()

	input := `{"PostToolUse":[{"matcher":"Bash","futureGroupField":{"x":1},"hooks":[{"type":"command","command":"~/.claude/hooks/print-mr-link.sh","if":"Bash(git push*)","statusMessage":"Checking for MR link","timeout":0}]}]}`

	var hooks map[string][]HookGroup
	require.NoError(t, json.Unmarshal([]byte(input), &hooks))
	assert.True(t, AddHook(hooks, "Stop", StopHookCommand))

	out, err := MarshalHooks(hooks)
	require.NoError(t, err)

	var got map[string][]struct {
		Matcher     string                       `json:"matcher"`
		FutureField json.RawMessage              `json:"futureGroupField"`
		Hooks       []map[string]json.RawMessage `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got["PostToolUse"], 1)
	group := got["PostToolUse"][0]
	assert.Equal(t, "Bash", group.Matcher)
	assert.JSONEq(t, `{"x":1}`, string(group.FutureField))
	require.Len(t, group.Hooks, 1)
	entry := group.Hooks[0]
	assert.JSONEq(t, `"Bash(git push*)"`, string(entry["if"]))
	assert.JSONEq(t, `"Checking for MR link"`, string(entry["statusMessage"]))
	assert.JSONEq(t, `0`, string(entry["timeout"]), "an explicit zero value is written back")
	assert.Len(t, got["Stop"], 1)
}

func TestMarshalHooks_KeepsShellCharactersReadable(t *testing.T) {
	t.Parallel()

	hooks := map[string][]HookGroup{}
	AddHook(hooks, "Stop", StopHookCommand)

	out, err := MarshalHooks(hooks)
	require.NoError(t, err)
	assert.Contains(t, string(out), `>/dev/null 2>&1 &`)
	assert.NotContains(t, string(out), `\u003e`)
}

func TestRemoveHook(t *testing.T) {
	t.Parallel()

	input := `{
		"Stop": [
			{"hooks": [{"type": "command", "command": "` + StopHookCommand + `"}]},
			{"matcher": "Bash", "futureGroupField": {"x": 1}, "hooks": [
				{"type": "command", "command": "` + StopHookCommand + `"},
				{"type": "command", "command": "echo user-hook", "if": "Bash(git push*)"}
			]}
		],
		"SessionEnd": [{"hooks": [{"type": "command", "command": "` + SessionEndHookCommand + `"}]}]
	}`
	var hooks map[string][]HookGroup
	require.NoError(t, json.Unmarshal([]byte(input), &hooks))

	assert.True(t, RemoveHook(hooks, "Stop", StopHookCommand))
	assert.True(t, RemoveHook(hooks, "SessionEnd", SessionEndHookCommand))
	assert.False(t, RemoveHook(hooks, "SessionEnd", SessionEndHookCommand), "removing twice changes nothing")
	assert.False(t, RemoveHook(hooks, "PreToolUse", StopHookCommand), "an absent event changes nothing")

	out, err := MarshalHooks(hooks)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"Stop": [{"matcher": "Bash", "futureGroupField": {"x": 1}, "hooks": [
			{"type": "command", "command": "echo user-hook", "if": "Bash(git push*)"}
		]}]
	}`, string(out), "other hooks keep their group, matcher, and unknown fields, and emptied events are dropped")
}

func TestInstallGlabHooks_ReplacesLegacyHooks(t *testing.T) {
	t.Parallel()

	hooks := map[string][]HookGroup{}
	AddHook(hooks, "Stop", "glab "+legacyStopHookArgs)
	AddHook(hooks, "SessionEnd", "glab "+legacySessionEndHookArgs)
	AddHook(hooks, "Stop", "echo user-hook")
	assert.True(t, LegacyHookPresent(hooks))
	assert.True(t, GlabHookPresent(hooks, "Stop"), "legacy hooks still sync")

	assert.True(t, InstallGlabHooks(hooks, false))
	assert.False(t, InstallGlabHooks(hooks, false), "installing again changes nothing")
	assert.False(t, GlabHookPresent(hooks, "PreToolUse"), "policy hooks are opt-in")

	assert.False(t, LegacyHookPresent(hooks))
	assert.True(t, HookPresent(hooks, "Stop", StopHookCommand))
	assert.True(t, HookPresent(hooks, "SessionEnd", SessionEndHookCommand))
	assert.True(t, HookPresent(hooks, "Stop", "echo user-hook"))
	assert.Len(t, hooks["Stop"], 2, "the legacy Stop hook is replaced, not kept next to the new one")
	assert.Len(t, hooks["SessionEnd"], 1)
}

func TestRemoveGlabHooks_RemovesCurrentAndLegacyHooks(t *testing.T) {
	t.Parallel()

	hooks := map[string][]HookGroup{}
	AddHook(hooks, "Stop", StopHookCommand)
	AddHook(hooks, "Stop", "glab "+legacyStopHookArgs)
	AddHook(hooks, "SessionEnd", "glab "+legacySessionEndHookArgs)
	AddHook(hooks, "Stop", "echo user-hook")

	assert.True(t, RemoveGlabHooks(hooks))
	assert.False(t, RemoveGlabHooks(hooks), "removing twice changes nothing")

	assert.False(t, GlabHookPresent(hooks, "Stop"))
	assert.False(t, GlabHookPresent(hooks, "SessionEnd"))
	assert.True(t, HookPresent(hooks, "Stop", "echo user-hook"))
}

func TestRemoveGlabHooks_RemovesTheSessionHooks(t *testing.T) {
	t.Parallel()

	hooks := map[string][]HookGroup{}
	AddHook(hooks, "SessionStart", "/usr/local/bin/glab "+sessionStartHookArgs)
	AddHook(hooks, "SessionEnd", "glab "+sessionEndSessionHookArgs)
	AddHook(hooks, "SessionStart", "glab "+legacySessionStartHookArgs)
	AddHook(hooks, "SessionEnd", "glab "+legacySessionEndSessionHookArgs)
	AddHook(hooks, "SessionStart", "echo user-hook")
	AddHook(hooks, "SessionStart", "/opt/other "+sessionStartHookArgs)

	assert.True(t, RemoveGlabHooks(hooks))
	assert.False(t, RemoveGlabHooks(hooks), "removing twice changes nothing")

	assert.NotContains(t, hooks, "SessionEnd")
	require.Len(t, hooks["SessionStart"], 2)
	assert.True(t, HookPresent(hooks, "SessionStart", "echo user-hook"))
	assert.True(t, HookPresent(hooks, "SessionStart", "/opt/other "+sessionStartHookArgs), "another program run with the same arguments is not glab's")
}

func TestInstallGlabHooks_DoesNotAddTheSessionHooks(t *testing.T) {
	t.Parallel()

	hooks := map[string][]HookGroup{}
	assert.True(t, InstallGlabHooks(hooks, false))

	assert.NotContains(t, hooks, "SessionStart", "only an MCP setup needs the session record")
	assert.False(t, HookPresent(hooks, "SessionEnd", "glab "+sessionEndSessionHookArgs))

	assert.True(t, InstallGlabHooks(hooks, true))
	assert.True(t, HookPresent(hooks, "SessionStart", "glab "+PolicyFetchHookArgs))
	assert.False(t, HookPresent(hooks, "SessionStart", "glab "+sessionStartHookArgs), "the policy hooks do not bring the session hooks")
}

func TestInstallGlabHooks_KeepsTheSessionHooksBesideThePolicyHooks(t *testing.T) {
	t.Parallel()

	hooks := map[string][]HookGroup{}
	AddHook(hooks, "SessionStart", "glab "+sessionStartHookArgs)
	AddHook(hooks, "SessionEnd", "glab "+sessionEndSessionHookArgs)

	assert.True(t, InstallGlabHooks(hooks, true))
	assert.False(t, InstallGlabHooks(hooks, true), "installing again changes nothing")

	require.Len(t, hooks["SessionStart"], 2)
	assert.True(t, HookPresent(hooks, "SessionStart", "glab "+sessionStartHookArgs))
	assert.True(t, HookPresent(hooks, "SessionStart", "glab "+PolicyFetchHookArgs))
	assert.True(t, HookPresent(hooks, "SessionEnd", "glab "+sessionEndSessionHookArgs))
	assert.True(t, HookPresent(hooks, "SessionEnd", SessionEndHookCommand))

	assert.True(t, RemoveGlabHooks(hooks))
	assert.Empty(t, hooks, "uninstall removes the session and policy SessionStart hooks together")
}

func TestGlabHookPresent_MatchesAnyGlabPath(t *testing.T) {
	t.Parallel()

	for _, command := range []string{
		"glab " + StopHookArgs,
		"glab " + legacyStopHookArgs,
		"/usr/local/bin/glab " + StopHookArgs,
		"'/Users/me/My Tools/glab' " + legacyStopHookArgs,
	} {
		hooks := map[string][]HookGroup{}
		AddHook(hooks, "Stop", command)
		assert.True(t, GlabHookPresent(hooks, "Stop"), command)
		assert.False(t, GlabHookPresent(hooks, "SessionEnd"), command)
		assert.Equal(t, MatchesGlabCommand(command, legacyStopHookArgs), LegacyHookPresent(hooks), command)
	}
}

func TestAnyGlabHookPresent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		event, command      string
		present, policyHook bool
	}{
		{name: "none", event: "Stop", command: "other-tool sync"},
		{name: "a session hook", event: "SessionEnd", command: "glab " + SessionEndHookArgs, present: true},
		{name: "a legacy session hook", event: "Stop", command: "glab " + legacyStopHookArgs, present: true},
		{name: "only a policy hook", event: "PreToolUse", command: "/opt/glab " + PolicyPreToolUseHookArgs, present: true, policyHook: true},
		{name: "only the policy SessionStart hook", event: "SessionStart", command: "glab " + PolicyFetchHookArgs, present: true, policyHook: true},
		{name: "only the session record SessionStart hook", event: "SessionStart", command: "glab " + sessionStartHookArgs, present: true},
		{name: "only the session record SessionEnd hook", event: "SessionEnd", command: "/usr/local/bin/glab " + sessionEndSessionHookArgs, present: true},
		{name: "a legacy session record hook", event: "SessionStart", command: "glab " + legacySessionStartHookArgs, present: true},
		{name: "another program with the session record arguments", event: "SessionStart", command: "/opt/other " + sessionStartHookArgs},
		{name: "a user SessionStart hook", event: "SessionStart", command: "echo user-hook"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hooks := map[string][]HookGroup{}
			AddHook(hooks, tt.event, tt.command)

			present, policyHook := AnyGlabHookPresent(hooks)

			assert.Equal(t, tt.present, present)
			assert.Equal(t, tt.policyHook, policyHook)
		})
	}
}

func TestMatchesGlabCommand(t *testing.T) {
	t.Parallel()

	for command, want := range map[string]bool{
		"glab " + StopHookArgs:                            true,
		"/usr/local/bin/glab " + StopHookArgs:             true,
		"'/Users/me/My Tools/glab' " + StopHookArgs:       true,
		`'/Users/me/it'\''s/glab' ` + StopHookArgs:        true,
		`C:\Program\glab.exe ` + StopHookArgs:             true,
		`'C:\Program Files\GLAB.EXE' ` + StopHookArgs:     true,
		"foo " + StopHookArgs:                             false,
		"/usr/bin/notglab " + StopHookArgs:                false,
		"echo glab " + StopHookArgs:                       false,
		"'/Users/me/My Tools/glab' extra " + StopHookArgs: false,
		StopHookArgs:                             false,
		"glab " + SessionEndHookArgs:             false,
		"glab " + StopHookArgs + " && echo done": false,
	} {
		assert.Equal(t, want, MatchesGlabCommand(command, StopHookArgs), command)
	}
}

func TestQuoteArg(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/usr/local/bin/glab", QuoteArg("/usr/local/bin/glab"))
	assert.Equal(t, `'/Users/me/My Tools'`, QuoteArg("/Users/me/My Tools"))
	assert.Equal(t, `'/tmp/it'\''s'`, QuoteArg("/tmp/it's"))
	assert.Equal(t, `''`, QuoteArg(""))
}

func TestHooks_UnchangedGroupsKeepTheirKeyOrder(t *testing.T) {
	foreign := `{"matcher":"","hooks":[{"type":"command","command":"/opt/glab agent hook claude-code"}]}`
	mixed := `{"matcher":"","hooks":[{"type":"command","command":"echo other"},{"type":"command","command":"glab minder session start"}]}`
	var hooks map[string][]HookGroup
	require.NoError(t, json.Unmarshal([]byte(`{"SessionStart":[`+foreign+`,`+mixed+`]}`), &hooks))

	AddHook(hooks, "Stop", StopHookCommand)
	RemoveHook(hooks, "SessionStart", "glab minder session start")
	data, err := MarshalHooks(hooks)
	require.NoError(t, err)

	assert.Equal(t,
		`{"SessionStart":[`+foreign+`,{"hooks":[{"type":"command","command":"echo other"}],"matcher":""}],"Stop":[{"hooks":[{"type":"command","command":"`+StopHookCommand+`"}]}]}`,
		string(data), "the unchanged group is written as read; the changed one is re-encoded")
}

func TestSettingsPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	t.Setenv("CLAUDE_CONFIG_DIR", "")
	path, err := SettingsPath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".claude", "settings.json"), path)

	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	path, err = SettingsPath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(configDir, "settings.json"), path, "Claude Code reads settings.json in CLAUDE_CONFIG_DIR")
}

func TestDisplayPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	assert.Equal(t, "~/.claude/settings.json", DisplayPath(filepath.Join(home, ".claude", "settings.json")))
	assert.Equal(t, "/elsewhere/settings.json", DisplayPath("/elsewhere/settings.json"))

	t.Setenv("HOME", home+"/")
	assert.Equal(t, "~/.claude/settings.json", DisplayPath(filepath.Join(home, ".claude", "settings.json")), "a HOME with a trailing slash")

	t.Setenv("HOME", home)
	assert.Equal(t, filepath.Join(home, ".claude", "settings.json"), displayPath("windows", filepath.Join(home, ".claude", "settings.json")), "Windows paths are not shortened to ~/")
}

func TestInstallGlabHooks_PolicyHooks(t *testing.T) {
	t.Parallel()

	hooks := map[string][]HookGroup{}
	assert.True(t, InstallGlabHooks(hooks, true))
	assert.False(t, InstallGlabHooks(hooks, true), "installing again changes nothing")
	assert.False(t, InstallGlabHooks(hooks, false), "a setup without policies keeps them")

	assert.True(t, HookPresent(hooks, "SessionStart", "glab minder policy fetch --hook"))
	assert.Equal(t, "startup|resume|clear", hooks["SessionStart"][0].Matcher, "a compaction does not wait for a refresh")

	hooks["SessionStart"][0].Matcher = ""
	assert.True(t, InstallGlabHooks(hooks, false), "a policy hook without the matcher is replaced")
	assert.Len(t, hooks["SessionStart"], 1)
	assert.Equal(t, "startup|resume|clear", hooks["SessionStart"][0].Matcher)
	assert.True(t, HookPresent(hooks, "PreToolUse", "glab minder policy pre-tool-use"))
	assert.True(t, GlabHookPresent(hooks, "PreToolUse"))
	assert.False(t, LegacyHookPresent(hooks), "policy hooks have no legacy form")

	AddHook(hooks, "PreToolUse", "/opt/glab/bin/glab "+PolicyPreToolUseHookArgs)
	assert.True(t, InstallGlabHooks(hooks, false), "a duplicate is replaced, even without policies")
	assert.Len(t, hooks["PreToolUse"], 1)

	RemoveHook(hooks, "SessionStart", "glab "+PolicyFetchHookArgs)
	assert.True(t, InstallGlabHooks(hooks, false), "the policy hooks are installed as a pair")
	assert.True(t, HookPresent(hooks, "SessionStart", "glab "+PolicyFetchHookArgs))
	RemoveHook(hooks, "PreToolUse", "glab "+PolicyPreToolUseHookArgs)
	assert.True(t, InstallGlabHooks(hooks, false), "the policy hooks are installed as a pair")
	assert.True(t, HookPresent(hooks, "PreToolUse", "glab "+PolicyPreToolUseHookArgs))

	assert.True(t, RemoveGlabHooks(hooks))
	assert.Empty(t, hooks)
}
