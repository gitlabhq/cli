package status

import (
	"errors"
	"fmt"
	"time"

	"charm.land/huh/v2"
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/gosuri/uilive"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/ci/ciutils"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/utils"
)

type manualPolicy string

const (
	manualBlocking manualPolicy = "blocking"
	manualAll      manualPolicy = "all"
)

type options struct {
	outputFormat string
	failOnManual manualPolicy

	io           *iostreams.IOStreams
	gitlabClient func() (*gitlab.Client, error)
	baseRepo     func() (glrepo.Interface, error)
	branch       func() (string, error)
}

func NewCmdStatus(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:           f.IO(),
		gitlabClient: f.GitLabClient,
		baseRepo:     f.BaseRepo,
		branch:       f.Branch,
	}

	pipelineStatusCmd := &cobra.Command{
		Use:     "status [<pipeline-url>] [flags]",
		Short:   `View CI/CD pipeline status.`,
		Aliases: []string{"stats"},
		Long: heredoc.Docf(`
			Defaults to the current branch.

			Use %[1]s--pipeline-id%[1]s to select a specific pipeline, or pass its URL to select its project and GitLab instance as well. An explicitly selected pipeline stays selected even if a newer pipeline starts on the same branch.

			Use %[1]s--live%[1]s for real-time updates. Use %[1]s--compact%[1]s for a condensed view.

			Use %[1]s--fail-on-manual%[1]s to exit 1 when the pipeline stops with manual jobs that did not run. A blocking manual job has %[1]sallow_failure: false%[1]s.

			With %[1]s--fail-on-manual%[1]s, manual trigger (bridge) jobs are not listed. If a manual trigger job blocks the pipeline, the command reports an unlisted manual action and exits 1.
		`, "`"),
		Example: heredoc.Doc(`
			# View the pipeline status in real time
			glab ci status --live

			# Wait to return until the pipeline is finished, and provide output without a prompt.
			glab ci status --wait

			# Wait for a specific pipeline in another project
			glab ci status --wait --pipeline-id 12345 -R mygroup/myproject

			# Wait for a pipeline using its URL
			glab ci status --wait https://gitlab.example.com/mygroup/myproject/-/pipelines/12345

			# A more compact view
			glab ci status --compact

			# Wait for the pipeline, and exit 1 if a blocking manual job did not run
			glab ci status --wait --fail-on-manual blocking

			# Wait for the pipeline, and exit 1 if any manual job did not run
			glab ci status --wait --fail-on-manual all

			# Get the pipeline for the main branch
			glab ci status --branch=main

			# Get the pipeline for the current branch
			glab ci status`),
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Safe: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var err error
			c := opts.io.Color()

			pipelineID, _ := cmd.Flags().GetInt64("pipeline-id")
			if cmd.Flags().Changed("pipeline-id") && pipelineID <= 0 {
				return fmt.Errorf("--pipeline-id must be a positive integer")
			}

			var repo glrepo.Interface
			var client *gitlab.Client
			if len(args) > 0 {
				if cmd.Flags().Changed("branch") || cmd.Flags().Changed("pipeline-id") {
					return fmt.Errorf("a pipeline URL cannot be used with --branch or --pipeline-id")
				}
				urlPipelineID, urlRepo := cmdutils.ParsePipelineFromURL(args[0], f.DefaultHostname(), f.Config())
				if urlPipelineID == 0 {
					return fmt.Errorf("invalid pipeline URL: %s", args[0])
				}
				repo = urlRepo
				pipelineID = int64(urlPipelineID)
				apiClient, err := f.ApiClient(repo.RepoHost())
				if err != nil {
					return fmt.Errorf("failed to connect to GitLab instance %s from URL (%s): %w", repo.RepoHost(), args[0], err)
				}
				client = apiClient.Lab()
			} else {
				client, err = opts.gitlabClient()
				if err != nil {
					return err
				}
				repo, err = opts.baseRepo()
				if err != nil {
					return err
				}
			}

			branch, _ := cmd.Flags().GetString("branch")
			live, _ := cmd.Flags().GetBool("live")
			compact, _ := cmd.Flags().GetBool("compact")
			wait, _ := cmd.Flags().GetBool("wait")

			if opts.outputFormat == "json" && (live || compact || wait) {
				return fmt.Errorf("--output json cannot be used with --live, --wait, or --compact flags")
			}

			if opts.outputFormat == "json" && cmd.Flags().Changed("fail-on-manual") {
				return fmt.Errorf("--output json cannot be used with --fail-on-manual")
			}

			if wait {
				live = true
				opts.io.SetPrompt("true")
			}

			repoName := repo.FullName()
			dbg.Debug("Repository:", repoName)

			if pipelineID == 0 {
				branch = ciutils.GetBranch(branch, opts.branch, repo, client)
				dbg.Debug("Using branch:", branch)
			}
			getPipeline := func() (*gitlab.Pipeline, error) {
				if pipelineID != 0 {
					pipeline, _, err := client.Pipelines.GetPipeline(repoName, pipelineID, gitlab.WithContext(cmd.Context()))
					if errors.Is(err, gitlab.ErrNotFound) {
						return nil, fmt.Errorf("pipeline %d not found in %s", pipelineID, repoName)
					}
					return pipeline, err
				}
				return ciutils.GetPipelineWithFallback(cmd.Context(), client, repoName, branch, opts.io)
			}

			runningPipeline, err := getPipeline()
			if err != nil {
				return err
			}

			// For JSON output, fetch jobs once and return the data
			if opts.outputFormat == "json" {
				jobs, err := gitlab.ScanAndCollect(func(p gitlab.PaginationOptionFunc) ([]*gitlab.Job, *gitlab.Response, error) {
					return client.Jobs.ListPipelineJobs(repoName, runningPipeline.ID, &gitlab.ListJobsOptions{ListOptions: gitlab.ListOptions{PerPage: 100}}, p, gitlab.WithContext(cmd.Context()))
				})
				if err != nil {
					return err
				}
				output := map[string]any{
					"pipeline": runningPipeline,
					"jobs":     jobs,
				}
				return opts.io.PrintJSON(output)
			}

			writer := uilive.New()

			ctx := cmd.Context()

			// Set up ticker for live updates if needed
			var ticker *time.Ticker
			if live {
				ticker = time.NewTicker(3 * time.Second)
				defer ticker.Stop()
			}

			// start listening for updates and render
			writer.Start()
			defer writer.Stop()
			var jobs []*gitlab.Job
			applyManualPolicy := func() error {
				stopped := runningPipeline.Status == string(gitlab.Success) || runningPipeline.Status == string(gitlab.Manual)
				if opts.failOnManual != "" && stopped && ctx.Err() == nil {
					writer.Flush()
					return reportManualJobs(opts.io, opts.failOnManual, runningPipeline.Status, jobs)
				}
				return nil
			}
		loop:
			for {
				jobs, err = gitlab.ScanAndCollect(func(p gitlab.PaginationOptionFunc) ([]*gitlab.Job, *gitlab.Response, error) {
					return client.Jobs.ListPipelineJobs(repoName, runningPipeline.ID, &gitlab.ListJobsOptions{ListOptions: gitlab.ListOptions{PerPage: 100}}, p, gitlab.WithContext(ctx))
				})
				if err != nil {
					if ctx.Err() != nil {
						break
					}
					return err
				}
				for _, job := range jobs {
					end := time.Now()
					if job.FinishedAt != nil {
						end = *job.FinishedAt
					}
					var duration string
					if job.StartedAt != nil {
						duration = utils.FmtDuration(end.Sub(*job.StartedAt))
					} else {
						duration = "not started"
					}
					var status string
					switch s := job.Status; s {
					case string(gitlab.Failed):
						if job.AllowFailure {
							status = c.Yellow(s)
						} else {
							status = c.Red(s)
						}
					case string(gitlab.Success):
						status = c.Green(s)
					default:
						status = c.Gray(s)
					}
					if compact {
						fmt.Fprintf(writer, "(%s) • %s [%s]\n", status, job.Name, job.Stage) //nolint:forbidigo // writer is a uilive live-updating writer, not IOStreams
					} else {
						fmt.Fprintf(writer, "(%s) • %s\t%s\t\t%s\n", status, c.Gray(duration), job.Stage, job.Name) //nolint:forbidigo // writer is a uilive live-updating writer, not IOStreams
					}
				}

				if !compact {
					fmt.Fprintf(writer.Newline(), "\n%s\n", runningPipeline.WebURL) //nolint:forbidigo // writer is a uilive live-updating writer, not IOStreams
					fmt.Fprintf(writer.Newline(), "SHA: %s\n", runningPipeline.SHA) //nolint:forbidigo // writer is a uilive live-updating writer, not IOStreams
				}
				fmt.Fprintf(writer.Newline(), "Pipeline state: %s\n\n", runningPipeline.Status) //nolint:forbidigo // writer is a uilive live-updating writer, not IOStreams

				inProgress := isLivePollableStatus(runningPipeline.Status)

				// When the current pipeline is canceled (e.g. auto-canceled because a
				// rebase triggered a new pipeline), check whether a newer pipeline now
				// exists for the branch and continue monitoring it instead of exiting.
				if pipelineID == 0 && !inProgress && runningPipeline.Status == string(gitlab.Canceled) && live {
					if latest, lookupErr := ciutils.GetPipelineWithFallback(ctx, client, repoName, branch, opts.io); lookupErr == nil && latest != nil && latest.ID != runningPipeline.ID {
						runningPipeline = latest
						inProgress = isLivePollableStatus(latest.Status)
						// With --fail-on-manual, always re-render so the jobs
						// the policy reports belong to the new pipeline.
						if inProgress || opts.failOnManual != "" {
							if inProgress {
								select {
								case <-ctx.Done():
									break loop
								case <-ticker.C:
								}
							}
							continue
						}
					}
				}

				switch {
				case inProgress && live:
					updatedPipeline, _, err := client.Pipelines.GetPipeline(repoName, runningPipeline.ID, gitlab.WithContext(ctx))
					if err != nil {
						if ctx.Err() != nil {
							break loop
						}
						return err
					}
					runningPipeline = updatedPipeline

					// Wait between updates, but allow cancellation
					select {
					case <-ctx.Done():
						break loop
					case <-ticker.C:
					}
				case opts.io.IsInteractive():
					var answer string
					selector := huh.NewSelect[string]().
						Title("Choose an action:").
						Options(
							huh.NewOption("View logs", "View logs"),
							huh.NewOption("Retry", "Retry"),
							huh.NewOption("Exit", "Exit"),
						).
						Value(&answer)
					if err := opts.io.Run(ctx, selector); err != nil {
						if ctx.Err() != nil {
							break loop
						}
						return err
					}
					switch answer {
					case "View logs":
						if err := ciutils.TraceJob(ctx, &ciutils.JobInputs{
							PipelineId: int(runningPipeline.ID),
						}, &ciutils.JobOptions{
							Repo:       repo,
							Client:     client,
							IO:         opts.io,
							BranchFunc: opts.branch,
						}); err != nil {
							return err
						}
						return applyManualPolicy()
					case "Retry":
						_, _, err := client.Pipelines.RetryPipelineBuild(repoName, runningPipeline.ID, gitlab.WithContext(ctx))
						if err != nil {
							if ctx.Err() != nil {
								break loop
							}
							return err
						}
						updatedPipeline, err := getPipeline()
						if err != nil && pipelineID == 0 {
							// Fallback: refresh by pipeline ID if MR lookup fails
							updatedPipeline, _, err = client.Pipelines.GetPipeline(repoName, runningPipeline.ID, gitlab.WithContext(ctx))
						}
						if err != nil {
							if ctx.Err() != nil {
								break loop
							}
							return err
						}
						runningPipeline = updatedPipeline
					default:
						break loop
					}
				default:
					break loop
				}
			}
			// Only show "Exiting..." message if cancelled via Ctrl+C
			if ctx.Err() != nil {
				fmt.Fprintln(writer.Newline(), "Exiting...") //nolint:forbidigo // writer is a uilive live-updating writer, not IOStreams
			}
			if err := applyManualPolicy(); err != nil {
				return err
			}
			if runningPipeline.Status == string(gitlab.Failed) {
				return cmdutils.SilentError
			}
			return nil
		},
	}

	pipelineStatusCmd.Flags().BoolP("live", "l", false, "Show status in real time until the pipeline ends.")
	pipelineStatusCmd.Flags().BoolP("compact", "c", false, "Show status in compact format.")
	pipelineStatusCmd.Flags().BoolP("wait", "w", false, "Wait to return until the pipeline is finished, and provide output without a prompt.")
	pipelineStatusCmd.Flags().StringP("branch", "b", "", "Check pipeline status for a branch. Defaults to the current branch.")
	pipelineStatusCmd.Flags().Int64P("pipeline-id", "p", 0, "Check status for a specific pipeline <id>.")
	pipelineStatusCmd.MarkFlagsMutuallyExclusive("branch", "pipeline-id")
	pipelineStatusCmd.Flags().Var(
		cmdutils.NewEnumValue([]manualPolicy{manualBlocking, manualAll}, "", &opts.failOnManual),
		"fail-on-manual",
		"Exit 1 when the pipeline stops with manual jobs that did not run: blocking (a blocking manual job did not run), all (any manual job did not run).",
	)
	cmdutils.EnableJSONOutput(pipelineStatusCmd, opts.io, &opts.outputFormat, "Format output as: text, json. Note: JSON output is not compatible with --live, --wait, or --compact flags.")

	return pipelineStatusCmd
}

func reportManualJobs(ios *iostreams.IOStreams, policy manualPolicy, pipelineStatus string, jobs []*gitlab.Job) error {
	var blocking, optional []*gitlab.Job
	for _, job := range jobs {
		switch {
		case ciutils.IsBlockingManualJob(job):
			blocking = append(blocking, job)
		case job.Status == string(gitlab.Manual):
			optional = append(optional, job)
		}
	}

	if len(blocking) > 0 || len(optional) > 0 {
		ios.LogErrorf("Manual jobs that did not run:\n")
		for _, job := range blocking {
			ios.LogErrorf("• %s [%s] (blocking)\n", job.Name, job.Stage)
		}
		for _, job := range optional {
			ios.LogErrorf("• %s [%s] (optional)\n", job.Name, job.Stage)
		}
	}

	// ListPipelineJobs omits bridge jobs, so a manual trigger job can hold the
	// pipeline without appearing in jobs.
	if pipelineStatus == string(gitlab.Manual) && len(blocking) == 0 && (policy == manualBlocking || len(optional) == 0) {
		ios.LogErrorf("Pipeline is blocked by an unlisted manual action.\n")
		return cmdutils.SilentError
	}

	if (policy == manualBlocking && len(blocking) > 0) || (policy == manualAll && len(blocking)+len(optional) > 0) {
		return cmdutils.SilentError
	}
	return nil
}

// isLivePollableStatus reports whether a pipeline status represents an
// in-progress state that --live should keep polling. Terminal statuses
// (success, failed, skipped, canceled) and statuses requiring user action
// (manual) are excluded — they don't progress on their own. Canceling is
// polled until it becomes canceled, so the canceled-supersede check can run.
func isLivePollableStatus(status string) bool {
	switch status {
	case string(gitlab.Created), string(gitlab.WaitingForResource), string(gitlab.Preparing),
		string(gitlab.Pending), string(gitlab.Running), string(gitlab.Scheduled),
		string(gitlab.Canceling):
		return true
	}
	return false
}
