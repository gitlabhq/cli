//go:build !integration

package gaig

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
)

func TestGovernanceOn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    string
		want    bool
		wantErr bool
	}{
		{name: "on", status: http.StatusOK, body: `{"id":1,"ai_governance_enabled":true}`, want: true},
		{name: "off", status: http.StatusOK, body: `{"id":1,"ai_governance_enabled":false}`},
		{name: "not returned", status: http.StatusOK, body: `{"id":1}`},
		{name: "project not found", status: http.StatusNotFound, body: `{}`},
		{name: "forbidden", status: http.StatusForbidden, body: `{}`},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{}`, wantErr: true},
		{name: "server error", status: http.StatusInternalServerError, body: `{}`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/v4/projects/group%2Fsub%2Fproject", r.URL.EscapedPath())
				w.Header().Set("Content-Type", "application/json")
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

			on, err := GovernanceOn(t.Context(), client, "group/sub/project")

			assert.Equal(t, tt.want, on)
			assert.Equal(t, tt.wantErr, err != nil, err)
			assert.Equal(t, int32(1), requests.Load(), "no retries")
		})
	}
}
