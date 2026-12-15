package artifact

import (
	"github.com/MakeNowJust/heredoc/v2"
	"github.com/spf13/cobra"

	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/mcpannotations"
)

func NewCmdArtifact(f cmdutils.Factory) *cobra.Command {
	jobArtifactCmd := &cobra.Command{
		Use:     "artifact <refName> <jobName> [flags]",
		Short:   `Download all artifacts from the most recent pipeline.`,
		Aliases: []string{"push"},
		Example: heredoc.Doc(`
		glab job artifact main build
		glab job artifact main deploy --path="artifacts/"
		glab job artifact main deploy --list-paths
		glab job artifact refs/merge-requests/123/head build
		glab job artifact refs/merge-requests/123/merge build`),
		Long: heredoc.Docf(`
		Downloads all artifacts from the most recent successful pipeline.

		%[1]s<refName>%[1]s is a branch name, tag, or merge request reference. For a branch
		or tag, use the name directly. For a merge request pipeline, replace %[1]s<iid>%[1]s
		with the merge request IID and use the format that matches the pipeline type:

		- %[1]srefs/merge-requests/<iid>/head%[1]s: Pipeline on the latest commit of the source branch.
		- %[1]srefs/merge-requests/<iid>/merge%[1]s: Pipeline on the merged result (pipelines for merged results).
		- %[1]srefs/merge-requests/<iid>/train%[1]s: Pipeline on the merge train (merge train pipelines).

		If you get a %[1]s404 Not Found%[1]s error, see https://docs.gitlab.com/api/job_artifacts/#error-404-not-found-when-you-download-artifacts-by-reference.
		`, "`"),
		Args: cobra.ExactArgs(2),
		Annotations: map[string]string{
			mcpannotations.Safe: "true",
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			repo, err := f.BaseRepo()
			if err != nil {
				return err
			}
			client, err := f.GitLabClient()
			if err != nil {
				return err
			}
			path, err := cmd.Flags().GetString("path")
			if err != nil {
				return err
			}
			listPaths, err := cmd.Flags().GetBool("list-paths")
			if err != nil {
				return err
			}
			return DownloadArtifacts(client, repo, path, listPaths, args[0], args[1])
		},
	}
	jobArtifactCmd.Flags().StringP("path", "p", "./", "Path to download the artifact files.")
	jobArtifactCmd.Flags().BoolP("list-paths", "l", false, "Print the paths of downloaded artifacts.")
	return jobArtifactCmd
}
