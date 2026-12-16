package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"charm.land/huh/v2"
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/commands/mr/mrutils"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
	"gitlab.com/gitlab-org/cli/internal/text"
	"gitlab.com/gitlab-org/cli/internal/utils"
)

func NewCmdUpdate(f cmdutils.Factory) *cobra.Command {
	return newCmdUpdateWithAutofill(f, mrutils.AutofillMRFromCommitsWithMetadata)
}

// newCmdUpdateWithAutofill keeps test inputs independent of local Git history.
func newCmdUpdateWithAutofill(
	f cmdutils.Factory,
	autofillFromCommits func(string, string, bool, bool) (string, string, bool, error),
) *cobra.Command {
	var attach []string
	var state string
	var mergeAfter time.Time

	mrUpdateCmd := &cobra.Command{
		Use:   "update [<id> | <branch>]",
		Short: `Update a merge request.`,
		Long: heredoc.Docf(`
			Defaults to the currently checked-out branch. Use %[1]s--fill%[1]s to
			automatically fill the title and description from the commit history.
			Use %[1]s--fill-title%[1]s or %[1]s--fill-description%[1]s to update only one field.

			%[1]s--attach%[1]s uploads a file and references it at the end of the description. Repeat the flag for more than one file, or pass %[1]s-%[1]s to read the file from standard input. Without %[1]s--description%[1]s the references are added to the description the merge request already has, instead of replacing it.
			%[2]s`, "`", fmt.Sprintf(text.ExperimentalFlagString, "`--attach`")),
		Example: heredoc.Doc(`
		# Mark a merge request as ready
		glab mr update 23 --ready

		# Mark a merge request as draft
		glab mr update 23 --draft

		# Updates the merge request for the current branch
		glab mr update --draft

		# Select the open merge request when a branch also has merged requests
		glab mr update feature-branch --state opened --ready

		# Update merge request with commit information
		glab mr update 23 --fill --fill-commit-body --yes

		# Update only the description with commit information
		glab mr update 23 --fill-description --yes

		# Update only the title from a single commit
		glab mr update 23 --fill-title --yes

		# Read the description from a file
		glab mr update 23 --description-file description.md

		# Read the description from standard input
		cat description.md | glab mr update 23 --description-file -

		# Add a screenshot to the existing description
		glab mr update 23 --attach ./screenshot.png

		# Re-request a review from existing reviewers
		glab mr update 23 --re-request-review alice,bob`),
		Args: cobra.MaximumNArgs(1),
		Annotations: map[string]string{
			mcpannotations.Destructive: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var err error
			var actions []string
			var ua *cmdutils.UserAssignments // assignees
			var ur *cmdutils.UserAssignments // reviewers
			c := f.IO().Color()

			// --fill keeps its existing behavior; the selective flags enable only
			// the requested field. A --fill=false flag must not count as enabled.
			autofill, _ := cmd.Flags().GetBool("fill")
			fillTitleFlag, _ := cmd.Flags().GetBool("fill-title")
			fillDescriptionFlag, _ := cmd.Flags().GetBool("fill-description")
			fillCommitBody, _ := cmd.Flags().GetBool("fill-commit-body")
			fillTitle := autofill || fillTitleFlag
			fillDescription := autofill || fillDescriptionFlag

			if fillCommitBody && !fillDescription {
				return &cmdutils.FlagError{Err: errors.New("--fill-commit-body should be used with --fill or --fill-description")}
			}

			if cmd.Flags().Changed("unassign") && cmd.Flags().Changed("assignee") {
				return &cmdutils.FlagError{Err: errors.New("--assignee and --unassign are mutually exclusive")}
			}

			// Parse assignees Early so we can fail early in case of conflicts
			if cmd.Flags().Changed("assignee") {
				givenAssignees, err := cmd.Flags().GetStringSlice("assignee")
				if err != nil {
					return err
				}
				ua = cmdutils.ParseAssignees(givenAssignees)

				err = ua.VerifyAssignees()
				if err != nil {
					return &cmdutils.FlagError{Err: fmt.Errorf("--assignee: %w", err)}
				}
			}

			if cmd.Flags().Changed("reviewer") {
				givenReviewers, err := cmd.Flags().GetStringSlice("reviewer")
				if err != nil {
					return err
				}
				ur = cmdutils.ParseAssignees(givenReviewers)
				ur.AssignmentType = cmdutils.ReviewerAssignment

				err = ur.VerifyAssignees()
				if err != nil {
					return &cmdutils.FlagError{Err: fmt.Errorf("--reviewer: %w", err)}
				}
			}

			reRequestNames, err := cmd.Flags().GetStringSlice("re-request-review")
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("re-request-review") && len(reRequestNames) == 0 {
				return &cmdutils.FlagError{Err: errors.New("--re-request-review requires at least one username")}
			}

			if cmd.Flags().Changed("lock-discussion") && cmd.Flags().Changed("unlock-discussion") {
				return &cmdutils.FlagError{
					Err: errors.New("--lock-discussion and --unlock-discussion can't be used together"),
				}
			}

			if err := cmdutils.ResolveDescriptionFile(f.IO(), cmd); err != nil {
				return err
			}

			client, err := f.GitLabClient()
			if err != nil {
				return err
			}

			mr, repo, err := mrutils.MRFromArgs(cmd.Context(), f, args, state)
			if err != nil {
				return err
			}

			rereviewers, err := reviewersToRereview(mr.Reviewers, reRequestNames)
			if err != nil {
				return err
			}

			l := &gitlab.UpdateMergeRequestOptions{}
			var mergeTitle string
			var mergeBody string

			// Preserve --fill fallbacks, but require usable commit history
			// when only the title or description should change.
			if fillTitle || fillDescription {
				selective := !autofill && (fillTitleFlag || fillDescriptionFlag)
				title, body, titleFromCommit, err := autofillFromCommits(
					mr.TargetBranch, mr.SourceBranch, fillCommitBody, selective,
				)
				if err != nil {
					return fmt.Errorf("failed to autofill MR content: %w", err)
				}
				if selective && fillTitleFlag && !cmd.Flags().Changed("title") && !titleFromCommit {
					return fmt.Errorf("--fill-title requires exactly one commit between %q and %q; use --title to set it explicitly or --fill to allow the branch-name fallback", mr.TargetBranch, mr.SourceBranch)
				}
				// Fail before preview or confirmation in interactive mode.
				if selective && fillDescriptionFlag && !cmd.Flags().Changed("description") && strings.TrimSpace(body) == "" {
					return errors.New("no commit content available to fill merge request description")
				}

				// Check if --yes flag is provided to skip confirmation
				skipConfirmation, _ := cmd.Flags().GetBool("yes")

				// Validate that we can prompt if confirmation is needed
				if !skipConfirmation && !f.IO().IsInteractive() {
					return &cmdutils.FlagError{
						Err: errors.New("--yes required with --fill, --fill-title or --fill-description for non-interactive mode"),
					}
				}

				// Show preview and ask for confirmation unless --yes is provided
				if !skipConfirmation {
					// Show the existing MR fields for any selective mode that does
					// not change them, rather than previewing an unsent value.
					proposedTitle := mr.Title
					if cmd.Flags().Changed("title") {
						proposedTitle, err = cmd.Flags().GetString("title")
						if err != nil {
							return err
						}
					} else if fillTitle {
						proposedTitle = title
					}

					proposedDescription := mr.Description
					if cmd.Flags().Changed("description") {
						proposedDescription, err = cmd.Flags().GetString("description")
						if err != nil {
							return err
						}
						if proposedDescription == "-" {
							proposedDescription = "(from editor)"
						}
					} else if fillDescription {
						proposedDescription = body
					}

					writeUpdatePreview(f.IO().StdOut, proposedTitle, proposedDescription)

					action, err := confirmUpdateSurvey(cmd.Context(), f)
					if err != nil {
						// iostreams.Run already prints "Cancelled." for user cancellation
						if errors.Is(err, iostreams.ErrUserCancelled) {
							return nil
						}
						return err
					}

					if action == cmdutils.CancelAction {
						f.IO().LogInfo("Cancelled.")
						return nil
					}
				}

				// Explicit title/description flags take precedence over autofill.
				if fillTitle && !cmd.Flags().Changed("title") {
					mergeTitle = title
					actions = append(actions, "updated title with commit info")
				}
				if fillDescription && !cmd.Flags().Changed("description") {
					mergeBody = body
					actions = append(actions, "updated body with commit info")
				}
			}

			isDraft, _ := cmd.Flags().GetBool("draft")
			isWIP, _ := cmd.Flags().GetBool("wip")
			// Keep the existing request shape for other update modes.
			// Selective description autofill must not resend a stale title.
			titleChanged := !fillDescriptionFlag || fillTitle
			if m, _ := cmd.Flags().GetString("title"); m != "" {
				titleChanged = true
				actions = append(actions, fmt.Sprintf("updated title to %q", m))
				mergeTitle = m
			}
			// Draft, WIP and ready need the existing title as their base,
			// even when no new title was generated or explicitly requested.
			if mergeTitle == "" {
				mergeTitle = mr.Title
			}
			if isDraft || isWIP {
				titleChanged = true
				var alreadyPresent bool
				mergeTitle, alreadyPresent = cmdutils.EnsureTitlePrefix(mergeTitle, "Draft:")
				if alreadyPresent {
					actions = append(actions, "already a Draft")
				} else {
					actions = append(actions, "marked as Draft")
				}
			} else if isReady, _ := cmd.Flags().GetBool("ready"); isReady {
				titleChanged = true
				actions = append(actions, "marked as ready")
				mergeTitle = cmdutils.StripTitlePrefixes(mergeTitle)
			}

			if titleChanged {
				l.Title = new(mergeTitle)
			}
			if m, _ := cmd.Flags().GetBool("lock-discussion"); m {
				actions = append(actions, "locked discussion")
				l.DiscussionLocked = new(m)
			}
			if m, _ := cmd.Flags().GetBool("unlock-discussion"); m {
				actions = append(actions, "unlocked discussion")
				l.DiscussionLocked = new(false)
			}

			if m, _ := cmd.Flags().GetString("description"); m != "" {
				actions = append(actions, "updated body")

				// Edit the body via editor
				if m == "-" {
					editor, err := cmdutils.GetEditor(f.Config)
					if err != nil {
						return err
					}

					l.Description = new("")
					err = cmdutils.EditorPrompt(cmd.Context(), f.IO(), l.Description, "Body", mr.Description, editor)
					if err != nil {
						return err
					}
				} else {
					l.Description = new(m)
				}
			} else if mergeBody != "" {
				// Use autofilled body if available and no explicit body provided
				l.Description = new(mergeBody)
			}

			if len(attach) > 0 {
				body, err := cmdutils.AppendAttachmentsToUpdate(cmd.Context(), f.IO(), client, repo.FullName(), l.Description, func() (string, error) { return mr.Description, nil }, attach)
				if err != nil {
					return err
				}

				actions = append(actions, fmt.Sprintf("attached %s", utils.Pluralize(len(attach), "file")))
				l.Description = &body
			}

			if m, _ := cmd.Flags().GetStringSlice("label"); len(m) != 0 {
				actions = append(actions, fmt.Sprintf("added labels %s", strings.Join(m, " ")))
				l.AddLabels = (*gitlab.LabelOptions)(&m)
			}
			if m, _ := cmd.Flags().GetStringSlice("unlabel"); len(m) != 0 {
				actions = append(actions, fmt.Sprintf("removed labels %s", strings.Join(m, " ")))
				l.RemoveLabels = (*gitlab.LabelOptions)(&m)
			}
			if m, _ := cmd.Flags().GetString("target-branch"); m != "" {
				actions = append(actions, fmt.Sprintf("set target branch to %q", m))
				l.TargetBranch = new(m)
			}
			if cmd.Flags().Changed("merge-after") {
				actions = append(actions, fmt.Sprintf("set merge after to %s", mergeAfter.Format(time.RFC3339)))
				l.MergeAfter = new(mergeAfter)
			}
			if ok := cmd.Flags().Changed("milestone"); ok {
				if m, _ := cmd.Flags().GetString("milestone"); m != "" || m == "0" {
					mID, err := cmdutils.ParseMilestone(client, repo, m)
					if err != nil {
						return err
					}
					actions = append(actions, fmt.Sprintf("added milestone %q", m))
					l.MilestoneID = new(mID)
				} else {
					actions = append(actions, "unassigned milestone")
					l.MilestoneID = new(int64(0))
				}
			}
			if cmd.Flags().Changed("unassign") {
				l.AssigneeIDs = &[]int64{0} // 0 or an empty int[] is the documented way to unassign
				actions = append(actions, "unassigned all users")
			}
			if ua != nil {
				if len(ua.ToReplace) != 0 {
					l.AssigneeIDs, actions, err = ua.UsersFromReplaces(client, actions)
					if err != nil {
						return err
					}
				} else if len(ua.ToAdd) != 0 || len(ua.ToRemove) != 0 {
					l.AssigneeIDs, actions, err = ua.UsersFromAddRemove(nil, mr.Assignees, client, actions)
					if err != nil {
						return err
					}
				}
			}

			if ur != nil {
				if len(ur.ToReplace) != 0 {
					l.ReviewerIDs, actions, err = ur.UsersFromReplaces(client, actions)
					if err != nil {
						return err
					}
				} else if len(ur.ToAdd) != 0 || len(ur.ToRemove) != 0 {
					l.ReviewerIDs, actions, err = ur.UsersFromAddRemove(nil, mr.Reviewers, client, actions)
					if err != nil {
						return err
					}
				}
			}

			if removeSource, _ := cmd.Flags().GetBool("remove-source-branch"); removeSource {

				if mr.ForceRemoveSourceBranch {
					actions = append(actions, "disabled removal of source branch on merge.")
				} else {
					actions = append(actions, "enabled removal of source branch on merge.")
				}

				l.RemoveSourceBranch = new(!mr.ForceRemoveSourceBranch)
			}

			if squashBeforeMerge, _ := cmd.Flags().GetBool("squash-before-merge"); squashBeforeMerge {

				if mr.Squash {
					actions = append(actions, "disabled squashing of commits before merge.")
				} else {
					actions = append(actions, "enabled squashing of commits before merge.")
				}

				l.Squash = new(!mr.Squash)
			}

			hasOtherChanges := *l != gitlab.UpdateMergeRequestOptions{Title: l.Title}
			titleDiffers := mergeTitle != mr.Title
			if len(rereviewers) == 0 || hasOtherChanges || titleDiffers {
				f.IO().LogInfof("- Updating merge request !%d\n", mr.IID)

				mr, err = api.UpdateMR(client, repo.FullName(), mr.IID, l)
				if err != nil {
					return err
				}
			}

			var rereviewErrs []error
			for _, reviewer := range rereviewers {
				if _, err := client.MergeRequests.ReRequestMergeRequestReview(repo.FullName(), mr.IID, reviewer.ID, gitlab.WithContext(cmd.Context())); err != nil {
					rereviewErrs = append(rereviewErrs, fmt.Errorf("failed to re-request review from @%s: %w", reviewer.Username, err))
					continue
				}
				actions = append(actions, fmt.Sprintf("re-requested review from @%s", reviewer.Username))
			}

			for _, s := range actions {
				f.IO().LogInfof("%s %s\n", c.GreenCheck(), s)
			}

			f.IO().LogInfo(mrutils.DisplayMR(c, &mr.BasicMergeRequest, f.IO().IsaTTY))
			return errors.Join(rereviewErrs...)
		},
	}

	mrUpdateCmd.Flags().Var(cmdutils.NewEnumValue([]string{"opened", "closed", "merged", "locked", "any"}, "any", &state), "state", "Filter by state when selecting a merge request by branch: opened, closed, merged, locked, any. Ignored for IDs and URLs.")
	mrUpdateCmd.Flags().BoolP("draft", "", false, "Mark merge request as a draft.")
	mrUpdateCmd.Flags().BoolP("ready", "r", false, "Mark merge request as ready to be reviewed and merged.")
	mrUpdateCmd.Flags().BoolP("wip", "", false, "Alias for --draft.")
	mrUpdateCmd.Flags().StringP("title", "t", "", "Title of merge request.")
	mrUpdateCmd.Flags().BoolP("lock-discussion", "", false, "Lock discussion on merge request.")
	mrUpdateCmd.Flags().BoolP("unlock-discussion", "", false, "Unlock discussion on merge request.")
	mrUpdateCmd.Flags().StringP("description", "d", "", "Merge request description. Set to \"-\" to open an editor.")
	mrUpdateCmd.Flags().StringSliceP("label", "l", []string{}, "Add labels.")
	mrUpdateCmd.Flags().StringSliceP("unlabel", "u", []string{}, "Remove labels.")
	mrUpdateCmd.Flags().
		StringSliceP("assignee", "a", []string{}, "Assign users via username. Prefix with '!' or '-' to remove from existing assignees, '+' to add. Otherwise, replace existing assignees with given users. Multiple usernames can be comma-separated or specified by repeating the flag.")
	mrUpdateCmd.Flags().
		StringSliceP("reviewer", "", []string{}, "Request review from users by their usernames. Prefix with '!' or '-' to remove from existing reviewers, '+' to add. Otherwise, replace existing reviewers with given users. Multiple usernames can be comma-separated or specified by repeating the flag.")
	mrUpdateCmd.Flags().
		StringSlice("re-request-review", []string{}, "Re-request review from users who are already reviewers, by their `usernames`. If a reviewer already approved, GitLab removes their approval. Multiple usernames can be comma-separated or specified by repeating the flag.")
	mrUpdateCmd.MarkFlagsMutuallyExclusive("reviewer", "re-request-review")
	mrUpdateCmd.Flags().Bool("unassign", false, "Unassign all users.")
	mrUpdateCmd.Flags().
		BoolP("squash-before-merge", "", false, "Toggles the option to squash commits into a single commit when merging.")
	mrUpdateCmd.Flags().BoolP("remove-source-branch", "", false, "Toggles the removal of the source branch on merge.")
	mrUpdateCmd.Flags().StringP("milestone", "m", "", "Title of the milestone to assign. Set to \"\" or 0 to unassign.")
	mrUpdateCmd.Flags().String("target-branch", "", "Set target branch.")
	mrUpdateCmd.Flags().Var(cmdutils.NewDateValue(&mergeAfter), "merge-after", "Prevent the merge request from being merged before this date. "+cmdutils.DateFlagUsage+" A date or relative date means the start of that day in the local time zone. Requires GitLab 17.8 or later.")

	// Add new autofill flags
	mrUpdateCmd.Flags().BoolP("fill", "f", false, "Do not prompt for title or body, and just use commit info.")
	mrUpdateCmd.Flags().Bool("fill-title", false, "Fill only the title from commit info (requires exactly one commit).")
	mrUpdateCmd.Flags().Bool("fill-description", false, "Fill only the description from commit info.")
	mrUpdateCmd.Flags().Bool("fill-commit-body", false, "Fill body with each commit body when multiple commits. Requires --fill or --fill-description.")
	mrUpdateCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt.")
	cmdutils.AddDescriptionFileFlag(mrUpdateCmd, "merge request")
	cmdutils.AddAttachFlag(mrUpdateCmd, &attach, "description")

	return mrUpdateCmd
}

// writeUpdatePreview prints the proposed title and description to w before asking for confirmation.
// Multi-line values are indented so continuation lines align with the first line of content.
func writeUpdatePreview(w io.Writer, title, description string) {
	fmt.Fprintf(w, "\nProposed changes:\n") //nolint:forbidigo // w is a generic io.Writer, exercised directly with a strings.Builder in tests
	if title != "" {
		lines := strings.Split(title, "\n")
		fmt.Fprintf(w, "  Title: %s\n", lines[0]) //nolint:forbidigo // w is a generic io.Writer, exercised directly with a strings.Builder in tests
		for _, line := range lines[1:] {
			fmt.Fprintf(w, "         %s\n", line) //nolint:forbidigo // w is a generic io.Writer, exercised directly with a strings.Builder in tests
		}
	}
	if description != "" {
		lines := strings.Split(description, "\n")
		fmt.Fprintf(w, "  Description: %s\n", lines[0]) //nolint:forbidigo // w is a generic io.Writer, exercised directly with a strings.Builder in tests
		for _, line := range lines[1:] {
			fmt.Fprintf(w, "              %s\n", line) //nolint:forbidigo // w is a generic io.Writer, exercised directly with a strings.Builder in tests
		}
	}
	fmt.Fprintf(w, "\n") //nolint:forbidigo // w is a generic io.Writer, exercised directly with a strings.Builder in tests
}

func reviewersToRereview(reviewers []*gitlab.BasicUser, usernames []string) ([]*gitlab.BasicUser, error) {
	byUsername := make(map[string]*gitlab.BasicUser, len(reviewers))
	for _, reviewer := range reviewers {
		byUsername[strings.ToLower(reviewer.Username)] = reviewer
	}

	seen := make(map[int64]struct{}, len(usernames))
	users := make([]*gitlab.BasicUser, 0, len(usernames))
	for _, name := range usernames {
		name = strings.TrimPrefix(strings.TrimSpace(name), "@")
		if name == "" {
			return nil, &cmdutils.FlagError{Err: errors.New("--re-request-review: usernames must not be blank")}
		}
		reviewer, ok := byUsername[strings.ToLower(name)]
		if !ok {
			return nil, fmt.Errorf("--re-request-review: %s is not a reviewer of this merge request", name)
		}
		if _, dup := seen[reviewer.ID]; dup {
			continue
		}
		seen[reviewer.ID] = struct{}{}
		users = append(users, reviewer)
	}
	return users, nil
}

func confirmUpdateSurvey(ctx context.Context, f cmdutils.Factory) (cmdutils.Action, error) {
	shouldProceed := false // default value

	confirm := huh.NewConfirm().
		Title("What would you like to do?").
		Affirmative("Proceed with changes").
		Negative("Cancel").
		Value(&shouldProceed)

	err := f.IO().Run(ctx, confirm)
	if err != nil {
		return cmdutils.CancelAction, fmt.Errorf("could not prompt: %w", err)
	}

	if shouldProceed {
		return cmdutils.SubmitAction, nil
	}
	return cmdutils.CancelAction, nil
}
