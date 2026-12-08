//go:build !integration

package api

import (
	"encoding/json"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
	gitlabtesting "gitlab.com/gitlab-org/api/client-go/v3/testing"
)

func TestJobSort_EqualCreatedAtUsesAscendingID(t *testing.T) {
	t.Parallel()

	createdAt := time.Date(2026, time.July, 27, 12, 0, 0, 0, time.UTC)
	jobs := []*gitlab.Job{
		{ID: 30, CreatedAt: &createdAt},
		{ID: 10, CreatedAt: &createdAt},
		{ID: 20, CreatedAt: &createdAt},
	}

	sort.Sort(jobSort{Jobs: jobs})

	assert.Equal(t, int64(10), jobs[0].ID)
	assert.Equal(t, int64(20), jobs[1].ID)
	assert.Equal(t, int64(30), jobs[2].ID)
}

func TestBridgeSort_EqualCreatedAtUsesAscendingID(t *testing.T) {
	t.Parallel()

	createdAt := time.Date(2026, time.July, 27, 12, 0, 0, 0, time.UTC)
	bridges := []*gitlab.Bridge{
		{ID: 30, CreatedAt: &createdAt},
		{ID: 10, CreatedAt: &createdAt},
		{ID: 20, CreatedAt: &createdAt},
	}

	sort.Sort(bridgeSort{Bridges: bridges})

	assert.Equal(t, int64(10), bridges[0].ID)
	assert.Equal(t, int64(20), bridges[1].ID)
	assert.Equal(t, int64(30), bridges[2].ID)
}

func TestPipelineStageNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		projectErr error
		pages      []string
		want       []string
		wantError  string
	}{
		{
			name: "keeps stage order across pages",
			pages: []string{
				`{"data":{"project":{"pipeline":{"stages":{"nodes":[{"name":"test"}],"pageInfo":{"endCursor":"next","hasNextPage":true}}}}}}`,
				`{"data":{"project":{"pipeline":{"stages":{"nodes":[{"name":"deploy"}]}}}}}`,
			},
			want: []string{"test", "deploy"},
		},
		{
			name:      "GraphQL error in successful HTTP response",
			pages:     []string{`{"errors":[{"message":"stages unavailable"}]}`},
			wantError: "stages unavailable",
		},
		{
			name:      "null project",
			pages:     []string{`{"data":{"project":null}}`},
			wantError: "pipeline stages are unavailable",
		},
		{
			name:      "null pipeline",
			pages:     []string{`{"data":{"project":{"pipeline":null}}}`},
			wantError: "pipeline stages are unavailable",
		},
		{
			name:      "null stages",
			pages:     []string{`{"data":{"project":{"pipeline":{"stages":null}}}}`},
			wantError: "pipeline stages are unavailable",
		},
		{
			name: "repeated cursor",
			pages: []string{
				`{"data":{"project":{"pipeline":{"stages":{"pageInfo":{"endCursor":"next","hasNextPage":true}}}}}}`,
				`{"data":{"project":{"pipeline":{"stages":{"pageInfo":{"endCursor":"next","hasNextPage":true}}}}}}`,
			},
			wantError: "pipeline stage pagination did not advance",
		},
		{
			name:       "lookup failed",
			projectErr: errors.New("project unavailable"),
			wantError:  "project unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client := gitlabtesting.NewTestClient(t)
			client.MockProjects.EXPECT().GetProject(int64(12), gomock.Any(), gomock.Any()).
				Return(&gitlab.Project{PathWithNamespace: "group/project"}, nil, tc.projectErr)

			var calls []any
			for index, page := range tc.pages {
				calls = append(calls, client.MockGraphQL.EXPECT().
					Do(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					DoAndReturn(func(query gitlab.GraphQLQuery, response any, _ ...gitlab.RequestOptionFunc) (*gitlab.Response, error) {
						assert.Equal(t, "group/project", query.Variables["path"])
						assert.Equal(t, "7", query.Variables["iid"])
						if index == 0 {
							assert.Nil(t, query.Variables["after"])
						} else {
							assert.Equal(t, "next", query.Variables["after"])
						}
						return nil, json.Unmarshal([]byte(page), response)
					}))
			}
			gomock.InOrder(calls...)

			got, err := PipelineStageNames(t.Context(), client.Client, 12, 7)
			if tc.wantError != "" {
				require.EqualError(t, err, tc.wantError)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
