//go:build !integration

package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/cli/internal/config"
)

func TestNewClientFromConfig_WithAPIBaseURL(t *testing.T) {
	t.Setenv("GITLAB_TOKEN", "")
	const host = "gitlab.example.com"

	tests := []struct {
		name      string
		opts      []FromConfigOption
		isGraphQL bool
		want      string
	}{
		{name: "without the option", want: "https://gitlab.example.com/api/v4/"},
		{name: "an empty URL keeps the settings", opts: []FromConfigOption{WithAPIBaseURL("")}, want: "https://gitlab.example.com/api/v4/"},
		{name: "replaces the REST endpoint", opts: []FromConfigOption{WithAPIBaseURL("http://gitlab.example.com/gitlab/api/v4/")}, want: "http://gitlab.example.com/gitlab/api/v4/"},
		{name: "leaves GraphQL alone", opts: []FromConfigOption{WithAPIBaseURL("http://gitlab.example.com/gitlab/api/v4/")}, isGraphQL: true, want: "https://gitlab.example.com/api/graphql/"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewClientFromConfig(host, config.NewBlankConfig(), tc.isGraphQL, "glab-test", tc.opts...)
			require.NoError(t, err)

			assert.Equal(t, tc.want, client.BaseURL())
		})
	}
}
