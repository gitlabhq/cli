package api

import (
	"context"
	"errors"
	"sort"
	"strconv"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

func PlayOrRetryJobs(client *gitlab.Client, pid any, jobID int64, status string) (*gitlab.Job, error) {
	switch status {
	case "pending", "running":
		return nil, nil
	case "manual":
		j, _, err := client.Jobs.PlayJob(pid, jobID, &gitlab.PlayJobOptions{})
		if err != nil {
			return nil, err
		}
		return j, nil
	default:

		j, _, err := client.Jobs.RetryJob(pid, jobID)
		if err != nil {
			return nil, err
		}

		return j, nil
	}
}

type jobSort struct {
	Jobs []*gitlab.Job
}

func (s jobSort) Len() int      { return len(s.Jobs) }
func (s jobSort) Swap(i, j int) { s.Jobs[i], s.Jobs[j] = s.Jobs[j], s.Jobs[i] }
func (s jobSort) Less(i, j int) bool {
	if s.Jobs[i].CreatedAt.Equal(*s.Jobs[j].CreatedAt) {
		return s.Jobs[i].ID < s.Jobs[j].ID
	}
	return s.Jobs[i].CreatedAt.Before(*s.Jobs[j].CreatedAt)
}

type bridgeSort struct {
	Bridges []*gitlab.Bridge
}

func (s bridgeSort) Len() int      { return len(s.Bridges) }
func (s bridgeSort) Swap(i, j int) { s.Bridges[i], s.Bridges[j] = s.Bridges[j], s.Bridges[i] }
func (s bridgeSort) Less(i, j int) bool {
	if s.Bridges[i].CreatedAt.Equal(*s.Bridges[j].CreatedAt) {
		return s.Bridges[i].ID < s.Bridges[j].ID
	}
	return s.Bridges[i].CreatedAt.Before(*s.Bridges[j].CreatedAt)
}

// PipelineJobsWithID returns a list of jobs in a pipeline for a id.
// The jobs are returned in the order in which they were created
func PipelineJobsWithID(client *gitlab.Client, pid any, ppid int64) ([]*gitlab.Job, []*gitlab.Bridge, error) {
	opts := &gitlab.ListJobsOptions{
		ListOptions: gitlab.ListOptions{
			PerPage: 500,
		},
	}
	jobsList, err := gitlab.ScanAndCollect(func(p gitlab.PaginationOptionFunc) ([]*gitlab.Job, *gitlab.Response, error) {
		return client.Jobs.ListPipelineJobs(pid, ppid, opts, p)
	})
	if err != nil {
		return nil, nil, err
	}
	// reset
	opts.Page = 0
	bridgesList, err := gitlab.ScanAndCollect(func(p gitlab.PaginationOptionFunc) ([]*gitlab.Bridge, *gitlab.Response, error) {
		//nolint:staticcheck // ListPipelineTriggerJobs needs GitLab 19.2+; keep bridges for older instances until client-go v4.
		return client.Jobs.ListPipelineBridges(pid, ppid, opts, p)
	})
	if err != nil {
		return nil, nil, err
	}

	// ListPipelineJobs returns jobs sorted by ID in descending order instead of returning
	// them in the order they were created, so we restore the order using the createdAt
	sort.Sort(jobSort{Jobs: jobsList})
	sort.Sort(bridgeSort{Bridges: bridgesList})
	return jobsList, bridgesList, nil
}

// PipelineStageNames returns the pipeline stages in the server's display order.
func PipelineStageNames(ctx context.Context, client *gitlab.Client, projectID, pipelineIID int64) ([]string, error) {
	project, _, err := client.Projects.GetProject(projectID, &gitlab.GetProjectOptions{}, gitlab.WithContext(ctx), WithSafeRetries())
	if err != nil {
		return nil, err
	}

	query := gitlab.GraphQLQuery{
		Query: `query PipelineStageNames($path: ID!, $iid: ID!, $after: String) {
			project(fullPath: $path) {
				pipeline(iid: $iid) {
					stages(first: 100, after: $after) {
						nodes { name }
						pageInfo { endCursor hasNextPage }
					}
				}
			}
		}`,
		Variables: map[string]any{"path": project.PathWithNamespace, "iid": strconv.FormatInt(pipelineIID, 10)},
	}

	var names []string
	for {
		var response struct {
			Data struct {
				Project *struct {
					Pipeline *struct {
						Stages *struct {
							Nodes    []struct{ Name string }
							PageInfo struct {
								EndCursor   string
								HasNextPage bool
							}
						}
					}
				}
			}
			Errors []struct{ Message string }
		}
		if _, err := client.GraphQL.Do(query, &response, gitlab.WithContext(ctx), WithSafeRetries()); err != nil {
			return nil, err
		}
		if len(response.Errors) > 0 {
			return nil, errors.New(response.Errors[0].Message)
		}
		project := response.Data.Project
		if project == nil || project.Pipeline == nil || project.Pipeline.Stages == nil {
			return nil, errors.New("pipeline stages are unavailable")
		}
		stages := project.Pipeline.Stages
		for _, stage := range stages.Nodes {
			names = append(names, stage.Name)
		}
		if !stages.PageInfo.HasNextPage {
			return names, nil
		}
		next := stages.PageInfo.EndCursor
		if next == "" || next == query.Variables["after"] {
			return nil, errors.New("pipeline stage pagination did not advance")
		}
		query.Variables["after"] = next
	}
}
