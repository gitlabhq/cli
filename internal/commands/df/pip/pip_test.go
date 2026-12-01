//go:build !integration

package pip

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestNewCmdUse(t *testing.T) {
	t.Parallel()
	cmd := NewCmd(cmdtest.NewTestFactory(nil))
	assert.Equal(t, "pip <pip args>", cmd.Use)
}

func TestEachNameRunsItsOwnBinary(t *testing.T) {
	for cli, want := range map[string][]string{
		"pip install six":            {"/usr/bin/pip", "install", "six"},
		"pip3 install six":           {"/usr/bin/pip3", "install", "six"},
		"python -m pip install six":  {"/usr/bin/python", "-m", "pip", "install", "six"},
		"python3 -m pip install six": {"/usr/bin/python3", "-m", "pip", "install", "six"},
	} {
		t.Run(cli, func(t *testing.T) {
			t.Chdir(t.TempDir())
			srv := httptest.NewServer(http.NotFoundHandler())
			t.Cleanup(srv.Close)
			client, err := gitlab.NewClient("token", gitlab.WithBaseURL(srv.URL+"/api/v4"))
			require.NoError(t, err)
			exec := cmdtest.NewMockExecutor(gomock.NewController(t))
			exec.EXPECT().LookPath(gomock.Any()).DoAndReturn(func(file string) (string, error) { return "/usr/bin/" + file, nil })
			exec.EXPECT().ExecWithIO(gomock.Any(), want[0], want[1:], gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			run := cmdtest.SetupCmdForTest(t, func(f cmdutils.Factory) *cobra.Command {
				root := &cobra.Command{Use: "glab", SilenceErrors: true, SilenceUsage: true}
				root.AddCommand(NewCmd(f))
				return root
			}, false, cmdtest.WithExecutor(exec), cmdtest.WithBaseRepo("g", "p", "gitlab.com"), cmdtest.WithGitLabClient(client))

			_, err = run(cli)

			require.NoError(t, err)
		})
	}
}
