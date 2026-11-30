package list

import (
	"context"
	"errors"
	"fmt"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/tableprinter"
)

type options struct {
	orderBy          string
	sort             string
	group            string
	includeSubgroups bool
	perPage          int
	page             int
	paginate         bool
	outputFormat     string
	filterAll        bool
	filterOwner      bool
	filterMember     bool
	filterStarred    bool
	archived         bool
	archivedSet      bool
	user             string

	io        *iostreams.IOStreams
	apiClient func(repoHost string) (*api.Client, error)
}

func NewCmdList(f cmdutils.Factory) *cobra.Command {
	opts := &options{
		io:        f.IO(),
		apiClient: f.ApiClient,
	}
	repoListCmd := &cobra.Command{
		Use:   "list",
		Short: `Get list of repositories.`,
		Long: heredoc.Docf(`
			By default, lists the projects you own. Use %[1]s--all%[1]s to list every
			project on the instance, %[1]s--group%[1]s to scope to one group, or
			%[1]s--user%[1]s to list another user's projects.

			Use %[1]s--paginate%[1]s to fetch every page starting at %[1]s--page%[1]s. Without it, this command fetches one page.
		`, "`"),
		Example: heredoc.Doc(`
			# List the first page of projects you own
			glab repo list

			# List every page of repositories in a group
			glab repo list --group my-group --paginate`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Aliases:           []string{"ls"},
		Annotations: map[string]string{
			mcpannotations.Safe: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.complete(cmd)

			return opts.run(cmd.Context())
		},
	}

	repoListCmd.Flags().StringVarP(&opts.orderBy, "order", "o", "last_activity_at", "Return repositories ordered by id, name, path, created_at, updated_at, similarity, star_count, last_activity_at.")
	repoListCmd.Flags().StringVarP(&opts.sort, "sort", "s", "", "Sort direction for --order field: asc or desc.")
	repoListCmd.Flags().StringVarP(&opts.group, "group", "g", "", "Return repositories in only the given group.")
	repoListCmd.Flags().BoolVarP(&opts.includeSubgroups, "include-subgroups", "G", false, "Include projects in subgroups of this group. Default is false. Used with the '--group' flag.")
	repoListCmd.Flags().IntVarP(&opts.page, "page", "p", 1, "Page number.")
	repoListCmd.Flags().IntVarP(&opts.perPage, "per-page", "P", 30, "Number of items to list per page.")
	repoListCmd.Flags().BoolVar(&opts.paginate, "paginate", false, "Make additional HTTP requests to fetch all pages of projects.")
	cmdutils.EnableJSONOutput(repoListCmd, opts.io, &opts.outputFormat)
	repoListCmd.Flags().BoolVarP(&opts.filterAll, "all", "a", false, "List projects on the instance without the ownership filter. Use --paginate to fetch every page.")
	repoListCmd.Flags().BoolVarP(&opts.filterOwner, "mine", "m", false, "List only projects you own. Default if no filters are provided.")
	repoListCmd.Flags().StringVarP(&opts.user, "user", "u", "", "List user projects.")
	repoListCmd.Flags().BoolVar(&opts.filterMember, "member", false, "List only projects of which you are a member.")
	repoListCmd.Flags().BoolVar(&opts.filterStarred, "starred", false, "List only starred projects.")
	repoListCmd.Flags().BoolVar(&opts.archived, "archived", false, "Limit by archived status. Use 'false' to exclude archived repositories. Used with the '--group' flag.")

	repoListCmd.MarkFlagsMutuallyExclusive("user", "group")
	return repoListCmd
}

func (o *options) complete(cmd *cobra.Command) {
	o.archivedSet = cmd.Flags().Changed("archived")
}

func (o *options) run(ctx context.Context) error {
	var err error
	c := o.io.Color()

	apiClient, err := o.apiClient("")
	if err != nil {
		return err
	}
	gitlabClient := apiClient.Lab()

	var projects []*gitlab.Project
	var resp *gitlab.Response
	switch {
	case o.group != "":
		projects, resp, err = listAllProjectsForGroup(ctx, gitlabClient, *o)
	case o.user != "":
		projects, resp, err = listAllProjectsForUser(ctx, gitlabClient, *o)
	default:
		projects, resp, err = listAllProjects(ctx, gitlabClient, *o)
	}

	if err != nil {
		return err
	}

	if o.outputFormat == "json" {
		if err := o.io.PrintJSON(projects); err != nil {
			return err
		}
	} else {
		// Title
		title := fmt.Sprintf("Showing %d projects.\n", len(projects))
		if !o.paginate {
			title = fmt.Sprintf("Showing %d of %d projects (Page %d of %d).\n", len(projects), resp.TotalItems, resp.CurrentPage, resp.TotalPages)
		}

		// List
		table := tableprinter.NewTablePrinter()
		if len(projects) > 0 {
			table.AddRow("Project path", "Git URL", "Description")
		}

		for _, prj := range projects {
			table.AddCell(c.Blue(prj.PathWithNamespace))
			table.AddCell(prj.SSHURLToRepo)
			table.AddCell(prj.Description)
			table.EndRow()
		}

		o.io.LogInfof("%s\n%s\n", title, table.String())
	}

	return err
}

func listProjects(ctx context.Context, paginate bool, request func(...gitlab.RequestOptionFunc) ([]*gitlab.Project, *gitlab.Response, error)) ([]*gitlab.Project, *gitlab.Response, error) {
	withContext := gitlab.WithContext(ctx)
	if !paginate {
		return request(withContext)
	}

	projects, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]*gitlab.Project, *gitlab.Response, error) {
		return request(page, withContext)
	})
	return projects, nil, err
}

func listAllProjects(ctx context.Context, apiClient *gitlab.Client, opts options) ([]*gitlab.Project, *gitlab.Response, error) {
	l := &gitlab.ListProjectsOptions{
		ListOptions: gitlab.ListOptions{
			PerPage: int64(opts.perPage),
			Page:    int64(opts.page),
		},
		OrderBy: new(opts.orderBy),
	}

	// Other filters only valid if FilterAll not true
	if !opts.filterAll {
		if !opts.filterStarred && !opts.filterMember {
			// if no other filters are passed, default to Owned filter
			l.Owned = new(true)
		}

		if opts.filterOwner {
			l.Owned = new(opts.filterOwner)
		}

		if opts.filterStarred {
			l.Starred = new(opts.filterStarred)
		}

		if opts.filterMember {
			l.Membership = new(opts.filterMember)
		}
	}

	if opts.archivedSet {
		l.Archived = new(opts.archived)
	}

	if opts.sort != "" {
		l.Sort = new(opts.sort)
	}

	return listProjects(ctx, opts.paginate, func(options ...gitlab.RequestOptionFunc) ([]*gitlab.Project, *gitlab.Response, error) {
		return apiClient.Projects.ListProjects(l, options...)
	})
}

func listAllProjectsForGroup(ctx context.Context, apiClient *gitlab.Client, opts options) ([]*gitlab.Project, *gitlab.Response, error) {
	group, resp, err := apiClient.Groups.GetGroup(opts.group, &gitlab.GetGroupOptions{}, gitlab.WithContext(ctx))
	if err != nil {
		if errors.Is(err, gitlab.ErrNotFound) {
			return nil, nil, fmt.Errorf("no group matching path %s", opts.group)
		}
		return nil, resp, err
	}

	l := &gitlab.ListGroupProjectsOptions{
		ListOptions: gitlab.ListOptions{
			PerPage: int64(opts.perPage),
			Page:    int64(opts.page),
		},
		OrderBy: new(opts.orderBy),
	}

	// Other filters only valid if FilterAll not true
	if !opts.filterAll {
		if !opts.filterStarred && !opts.filterMember {
			// if no other filters are passed, default to Owned filter
			l.Owned = new(true)
		}

		if opts.filterOwner {
			l.Owned = new(opts.filterOwner)
		}

		if opts.filterStarred {
			l.Starred = new(opts.filterStarred)
		}
	}

	if opts.includeSubgroups {
		l.IncludeSubGroups = new(true)
	}

	if opts.archivedSet {
		l.Archived = new(opts.archived)
	}

	if opts.sort != "" {
		l.Sort = new(opts.sort)
	}

	return listProjects(ctx, opts.paginate, func(options ...gitlab.RequestOptionFunc) ([]*gitlab.Project, *gitlab.Response, error) {
		return apiClient.Groups.ListGroupProjects(group.ID, l, options...)
	})
}

func listAllProjectsForUser(ctx context.Context, apiClient *gitlab.Client, opts options) ([]*gitlab.Project, *gitlab.Response, error) {
	l := &gitlab.ListProjectsOptions{
		OrderBy: new(opts.orderBy),
		ListOptions: gitlab.ListOptions{
			PerPage: int64(opts.perPage),
			Page:    int64(opts.page),
		},
	}

	if opts.archivedSet {
		l.Archived = new(opts.archived)
	}

	if opts.filterStarred {
		l.Starred = new(opts.filterStarred)
	}

	if opts.sort != "" {
		l.Sort = new(opts.sort)
	}

	return listProjects(ctx, opts.paginate, func(options ...gitlab.RequestOptionFunc) ([]*gitlab.Project, *gitlab.Response, error) {
		return apiClient.Projects.ListUserProjects(opts.user, l, options...)
	})
}
