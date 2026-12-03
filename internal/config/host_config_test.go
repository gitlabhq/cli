//go:build !integration

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHostUsesKeyring(t *testing.T) {
	t.Setenv("GLAB_USE_KEYRING", "")
	t.Setenv("USE_KEYRING", "")

	t.Run("the host entry sets use_keyring", func(t *testing.T) {
		cfg := NewFromString("---\nhosts:\n  gitlab.example.com:\n    use_keyring: \"true\"\n")

		assert.True(t, HostUsesKeyring(cfg, "gitlab.example.com"))
		assert.False(t, HostUsesKeyring(cfg, "other.example.com"))
	})

	t.Run("a top-level use_keyring does not count", func(t *testing.T) {
		cfg := NewFromString("---\nuse_keyring: \"true\"\nhosts:\n  gitlab.example.com:\n    user: someone\n")

		assert.False(t, HostUsesKeyring(cfg, "gitlab.example.com"))
	})

	t.Run("GLAB_USE_KEYRING does not count", func(t *testing.T) {
		t.Setenv("GLAB_USE_KEYRING", "true")
		cfg := NewFromString("---\nhosts:\n  gitlab.example.com:\n    user: someone\n")

		assert.False(t, HostUsesKeyring(cfg, "gitlab.example.com"))
	})
}

func TestHasExplicitValue(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		env  map[string]string
		want bool
	}{
		{name: "nothing sets it, so the default does not count", yaml: "---\nhosts: {}\n"},
		{name: "the host entry sets it", yaml: "---\nhosts:\n  gitlab.example.com:\n    api_protocol: https\n", want: true},
		{name: "the host entry sets a value other than the default", yaml: "---\nhosts:\n  gitlab.example.com:\n    api_protocol: http\n", want: true},
		{name: "another host's entry does not count", yaml: "---\nhosts:\n  other.example.com:\n    api_protocol: http\n"},
		{name: "the top-level config sets it", yaml: "---\napi_protocol: http\n", want: true},
		{name: "the host entry sets another key", yaml: "---\nhosts:\n  gitlab.example.com:\n    user: someone\n"},
		{name: "GLAB_API_PROTOCOL", yaml: "---\nhosts: {}\n", env: map[string]string{"GLAB_API_PROTOCOL": "https"}, want: true},
		{name: "API_PROTOCOL", yaml: "---\nhosts: {}\n", env: map[string]string{"API_PROTOCOL": "https"}, want: true},
		{name: "CI_SERVER_PROTOCOL without CI auto-login", yaml: "---\nhosts: {}\n", env: map[string]string{"CI_SERVER_PROTOCOL": "http"}},
		{
			name: "CI_SERVER_PROTOCOL under CI auto-login",
			yaml: "---\nhosts: {}\n",
			env:  map[string]string{"CI_SERVER_PROTOCOL": "http", "GLAB_ENABLE_CI_AUTOLOGIN": "true", "GITLAB_CI": "true"},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"GLAB_API_PROTOCOL", "API_PROTOCOL", "CI_SERVER_PROTOCOL", "GLAB_ENABLE_CI_AUTOLOGIN", "GITLAB_CI"} {
				t.Setenv(name, "")
			}
			for name, value := range tc.env {
				t.Setenv(name, value)
			}

			assert.Equal(t, tc.want, HasExplicitValue(NewFromString(tc.yaml), "gitlab.example.com", "api_protocol"))
		})
	}
}
