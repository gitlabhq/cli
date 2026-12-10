//go:build !integration

package create

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/testing/cmdtest"
)

func TestRunnerCreateProject(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "")
	t.Setenv("GITLAB_REPO", "")

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClient(client), cmdtest.WithBaseRepo("owner", "project", ""))

	gomock.InOrder(
		tc.MockProjects.EXPECT().GetProject("owner/project", &gitlab.GetProjectOptions{}, gomock.Any()).Return(&gitlab.Project{ID: 12}, nil, nil),
		tc.MockUsers.EXPECT().CreateUserRunner(&gitlab.CreateUserRunnerOptions{
			RunnerType: new("project_type"),
			ProjectID:  new(int64(12)),
		}, gomock.Any()).Return(&gitlab.UserRunner{ID: 3, Token: "test-runner-token", TokenExpiresAt: new(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC))}, nil, nil),
	)

	out, err := exec("")
	require.NoError(t, err)
	assert.Equal(t, "Created runner 3\nAuthentication token: test-runner-token\nToken expires at: 2027-01-02T03:04:05Z\n", out.String())
	assert.Equal(t, "Warning: Save the runner authentication token securely. You cannot retrieve it again.\n", out.Stderr())
}

func TestRunnerCreateProjectWithGroupEnvironment(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "env-group")
	t.Setenv("GITLAB_REPO", "")

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClient(client), cmdtest.WithBaseRepo("owner", "project", ""))

	gomock.InOrder(
		tc.MockProjects.EXPECT().GetProject("owner/project", &gitlab.GetProjectOptions{}, gomock.Any()).Return(&gitlab.Project{ID: 12}, nil, nil),
		tc.MockUsers.EXPECT().CreateUserRunner(&gitlab.CreateUserRunnerOptions{
			RunnerType: new("project_type"),
			ProjectID:  new(int64(12)),
		}, gomock.Any()).Return(&gitlab.UserRunner{ID: 3, Token: "test-runner-token"}, nil, nil),
	)

	out, err := exec("")
	require.NoError(t, err)
	assert.Contains(t, out.String(), "Created runner 3\n")
}

func TestRunnerCreateRepoOverride(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "env-group")
	t.Setenv("GITLAB_REPO", "https://gitlab.example.org/env/project")

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClientFunc(func(host string) (*api.Client, error) {
		assert.Equal(t, "gitlab.example.com", host)
		return client, nil
	}), cmdtest.WithBaseRepo("local", "project", "gitlab.com"))

	gomock.InOrder(
		tc.MockProjects.EXPECT().GetProject("other/subgroup/project", &gitlab.GetProjectOptions{}, gomock.Any()).Return(&gitlab.Project{ID: 42}, nil, nil),
		tc.MockUsers.EXPECT().CreateUserRunner(&gitlab.CreateUserRunnerOptions{
			RunnerType:      new("project_type"),
			ProjectID:       new(int64(42)),
			Description:     new("project CI"),
			Paused:          new(true),
			Locked:          new(false),
			RunUntagged:     new(false),
			TagList:         new([]string{"docker", "linux", "amd64"}),
			AccessLevel:     new("ref_protected"),
			MaximumTimeout:  new(int64(900)),
			MaintenanceNote: new("CI team"),
		}, gomock.Any()).Return(&gitlab.UserRunner{ID: 4, Token: "test-runner-token"}, nil, nil),
	)

	out, err := exec(`-R https://gitlab.example.com/other/subgroup/project --description "project CI" --pause --locked=false --run-untagged=false --tag docker,linux --tag amd64 --access-level ref_protected --maximum-timeout 900 --maintenance-note "CI team" --output json`)
	require.NoError(t, err)
	var runner gitlab.UserRunner
	require.NoError(t, json.Unmarshal([]byte(out.String()), &runner))
	assert.Equal(t, int64(4), runner.ID)
	assert.Equal(t, "test-runner-token", runner.Token)
	assert.Nil(t, runner.TokenExpiresAt)
	assert.Empty(t, out.Stderr())
}

func TestRunnerCreateRepoOverrideFromEnvironment(t *testing.T) {
	t.Setenv("GITLAB_REPO", "https://gitlab.example.com/other/project")
	t.Setenv("GITLAB_GROUP", "env-group")

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClientFunc(func(host string) (*api.Client, error) {
		assert.Equal(t, "gitlab.example.com", host)
		return client, nil
	}), cmdtest.WithBaseRepo("local", "project", "gitlab.com"))

	gomock.InOrder(
		tc.MockProjects.EXPECT().GetProject("other/project", &gitlab.GetProjectOptions{}, gomock.Any()).Return(&gitlab.Project{ID: 42}, nil, nil),
		tc.MockUsers.EXPECT().CreateUserRunner(&gitlab.CreateUserRunnerOptions{
			RunnerType: new("project_type"),
			ProjectID:  new(int64(42)),
		}, gomock.Any()).Return(&gitlab.UserRunner{ID: 4, Token: "test-runner-token"}, nil, nil),
	)

	out, err := exec("")
	require.NoError(t, err)
	assert.Equal(t, "Created runner 4\nAuthentication token: test-runner-token\n", out.String())
}

func TestRunnerCreateScopeConflictWithRepoOverrideFromEnvironment(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "")
	t.Setenv("GITLAB_REPO", "https://gitlab.example.com/other/project")

	for _, args := range []string{"--group owner", "--instance"} {
		t.Run(args, func(t *testing.T) {
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClientFunc(func(string) (*api.Client, error) {
				t.Fatal("unexpected API client lookup")
				return nil, nil
			}))
			out, err := exec(args)
			require.ErrorContains(t, err, "unset GITLAB_REPO")
			assert.Empty(t, out.String())
		})
	}
}

func TestRunnerCreateGroup(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "")
	t.Setenv("GITLAB_REPO", "")

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClient(client), cmdtest.WithBaseRepoError(errors.New("no repository")))

	gomock.InOrder(
		tc.MockGroups.EXPECT().GetGroup("owner/subgroup", &gitlab.GetGroupOptions{
			WithProjects: new(false), //nolint:staticcheck // The v4 request must opt out of the project payload.
		}, gomock.Any()).Return(&gitlab.Group{ID: 23}, nil, nil),
		tc.MockUsers.EXPECT().CreateUserRunner(&gitlab.CreateUserRunnerOptions{
			RunnerType: new("group_type"),
			GroupID:    new(int64(23)),
		}, gomock.Any()).Return(&gitlab.UserRunner{ID: 5, Token: "test-runner-token"}, nil, nil),
	)

	out, err := exec("--group owner/subgroup")
	require.NoError(t, err)
	assert.Equal(t, "Created runner 5\nAuthentication token: test-runner-token\n", out.String())
	assert.Contains(t, out.Stderr(), "You cannot retrieve it again.")
}

func TestRunnerCreateInstance(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "env-group")
	t.Setenv("GITLAB_REPO", "")

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClient(client), cmdtest.WithBaseRepoError(errors.New("no repository")))

	tc.MockUsers.EXPECT().CreateUserRunner(&gitlab.CreateUserRunnerOptions{
		RunnerType: new("instance_type"),
	}, gomock.Any()).Return(&gitlab.UserRunner{ID: 6, Token: "test-runner-token"}, nil, nil)

	out, err := exec("--instance")
	require.NoError(t, err)
	assert.Equal(t, "Created runner 6\nAuthentication token: test-runner-token\n", out.String())
	assert.Contains(t, out.Stderr(), "You cannot retrieve it again.")
}

func TestRunnerCreateInvalidFlags(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "")
	t.Setenv("GITLAB_REPO", "")

	tests := []struct {
		name string
		args string
		want string
	}{
		{"project and group", "-R owner/project --group owner", "none of the others can be"},
		{"project and instance", "-R owner/project --instance", "none of the others can be"},
		{"group and instance", "--group owner --instance", "none of the others can be"},
		{"empty repository override", "--repo=", "--repo requires a project"},
		{"invalid repository override", "--repo invalid", "expected the"},
		{"empty group", "--group=", "--group requires a group"},
		{"independent project ID", "-R owner/project --project-id 5", "unknown flag: --project-id"},
		{"independent runner type", "--runner-type project_type", "unknown flag: --runner-type"},
		{"invalid access level", "--instance --access-level invalid", "must be one of"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exec := cmdtest.SetupCmdForTest(t, NewCmd, false)
			_, err := exec(tt.args)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestRunnerCreateLookupFailure(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "")
	t.Setenv("GITLAB_REPO", "")

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClient(client))
	lookupErr := errors.New("group not found")
	tc.MockGroups.EXPECT().GetGroup("owner/missing", &gitlab.GetGroupOptions{
		WithProjects: new(false), //nolint:staticcheck // The v4 request must opt out of the project payload.
	}, gomock.Any()).Return(nil, nil, lookupErr)

	out, err := exec("--group owner/missing")
	require.ErrorIs(t, err, lookupErr)
	var exitErr *cmdutils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, `failed to look up group "owner/missing"`, exitErr.Details)
	assert.Empty(t, out.String())
}

func TestRunnerCreateProjectOverrideLookupFailure(t *testing.T) {
	t.Parallel()

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClient(client), cmdtest.WithBaseRepo("local", "project", ""))
	lookupErr := errors.New("project not found")
	tc.MockProjects.EXPECT().GetProject("other/missing", &gitlab.GetProjectOptions{}, gomock.Any()).Return(nil, nil, lookupErr)

	out, err := exec("--repo other/missing")
	require.ErrorIs(t, err, lookupErr)
	var exitErr *cmdutils.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, `failed to look up project "other/missing"`, exitErr.Details)
	assert.Empty(t, out.String())
}

func TestRunnerCreateMissingProject(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "")
	t.Setenv("GITLAB_REPO", "")

	repoErr := errors.New("no repository")
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithBaseRepoError(repoErr))

	out, err := exec("")
	require.ErrorIs(t, err, repoErr)
	require.ErrorContains(t, err, "select a project with --repo")
	assert.Empty(t, out.String())
}

func TestRunnerCreateAPIFailure(t *testing.T) {
	t.Setenv("GITLAB_GROUP", "")
	t.Setenv("GITLAB_REPO", "")

	tc := gitlabtesting.NewTestClient(t)
	client := cmdtest.NewTestApiClient(t, nil, "", "", api.WithGitLabClient(tc.Client))
	exec := cmdtest.SetupCmdForTest(t, NewCmd, false, cmdtest.WithApiClient(client))
	createErr := errors.New("runner creation denied")
	tc.MockUsers.EXPECT().CreateUserRunner(&gitlab.CreateUserRunnerOptions{
		RunnerType: new("instance_type"),
	}, gomock.Any()).Return(nil, nil, createErr)

	out, err := exec("--instance")
	require.ErrorIs(t, err, createErr)
	assert.Empty(t, out.String())
}
