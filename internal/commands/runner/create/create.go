package create

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
)

type options struct {
	io        *iostreams.IOStreams
	apiClient func(repoHost string) (*api.Client, error)
	baseRepo  func() (glrepo.Interface, error)

	group           string
	instance        bool
	description     string
	tagList         []string
	accessLevel     string
	maintenanceNote string
	paused          bool
	locked          bool
	runUntagged     bool
	maximumTimeout  int64
	outputFormat    string
	createOptions   gitlab.CreateUserRunnerOptions
}

func NewCmd(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:        f.IO(),
		apiClient: f.ApiClient,
		baseRepo:  f.BaseRepo,
	}

	cmd := &cobra.Command{
		Use:   "create [flags]",
		Short: "Create a CI/CD runner.",
		Long: heredoc.Docf(`
			Create a runner for the current project by default. Use %[1]s--repo%[1]s to select a different project, %[1]s--group%[1]s to select a group, or %[1]s--instance%[1]s to create an instance runner.

			Prerequisites:

			- Group and project scope require the Owner role or instance administrator access. Runner registration must be enabled for Owners.
			- Instance scope requires instance administrator access.
			- Use an access token with the %[1]screate_runner%[1]s scope. For group and project lookups, also grant %[1]sread_api%[1]s or %[1]sapi%[1]s access.

			Save the runner authentication token securely. GitLab returns it only when the runner is created, and you cannot retrieve it later. Use %[1]s--output json%[1]s to capture it from a script.
		`, "`"),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Example: heredoc.Doc(`
			# Create a runner for the current project
			glab runner create --description "project CI"

			# Create a tagged runner for another project and print the response as JSON
			glab runner create -R my-group/my-project --tag docker,linux --output json

			# Create a group runner
			glab runner create --group my-group --description "group CI"

			# Create an instance runner as an administrator
			glab runner create --instance --description "shared runner"`),
		Annotations: map[string]string{
			mcpannotations.Exclude: "true",
			"help:environment": heredoc.Doc(`
				GITLAB_REPO: project to use when --repo is omitted. Unset it before using --group or --instance.
			`),
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.complete(cmd); err != nil {
				return err
			}
			return opts.run(cmd.Context())
		},
	}

	cmdutils.EnableRepoOverride(cmd, f)
	cmdutils.EnableJSONOutput(cmd, opts.io, &opts.outputFormat)

	fl := cmd.Flags()
	fl.StringP("group", "g", "", "Create a runner for the specified group.")
	fl.BoolVarP(&opts.instance, "instance", "i", false, "Create an instance runner.")
	fl.StringVar(&opts.description, "description", "", "Description of the runner.")
	fl.BoolVar(&opts.paused, "pause", false, "Pause the runner so it ignores new jobs.")
	fl.BoolVar(&opts.locked, "locked", false, "Lock the runner to its assigned projects.")
	fl.BoolVar(&opts.runUntagged, "run-untagged", false, "Allow the runner to process jobs without tags.")
	fl.StringSliceVar(&opts.tagList, "tag", nil, "Runner tags. Multiple tags can be comma-separated or specified by repeating the flag.")
	fl.Var(cmdutils.NewEnumValue([]string{"not_protected", "ref_protected"}, "", &opts.accessLevel), "access-level", `Access level. Accepted values are "not_protected" and "ref_protected".`)
	fl.StringVar(&opts.maintenanceNote, "maintenance-note", "", "Maintenance note (up to 1024 characters).")
	fl.Int64Var(&opts.maximumTimeout, "maximum-timeout", 0, "Maximum job duration in seconds for this runner.")
	cmd.MarkFlagsMutuallyExclusive("repo", "group", "instance")

	return cmd
}

func (o *options) complete(cmd *cobra.Command) error {
	flags := cmd.Flags()
	repo, err := flags.GetString("repo")
	if err != nil {
		return err
	}
	if flags.Changed("repo") && repo == "" {
		return errors.New("--repo requires a project")
	}

	group, err := flags.GetString("group")
	if err != nil {
		return err
	}
	if flags.Changed("group") && group == "" {
		return errors.New("--group requires a group")
	}

	repoOverride := cmdutils.RepoOverrideValue(cmd)
	if repoOverride != "" && (group != "" || o.instance) {
		return errors.New("unset GITLAB_REPO to use --group or --instance")
	}
	o.group = group

	if flags.Changed("description") {
		o.createOptions.Description = &o.description
	}
	if flags.Changed("pause") {
		o.createOptions.Paused = &o.paused
	}
	if flags.Changed("locked") {
		o.createOptions.Locked = &o.locked
	}
	if flags.Changed("run-untagged") {
		o.createOptions.RunUntagged = &o.runUntagged
	}
	if flags.Changed("tag") {
		o.createOptions.TagList = &o.tagList
	}
	if flags.Changed("access-level") {
		o.createOptions.AccessLevel = &o.accessLevel
	}
	if flags.Changed("maintenance-note") {
		o.createOptions.MaintenanceNote = &o.maintenanceNote
	}
	if flags.Changed("maximum-timeout") {
		o.createOptions.MaximumTimeout = &o.maximumTimeout
	}
	return nil
}

func (o *options) run(ctx context.Context) error {
	repo, repoErr := o.baseRepo()
	var repoHost string
	if repoErr == nil {
		repoHost = repo.RepoHost()
	} else if !o.instance && o.group == "" {
		return fmt.Errorf("select a project with --repo, a group with --group, or use --instance: %w", repoErr)
	}
	apiClient, err := o.apiClient(repoHost)
	if err != nil {
		return err
	}
	client := apiClient.Lab()
	createOptions := o.createOptions

	switch {
	case o.instance:
		createOptions.RunnerType = new("instance_type")
	case o.group != "":
		group, _, err := client.Groups.GetGroup(o.group, &gitlab.GetGroupOptions{
			WithProjects: new(false), //nolint:staticcheck // GitLab API v4 includes projects by default.
		}, gitlab.WithContext(ctx))
		if err != nil {
			return cmdutils.WrapError(err, fmt.Sprintf("failed to look up group %q", o.group))
		}
		createOptions.RunnerType = new("group_type")
		createOptions.GroupID = &group.ID
	default:
		project, _, err := client.Projects.GetProject(repo.FullName(), &gitlab.GetProjectOptions{}, gitlab.WithContext(ctx))
		if err != nil {
			return cmdutils.WrapError(err, fmt.Sprintf("failed to look up project %q", repo.FullName()))
		}
		createOptions.RunnerType = new("project_type")
		createOptions.ProjectID = &project.ID
	}

	runner, _, err := client.Users.CreateUserRunner(&createOptions, gitlab.WithContext(ctx))
	if err != nil {
		return cmdutils.WrapError(err, "failed to create runner")
	}
	if o.outputFormat == "json" {
		return o.io.PrintJSON(runner)
	}

	o.io.LogInfof("Created runner %d\n", runner.ID)
	if runner.Token != "" {
		o.io.LogInfof("Authentication token: %s\n", runner.Token)
	}
	if runner.TokenExpiresAt != nil {
		o.io.LogInfof("Token expires at: %s\n", runner.TokenExpiresAt.Format(time.RFC3339))
	}
	if runner.Token != "" {
		o.io.LogError(o.io.Color().Yellow("Warning: Save the runner authentication token securely. You cannot retrieve it again."))
	}
	return nil
}
