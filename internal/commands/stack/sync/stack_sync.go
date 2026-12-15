package sync

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/auth"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/mr/create"
	"gitlab.com/gitlab-org/cli/internal/commands/mr/mrutils"
	"gitlab.com/gitlab-org/cli/internal/commands/stack/stackutils"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/git"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
)

type options struct {
	io                *iostreams.IOStreams
	stack             git.Stack
	target            glrepo.Interface
	source            glrepo.Interface
	labClient         *gitlab.Client
	baseRepo          func() (glrepo.Interface, error)
	remotes           func() (glrepo.Remotes, error)
	user              gitlab.User
	noVerify          bool
	skipPush          bool
	updateBase        bool
	skipMRCreation    bool
	skipMRRetargeting bool
	assignees         []string
	assigneeIDs       *[]int64
	labels            []string
	reviewers         []string
	reviewerIDs       *[]int64
	template          string
	templateBody      string
}

// max string size for MR title is ~255, but we'll add a "..."
const maxMRTitleSize = 252

const (
	BranchIsBehind    = "Your branch is behind"
	BranchHasDiverged = "have diverged"
	NothingToCommit   = "nothing to commit"
	mergedStatus      = "merged"
	closedStatus      = "closed"
)

func NewCmdSyncStack(f cmdutils.Factory, gr git.GitRunner) *cobra.Command {
	opts := &options{
		io:       f.IO(),
		remotes:  f.Remotes,
		baseRepo: f.BaseRepo,
	}

	stackSaveCmd := &cobra.Command{
		Use:   "sync",
		Short: `Push the stack to GitLab, and create or update its merge requests. (EXPERIMENTAL)`,
		Long: heredoc.Docf(`
			Updates GitLab to match your local stack:

			- Creates a merge request for each diff without one, unless %[1]s--skip-mr-creation%[1]s or %[1]s--skip-push%[1]s is set. Each merge request targets the branch of the previous diff, or the base branch for the first diff.
			- Updates open merge request targets to match the stack order, unless %[1]s--skip-push%[1]s or %[1]s--skip-mr-retargeting%[1]s is set.
			- With %[1]s--template%[1]s, uses the template for each new merge request and appends that diff's commit message body. Ignores the template when %[1]s--skip-push%[1]s or %[1]s--skip-mr-creation%[1]s is set.
			- Pulls changes made on GitLab, such as applied suggestions, into any diff whose branch is behind its remote.
			- If you amended a diff since the last sync, rebases the diffs after it. Then, unless %[1]s--skip-push%[1]s is set, force-pushes the stack's branches.
			- Removes diffs with merged merge requests and deletes their local branches. Keeps diffs with closed merge requests.
			- If you're working in a fork, asks whether to push to the fork or the upstream repository.
			- With %[1]s--update-base%[1]s, rebases the stack onto the latest version of the base branch. Then, unless %[1]s--skip-push%[1]s is set, force-pushes the stack's branches.
		`, "`") + text.ExperimentalString,
		Example: heredoc.Doc(`
			glab stack sync
			glab stack sync --no-verify
			glab stack sync --update-base
			glab stack sync --skip-push
			glab stack sync --skip-mr-creation
			glab stack sync --skip-mr-retargeting
			glab stack sync --assignee user1,user2
			glab stack sync --label bug,priority::high
			glab stack sync --template Review
			glab stack sync --reviewer user1 --reviewer user2`),
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		Annotations: map[string]string{
			mcpannotations.Destructive: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.io.StartSpinner("Syncing")
			defer opts.io.StopSpinner("")

			var gr git.StandardGitCommand

			return opts.run(cmd.Context(), f, gr)
		},
	}

	fl := stackSaveCmd.Flags()
	fl.BoolVar(&opts.noVerify, "no-verify", false, "Bypass the pre-push hook. (See githooks(5) for more information.)")
	fl.BoolVar(&opts.updateBase, "update-base", false, "Rebase the stack onto the latest version of the base branch.")
	fl.BoolVar(&opts.skipPush, "skip-push", false, "Rebase the stack locally without pushing branches or creating merge requests. Still fetches from the remote and calls the GitLab API.")
	fl.BoolVar(&opts.skipMRCreation, "skip-mr-creation", false, "Skip creating merge requests for branches that don't have one yet.")
	fl.BoolVar(&opts.skipMRRetargeting, "skip-mr-retargeting", false, "Skip updating merge request target branches to match the stack order.")
	fl.StringSliceVarP(&opts.assignees, "assignee", "a", []string{}, "Assign merge request to people by their `usernames`. Multiple usernames can be comma-separated or specified by repeating the flag.")
	fl.StringSliceVarP(&opts.labels, "label", "l", []string{}, "Add label by `name`. Multiple labels can be comma-separated or specified by repeating the flag.")
	fl.StringSliceVar(&opts.reviewers, "reviewer", []string{}, "Request review from users by their `usernames`. Multiple usernames can be comma-separated or specified by repeating the flag.")
	fl.StringVar(&opts.template, "template", "", "Template for new merge requests. A `name` is looked up in '.gitlab/merge_request_templates/' of the local repository, and the '.md' extension is optional. A value that is absolute or contains a path separator is read as a file path.")

	return stackSaveCmd
}

func (o *options) run(ctx context.Context, f cmdutils.Factory, gr git.GitRunner) error {
	if err := stackutils.CheckNoRebaseInProgress(); err != nil {
		return err
	}

	switch {
	case o.template != "" && (o.skipPush || o.skipMRCreation):
		o.io.LogError("[Warning] --template is ignored with --skip-push or --skip-mr-creation.")
	case o.template != "":
		templateBody, err := cmdutils.LoadGitLabTemplate(cmdutils.MergeRequestTemplate, o.template)
		if err != nil {
			return err
		}
		if templateBody == "" {
			return fmt.Errorf("template %q not found in .gitlab/merge_request_templates/", o.template)
		}
		o.templateBody = templateBody
	}

	client, err := auth.GetAuthenticatedClient(f.Config(), f.GitLabClient, f.IO())
	if err != nil {
		return fmt.Errorf("error authorizing with GitLab: %w", err)
	}
	o.labClient = client

	o.io.StopSpinner("")

	repo, err := f.BaseRepo()
	if err != nil {
		return fmt.Errorf("error determining base repo: %w", err)
	}

	// This prompts the user for the head repo if they're in a fork,
	// allowing them to choose between their fork and the original repository
	source, err := create.ResolvedHeadRepo(ctx, f)()
	if err != nil {
		return fmt.Errorf("error determining head repo: %w", err)
	}

	o.io.StartSpinner("Syncing")

	stack, err := getStack()
	if err != nil {
		return fmt.Errorf("error getting current stack: %w", err)
	}

	user, _, err := client.Users.CurrentUser()
	if err != nil {
		return fmt.Errorf("error getting current user: %w", err)
	}

	o.stack = stack
	o.target = repo
	o.source = source
	o.user = *user

	if err := o.validate(); err != nil {
		return err
	}

	if err := o.complete(client); err != nil {
		return err
	}

	err = fetchOrigin(gr)
	if err != nil {
		return err
	}

	pushAfterSync := false
	var branchesToPush []string
	mergeRequests := make(map[string]*gitlab.MergeRequest)

	if o.updateBase {
		baseBranch, err := stack.BaseBranch(gr)
		if err != nil {
			return fmt.Errorf("error getting base branch: %w", err)
		}

		remoteBase := git.DefaultRemote + "/" + baseBranch
		fmt.Print(progressString(o.io, "Rebasing stack onto "+remoteBase+"..."))

		err = rebaseWithUpdateRefs(o.io, remoteBase, &stack, gr)
		if err != nil {
			return err
		}
		pushAfterSync = true
		branchesToPush = append(branchesToPush, stack.Branches()...)
	}

	for ref := range stack.Iter() {
		status, err := branchStatus(&ref, gr)
		if err != nil {
			return fmt.Errorf("error getting branch status: %w", err)
		}

		switch {
		case strings.Contains(status, BranchIsBehind):
			err = branchBehind(o.io, &ref, gr)
			if err != nil {
				return err
			}
		case strings.Contains(status, BranchHasDiverged):
			needsPush, err := branchDiverged(o.io, &ref, &stack, gr)
			if err != nil {
				return err
			}

			if needsPush {
				pushAfterSync = true
				branchesToPush = append(branchesToPush, ref.Branch)
			}
		case strings.Contains(status, NothingToCommit):
			// this is fine. we can just move on.
		default:
			return fmt.Errorf("your Git branch is ahead, but it shouldn't be; you might need to squash your commits")
		}

		if ref.MR == "" {
			switch {
			case o.skipPush:
				o.io.LogInfo(progressString(
					o.io,
					ref.Branch+" has no merge request. Skipping MR creation because --skip-push was specified.",
				))
			case o.skipMRCreation:
				fmt.Println(progressString(
					o.io,
					ref.Branch+" has no merge request. Skipping MR creation.",
				))
			default:
				err := populateMR(o.io, &ref, o, client, gr)
				if err != nil {
					return err
				}
			}
		} else {
			// we found an MR. let's get the status:
			mr, _, err := mrutils.MRFromArgsWithOpts(ctx, f, []string{ref.Branch}, nil, "any")
			if err != nil {
				return fmt.Errorf("error getting merge request from branch: %w. Does it still exist?", err)
			}
			mergeRequests[ref.SHA] = mr

			// remove the MR from the stack if it's merged
			// do not remove the MR from the stack if it is closed,
			// but alert the user
			err = removeOldMrs(o.io, &ref, mr, &stack, gr)
			if err != nil {
				return fmt.Errorf("error removing merged merge request: %w", err)
			}
		}
	}

	if pushAfterSync {
		if o.skipPush {
			branchesToPush = dedupe(filterEmpty(branchesToPush))
			o.io.LogInfo(progressString(
				o.io,
				"Skipped pushing branches:",
				strings.Join(branchesToPush, ", "),
			))
			o.io.LogInfo("Run `glab stack sync` without `--skip-push` to push these branches to the remote.")
		} else {
			err := forcePushAllWithLease(o, &stack, gr)
			if err != nil {
				return fmt.Errorf("error pushing branches to remote: %w", err)
			}
		}
	}

	if err := o.syncMergeRequestTargets(ctx, &stack, mergeRequests, gr); err != nil {
		return err
	}

	fmt.Print(progressString(o.io, "Sync finished!"))
	return nil
}

func (o *options) syncMergeRequestTargets(ctx context.Context, stack *git.Stack, mergeRequests map[string]*gitlab.MergeRequest, gr git.GitRunner) error {
	if o.skipPush || o.skipMRRetargeting {
		return nil
	}
	for ref := range stack.Iter() {
		mr := mergeRequests[ref.SHA]
		if mr == nil || mr.State != "opened" || mr.WebURL != ref.MR || mr.SourceBranch != ref.Branch {
			continue
		}
		target, err := stackTargetBranch(stack, ref, gr)
		if err != nil {
			return fmt.Errorf("error determining target for merge request !%d: %w", mr.IID, err)
		}
		if target == mr.TargetBranch {
			continue
		}
		if ref.IsFirst() {
			_, _, err := o.labClient.Branches.GetBranch(mr.TargetProjectID, target, gitlab.WithContext(ctx))
			if errors.Is(err, gitlab.ErrNotFound) {
				o.io.LogInfo(progressString(o.io, fmt.Sprintf("Skipped retargeting merge request !%d because base branch %q no longer exists.", mr.IID, target)))
				continue
			}
			if err != nil {
				return fmt.Errorf("error checking base branch %q for merge request !%d: %w", target, mr.IID, err)
			}
		} else {
			if _, err := gr.Git("merge-base", "--is-ancestor", "--end-of-options", "refs/heads/"+target, "refs/heads/"+ref.Branch); err != nil {
				if exitCode, ok := gitExitCode(err); ok && exitCode == 1 {
					o.io.LogInfo(progressString(o.io, fmt.Sprintf("Skipped retargeting merge request !%d because %s is not based on %s.", mr.IID, ref.Branch, target)))
					continue
				}
				return fmt.Errorf("error checking whether %s is based on %s for merge request !%d: %w", ref.Branch, target, mr.IID, err)
			}
		}
		_, _, err = o.labClient.MergeRequests.UpdateMergeRequest(mr.ProjectID, mr.IID, &gitlab.UpdateMergeRequestOptions{
			TargetBranch: new(target),
		}, gitlab.WithContext(ctx))
		if err != nil {
			return fmt.Errorf("error targeting merge request !%d at %q: %w", mr.IID, target, err)
		}
		o.io.LogInfo(progressString(o.io, fmt.Sprintf("Updated merge request !%d target to %s.", mr.IID, target)))
	}
	return nil
}

func gitExitCode(err error) (int, bool) {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return 0, false
	}
	return exitErr.ExitCode(), true
}

func filterEmpty(s []string) []string {
	result := make([]string, 0, len(s))
	for _, v := range s {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

func dedupe(s []string) []string {
	seen := make(map[string]struct{}, len(s))
	result := make([]string, 0, len(s))
	for _, v := range s {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			result = append(result, v)
		}
	}
	return result
}

func (o *options) validate() error {
	raw := o.assignees
	o.assignees = dedupe(filterEmpty(o.assignees))

	if len(raw) > 0 && len(o.assignees) == 0 {
		return fmt.Errorf("--assignee (-a) flag requires at least one valid username")
	}

	rawLabels := o.labels
	o.labels = dedupe(filterEmpty(o.labels))

	if len(rawLabels) > 0 && len(o.labels) == 0 {
		return fmt.Errorf("--label (-l) flag requires at least one valid label name")
	}

	rawReviewers := o.reviewers
	o.reviewers = dedupe(filterEmpty(o.reviewers))

	if len(rawReviewers) > 0 && len(o.reviewers) == 0 {
		return fmt.Errorf("--reviewer flag requires at least one valid username")
	}

	return nil
}

func (o *options) complete(client *gitlab.Client) error {
	if len(o.assignees) > 0 {
		users, err := api.UsersByNames(client, o.assignees)
		if err != nil {
			return fmt.Errorf("error resolving assignee usernames: %w", err)
		}
		o.assigneeIDs = cmdutils.IDsFromUsers(users)
	}

	if len(o.reviewers) > 0 {
		users, err := api.UsersByNames(client, o.reviewers)
		if err != nil {
			return fmt.Errorf("error resolving reviewer usernames: %w", err)
		}
		o.reviewerIDs = cmdutils.IDsFromUsers(users)
	}

	return nil
}

func getStack() (git.Stack, error) {
	title, err := git.GetCurrentStackTitle()
	if err != nil {
		return git.Stack{}, fmt.Errorf("error getting current stack: %w", err)
	}

	stack, err := git.GatherStackRefs(title)
	if err != nil {
		return git.Stack{}, fmt.Errorf("error getting current stack references: %w", err)
	}
	return stack, nil
}

func gitPull(gr git.GitRunner) (string, error) {
	pull, err := gr.Git("pull")
	if err != nil {
		return "", err
	}
	dbg.Debug("Pulled:", pull)

	return pull, nil
}

func fetchOrigin(gr git.GitRunner) error {
	output, err := gr.Git("fetch", git.DefaultRemote)
	dbg.Debug("Fetching from remote:", output)

	if err != nil {
		return err
	}

	return nil
}

func branchStatus(ref *git.StackRef, gr git.GitRunner) (string, error) {
	checkout, err := gr.Git("checkout", ref.Branch)
	if err != nil {
		return "", err
	}
	dbg.Debug("Checked out:", checkout)

	output, err := gr.Git("status", "-uno")
	if err != nil {
		return "", err
	}
	dbg.Debug("Git status:", output)

	return output, nil
}

func rebaseWithUpdateRefs(io *iostreams.IOStreams, target string, stack *git.Stack, gr git.GitRunner) error {
	lastRef := stack.Last()

	checkout, err := gr.Git("checkout", lastRef.Branch)
	if err != nil {
		return err
	}
	dbg.Debug("Checked out:", checkout)

	rebase, err := gr.Git("rebase", "--fork-point", "--update-refs", target)
	if err != nil {
		return errors.New(errorString(
			io,
			"could not rebase onto "+target+", likely due to a merge conflict.",
			"Fix the issues with Git and run `glab stack sync` again.",
		))
	}
	dbg.Debug("Rebased:", rebase)

	return nil
}

func forcePushAllWithLease(opts *options, stack *git.Stack, gr git.GitRunner) error {
	opts.io.LogInfo(progressString(
		opts.io,
		"Updating branches:",
		strings.Join(stack.Branches(), ", "),
	))

	pushArgs := []string{"push", git.DefaultRemote, "--force-with-lease"}
	if opts.noVerify {
		pushArgs = append(pushArgs, "--no-verify")
	}
	pushArgs = append(pushArgs, stack.Branches()...)

	if err := gr.GitWithIO(opts.io.StdOut, opts.io.StdErr, pushArgs...); err != nil {
		return err
	}

	opts.io.LogInfo(strings.TrimSuffix(progressString(opts.io, "Push succeeded"), "\n"))
	return nil
}

func stackTargetBranch(stack *git.Stack, ref git.StackRef, gr git.GitRunner) (string, error) {
	if ref.IsFirst() {
		return stack.BaseBranch(gr)
	}
	return stack.Refs[ref.Prev].Branch, nil
}

func createMR(client *gitlab.Client, opts *options, ref *git.StackRef, gr git.GitRunner) (*gitlab.MergeRequest, error) {
	targetProject, err := opts.target.Project(client)
	if err != nil {
		return &gitlab.MergeRequest{}, fmt.Errorf("error getting target project: %w", err)
	}

	pushArgs := []string{"push", "--set-upstream", git.DefaultRemote}
	if opts.noVerify {
		pushArgs = append(pushArgs, "--no-verify")
	}
	pushArgs = append(pushArgs, ref.Branch)

	if err = gr.GitWithIO(opts.io.StdOut, opts.io.StdErr, pushArgs...); err != nil {
		return &gitlab.MergeRequest{}, fmt.Errorf("error pushing branch: %w", err)
	}

	previousBranch, err := stackTargetBranch(&opts.stack, *ref, gr)
	if err != nil {
		return &gitlab.MergeRequest{}, fmt.Errorf("error getting base branch: %w", err)
	}
	if ref.IsFirst() && !git.RemoteBranchExists(previousBranch, gr) {
		return &gitlab.MergeRequest{}, fmt.Errorf("branch %q does not exist on remote %q. Please push the branch to the remote before syncing",
			previousBranch, git.DefaultRemote)
	}

	title, _, _ := strings.Cut(ref.Description, "\n")
	title = strings.TrimSpace(title)
	if len(title) > maxMRTitleSize {
		title = title[:maxMRTitleSize-3] + "..."
	}
	description := ref.Body()
	if opts.templateBody != "" {
		description = strings.TrimSpace(opts.templateBody + "\n\n" + description)
	}

	l := &gitlab.CreateMergeRequestOptions{
		Title:              new(title),
		Description:        new(description),
		SourceBranch:       new(ref.Branch),
		TargetBranch:       new(previousBranch),
		RemoveSourceBranch: new(true),
		TargetProjectID:    new(targetProject.ID),
	}

	if opts.assigneeIDs != nil {
		l.AssigneeIDs = opts.assigneeIDs
	} else {
		l.AssigneeID = new(opts.user.ID)
	}

	if len(opts.labels) > 0 {
		l.Labels = (*gitlab.LabelOptions)(&opts.labels)
	}

	if opts.reviewerIDs != nil {
		l.ReviewerIDs = opts.reviewerIDs
	}

	mr, _, err := client.MergeRequests.CreateMergeRequest(opts.source.FullName(), l)
	if err != nil {
		return &gitlab.MergeRequest{}, fmt.Errorf("error creating merge request with the API: %w", err)
	}

	return mr, nil
}

func removeOldMrs(io *iostreams.IOStreams, ref *git.StackRef, mr *gitlab.MergeRequest, stack *git.Stack, gr git.GitRunner) error {
	switch mr.State {
	case mergedStatus:
		progress := fmt.Sprintf("Merge request !%v has merged. Removing reference...", mr.IID)
		fmt.Println(progressString(io, progress))

		err := stack.RemoveRef(*ref, gr)
		if err != nil {
			return err
		}
	case closedStatus:
		progress := fmt.Sprintf("MR !%v has closed", mr.IID)
		fmt.Println(progressString(io, progress))
	}
	return nil
}

func errorString(io *iostreams.IOStreams, lines ...string) string {
	redCheck := io.Color().Red("✘")

	title := lines[0]
	body := strings.Join(lines[1:], "\n  ")

	return fmt.Sprintf("\n%s %s \n  %s", redCheck, title, body)
}

func progressString(io *iostreams.IOStreams, lines ...string) string {
	blueDot := io.Color().ProgressIcon()
	title := lines[0]

	var body string

	if len(lines) > 1 {
		body = strings.Join(lines[1:], "\n  ")
		return fmt.Sprintf("\n%s %s \n  %s", blueDot, title, body)
	}
	return fmt.Sprintf("\n%s %s\n", blueDot, title)
}

func branchDiverged(io *iostreams.IOStreams, ref *git.StackRef, stack *git.Stack, gr git.GitRunner) (bool, error) {
	fmt.Println(progressString(io, ref.Branch+" has diverged. Rebasing..."))

	err := rebaseWithUpdateRefs(io, ref.Branch, stack, gr)
	if err != nil {
		return false, err
	}

	return true, nil
}

func branchBehind(io *iostreams.IOStreams, ref *git.StackRef, gr git.GitRunner) error {
	// possibly someone applied suggestions or someone else added a
	// different commit
	fmt.Println(progressString(io, ref.Branch+" is behind - pulling updates."))

	_, err := gitPull(gr)
	if err != nil {
		return fmt.Errorf("error checking for a running Git pull: %w", err)
	}

	return nil
}

func populateMR(io *iostreams.IOStreams, ref *git.StackRef, opts *options, client *gitlab.Client, gr git.GitRunner) error {
	// no MR - lets create one!
	fmt.Println(progressString(io, ref.Branch+" needs a merge request. Creating it now."))

	mr, err := createMR(client, opts, ref, gr)
	if err != nil {
		return fmt.Errorf("error updating stack ref files: %w", err)
	}

	fmt.Println(progressString(io, "Merge request created!"))
	fmt.Println(mrutils.DisplayMR(io.Color(), &mr.BasicMergeRequest, true))

	// update the ref
	ref.MR = mr.WebURL
	err = git.UpdateStackRefFile(opts.stack.Title, *ref)
	if err != nil {
		return fmt.Errorf("error updating stack ref files: %w", err)
	}

	return nil
}
