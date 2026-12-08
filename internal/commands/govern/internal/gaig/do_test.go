//go:build !integration

package gaig

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
)

func TestDo_KeepsTheMessageOfA404(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		status      int
		body        string
		wantMessage string
	}{
		{name: "json message", status: http.StatusNotFound, body: `{"message":"404 AI agent governance Not Found"}`, wantMessage: "404 AI agent governance Not Found"},
		{name: "plain body", status: http.StatusNotFound, body: `not json`, wantMessage: "not json"},
		{name: "empty body", status: http.StatusNotFound, wantMessage: "Not Found"},
		{name: "other status", status: http.StatusForbidden, body: `{"message":"403 Forbidden"}`, wantMessage: "{message: 403 Forbidden}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			t.Cleanup(server.Close)
			lab, err := gitlab.NewClient("token", gitlab.WithBaseURL(server.URL+"/api/v4"))
			require.NoError(t, err)
			client, err := api.NewClient(
				func(*http.Client) (gitlab.AuthSource, error) {
					return gitlab.AccessTokenAuthSource{Token: "token"}, nil
				},
				api.WithGitLabClient(lab),
			)
			require.NoError(t, err)
			req, err := lab.NewRequest(http.MethodPost, "projects/1/ai_agent/sessions", nil, nil)
			require.NoError(t, err)

			err = Do(client, req, nil)

			require.Error(t, err)
			assert.Equal(t, tt.status, gitlab.StatusCode(err))
			var resp *gitlab.ErrorResponse
			require.ErrorAs(t, err, &resp)
			assert.Equal(t, tt.wantMessage, resp.Message)
		})
	}
}
