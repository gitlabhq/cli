package trace

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/ci/ciutils"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
)

func NewCmdTrace(f cmdutils.Factory) *cobra.Command {
	pipelineCITraceCmd := &cobra.Command{
		Use:   "trace [<job-id>|<job-name>|<job-url>] [flags]",
		Short: `Trace a CI/CD job log in real time.`,
		Long: heredoc.Docf(`
			Streams the job log to the terminal. The output updates in real time
			while the job runs. Without a job argument, you can select one
			interactively.

			Pass a job URL to select its project and GitLab instance. A job URL cannot be used with %[1]s--branch%[1]s or %[1]s--pipeline-id%[1]s. Branch and pipeline filters apply only when selecting jobs interactively or by name.
		`, "`"),
		Example: heredoc.Doc(`
			# Interactively select a job to trace
			glab ci trace

			# Trace job with ID 224356863
			glab ci trace 224356863

			# Trace job with the name 'lint'
			glab ci trace lint

			# Trace a job using its URL
			glab ci trace https://gitlab.example.com/mygroup/myproject/-/jobs/224356863`),
		Args: cobra.MaximumNArgs(1),
		Annotations: map[string]string{
			mcpannotations.Safe: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var err error
			jobName := ""
			if len(args) != 0 {
				jobName = args[0]
			}
			var repo glrepo.Interface
			var client *gitlab.Client
			if urlJobID, urlRepo := cmdutils.ParseJobFromURL(jobName, f.DefaultHostname(), f.Config()); urlJobID != 0 {
				if cmd.Flags().Changed("branch") || cmd.Flags().Changed("pipeline-id") {
					return fmt.Errorf("a job URL cannot be used with --branch or --pipeline-id")
				}
				repo = urlRepo
				jobName = strconv.Itoa(urlJobID)
				apiClient, err := f.ApiClient(repo.RepoHost())
				if err != nil {
					return fmt.Errorf("failed to connect to GitLab instance %s from URL (%s): %w", repo.RepoHost(), args[0], err)
				}
				client = apiClient.Lab()
			} else {
				if strings.Contains(jobName, "://") || strings.HasPrefix(jobName, "//") {
					return fmt.Errorf("invalid job URL: %s", jobName)
				}
				repo, err = f.BaseRepo()
				if err != nil {
					return err
				}
				client, err = f.GitLabClient()
				if err != nil {
					return err
				}
			}
			branch, _ := cmd.Flags().GetString("branch")
			pipelineId, _ := cmd.Flags().GetInt("pipeline-id")

			return ciutils.TraceJob(cmd.Context(), &ciutils.JobInputs{
				JobName:    jobName,
				Branch:     branch,
				PipelineId: pipelineId,
			}, &ciutils.JobOptions{
				Client:     client,
				IO:         f.IO(),
				Repo:       repo,
				BranchFunc: f.Branch,
			})
		},
	}

	pipelineCITraceCmd.Flags().StringP("branch", "b", "", "The branch to search for the job. Defaults to the current branch.")
	pipelineCITraceCmd.Flags().IntP("pipeline-id", "p", 0, "The pipeline ID to search for the job.")
	return pipelineCITraceCmd
}
