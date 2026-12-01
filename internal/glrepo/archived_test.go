//go:build !integration

package glrepo

import (
	"context"
	"fmt"
	"testing"
	"time"

	"git.sr.ht/~timofurrer/ugh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"

	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

func stubSetRemoteResolution(t *testing.T) {
	t.Helper()
	original := git.SetRemoteResolution
	t.Cleanup(func() { git.SetRemoteResolution = original })
	git.SetRemoteResolution = func(_, _ string) error { return nil }
}

func resolvedRemotesForProjects(t *testing.T, projects ...gitlab.Project) *ResolvedRemotes {
	t.Helper()
	resolved := &ResolvedRemotes{network: projects}
	for _, project := range projects {
		repo, err := FromFullName(project.PathWithNamespace, "gitlab.com", nil)
		require.NoError(t, err)
		resolved.remotes = append(resolved.remotes, &Remote{Remote: &git.Remote{Name: repo.RepoOwner()}, Repo: repo})
	}
	return resolved
}

func TestHeadRepo_ArchivedProjects(t *testing.T) {
	stubSetRemoteResolution(t)

	for _, tt := range []struct {
		name        string
		projects    []gitlab.Project
		remoteOwner string
		want        string
		wantErr     string
	}{
		{name: "archived upstream and active fork", projects: []gitlab.Project{
			{PathWithNamespace: "upstream/project", HTTPURLToRepo: "https://gitlab.com/upstream/project", Archived: true},
			{PathWithNamespace: "fork/project", HTTPURLToRepo: "https://gitlab.com/fork/project"},
		}, want: "fork/project"},
		{name: "archived first remote with two active projects", projects: []gitlab.Project{
			{PathWithNamespace: "upstream/project", HTTPURLToRepo: "https://gitlab.com/upstream/project", Archived: true},
			{PathWithNamespace: "fork/project", HTTPURLToRepo: "https://gitlab.com/fork/project"},
			{PathWithNamespace: "other/project", HTTPURLToRepo: "https://gitlab.com/other/project"},
		}, remoteOwner: "Upstream", want: "fork/project"},
		{name: "all archived", projects: []gitlab.Project{
			{PathWithNamespace: "upstream/project", HTTPURLToRepo: "https://gitlab.com/upstream/project", Archived: true},
			{PathWithNamespace: "fork/project", HTTPURLToRepo: "https://gitlab.com/fork/project", Archived: true},
		}, wantErr: "no non-archived GitLab Projects found from remotes"},
		{name: "single archived project", projects: []gitlab.Project{
			{PathWithNamespace: "upstream/project", HTTPURLToRepo: "https://gitlab.com/upstream/project", Archived: true},
		}, wantErr: "no non-archived GitLab Projects found from remotes"},
		{name: "active project", projects: []gitlab.Project{
			{PathWithNamespace: "upstream/project", HTTPURLToRepo: "https://gitlab.com/upstream/project"},
		}, want: "upstream/project"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resolved := resolvedRemotesForProjects(t, tt.projects...)
			if tt.remoteOwner != "" {
				resolved.remotes[0].Repo = NewWithHost(tt.remoteOwner, "project", "gitlab.com")
			}
			ios := iostreams.New(iostreams.WithStdout(nil, false), iostreams.WithStderr(nil, false))

			got, err := resolved.HeadRepo(t.Context(), ios)

			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.FullName())
		})
	}
}

func TestHeadRepo_RejectsArchivedForks(t *testing.T) {
	for _, tt := range []struct {
		name        string
		forks       int
		interactive bool
	}{
		{name: "one archived fork", forks: 1},
		{name: "two archived forks", forks: 2},
		{name: "one archived fork in interactive mode", forks: 1, interactive: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			original := git.SetRemoteResolution
			t.Cleanup(func() { git.SetRemoteResolution = original })
			git.SetRemoteResolution = func(_, _ string) error {
				t.Fatal("saved a head remote resolution")
				return nil
			}

			tc := gitlabtesting.NewTestClient(t)
			resolved := &ResolvedRemotes{apiClient: tc.Client}
			for i := range tt.forks {
				parent := fmt.Sprintf("upstream-%d/project", i)
				owner := fmt.Sprintf("fork-%d", i)
				tc.MockProjects.EXPECT().GetProject(parent, gomock.Any()).Return(&gitlab.Project{
					PathWithNamespace: parent, HTTPURLToRepo: "https://gitlab.com/" + parent,
				}, nil, nil)
				resolved.remotes = append(resolved.remotes, &Remote{
					Remote: &git.Remote{Name: owner}, Repo: NewWithHost(owner, "project", "gitlab.com"),
				})
				resolved.network = append(resolved.network, gitlab.Project{
					PathWithNamespace: owner + "/project", HTTPURLToRepo: "https://gitlab.com/" + owner + "/project",
					Archived: true, ForkedFromProject: &gitlab.ForkParent{PathWithNamespace: parent},
				})
			}
			ios := iostreams.New(iostreams.WithStdout(nil, false), iostreams.WithStderr(nil, false))

			if tt.interactive {
				var cleanup func()
				ios, cleanup = testIOStreamsWithConsole(t, ugh.New(t))
				t.Cleanup(cleanup)
				require.True(t, ios.PromptEnabled())
			}

			got, err := resolved.HeadRepo(t.Context(), ios)

			require.EqualError(t, err, "all local GitLab remotes are archived; specify a push target with --head")
			assert.Nil(t, got)
		})
	}
}

func TestHeadRepo_ArchivedForkParentSkipsPrompt(t *testing.T) {
	stubSetRemoteResolution(t)
	tc := gitlabtesting.NewTestClient(t)
	tc.MockProjects.EXPECT().GetProject("upstream/project", gomock.Any()).Return(&gitlab.Project{
		PathWithNamespace: "upstream/project", HTTPURLToRepo: "https://gitlab.com/upstream/project", Archived: true,
	}, nil, nil)
	resolved := &ResolvedRemotes{
		apiClient: tc.Client,
		remotes:   Remotes{{Remote: &git.Remote{Name: "origin"}, Repo: NewWithHost("fork", "project", "gitlab.com")}},
		network: []gitlab.Project{{
			PathWithNamespace: "fork/project", HTTPURLToRepo: "https://gitlab.com/fork/project",
			ForkedFromProject: &gitlab.ForkParent{PathWithNamespace: "upstream/project"},
		}},
	}
	ios, cleanup := testIOStreamsWithConsole(t, ugh.New(t))
	t.Cleanup(cleanup)
	require.True(t, ios.PromptEnabled())

	// Nobody answers the console, so a prompt blocks until the deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	got, err := resolved.HeadRepo(ctx, ios)

	require.NoError(t, err, "HeadRepo prompted although the fork parent is archived")
	assert.Equal(t, "fork/project", got.FullName())
}

func TestHeadRepo_PromptOmitsArchivedProjects(t *testing.T) {
	stubSetRemoteResolution(t)

	// The prompt lists the archived fork parent first unless it is filtered out.
	// Down wraps around, so index 2 is the first option again only when two options are left.
	for _, tt := range []struct {
		index int
		want  string
	}{
		{index: 0, want: "fork/project"},
		{index: 1, want: "other/project"},
		{index: 2, want: "fork/project"},
	} {
		t.Run(fmt.Sprintf("select index %d", tt.index), func(t *testing.T) {
			tc := gitlabtesting.NewTestClient(t)
			tc.MockProjects.EXPECT().GetProject("upstream/project", gomock.Any()).Return(&gitlab.Project{
				PathWithNamespace: "upstream/project", HTTPURLToRepo: "https://gitlab.com/upstream/project", Archived: true,
			}, nil, nil)
			resolved := &ResolvedRemotes{
				apiClient: tc.Client,
				remotes: Remotes{
					{Remote: &git.Remote{Name: "origin"}, Repo: NewWithHost("fork", "project", "gitlab.com")},
					{Remote: &git.Remote{Name: "other"}, Repo: NewWithHost("other", "project", "gitlab.com")},
				},
				network: []gitlab.Project{
					{
						PathWithNamespace: "fork/project", HTTPURLToRepo: "https://gitlab.com/fork/project",
						ForkedFromProject: &gitlab.ForkParent{PathWithNamespace: "upstream/project"},
					},
					{PathWithNamespace: "other/project", HTTPURLToRepo: "https://gitlab.com/other/project"},
				},
			}
			c := ugh.New(t)
			c.Expect(ugh.SelectRegexp("Which should be the head repository")).Do(ugh.SelectIndex(tt.index))
			ios, cleanup := testIOStreamsWithConsole(t, c)
			t.Cleanup(cleanup)

			got, err := resolved.HeadRepo(t.Context(), ios)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got.FullName())
		})
	}
}

func TestHeadRepo_PromptErrorsWhenAllArchived(t *testing.T) {
	stubSetRemoteResolution(t)
	resolved := resolvedRemotesForProjects(t,
		gitlab.Project{PathWithNamespace: "upstream/project", HTTPURLToRepo: "https://gitlab.com/upstream/project", Archived: true},
		gitlab.Project{PathWithNamespace: "fork/project", HTTPURLToRepo: "https://gitlab.com/fork/project", Archived: true},
	)
	ios, cleanup := testIOStreamsWithConsole(t, ugh.New(t))
	t.Cleanup(cleanup)
	require.True(t, ios.PromptEnabled())

	// Nobody answers the console, so a prompt blocks until the deadline.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	got, err := resolved.HeadRepo(ctx, ios)

	require.EqualError(t, err, "no non-archived GitLab Projects found from remotes")
	assert.Nil(t, got)
}
