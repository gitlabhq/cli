package note

import (
	"fmt"
	"strconv"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/cmdutils"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

// noteFromArgs splits [<id> | <branch>] <note-id>, or a single merge request
// note URL, into the arguments for mrutils.MRFromArgs and the note ID.
func noteFromArgs(args []string, defaultHostname string, cfg config.Config) ([]string, int64, error) {
	last := args[len(args)-1]
	if noteID, err := strconv.ParseInt(last, 10, 64); err == nil {
		return args[:len(args)-1], noteID, nil
	}

	if len(args) == 1 {
		if mrID, _ := cmdutils.ParseMergeRequestFromURL(last, defaultHostname, cfg); mrID != 0 {
			noteID, err := cmdutils.ParseNoteFromURL(last)
			return args, noteID, err
		}
		// A note ID never contains a slash.
		if strings.Contains(last, "/") {
			return nil, 0, fmt.Errorf("%q is not a merge request note URL", last)
		}
	}

	return nil, 0, fmt.Errorf("invalid note ID %q: must be a numeric note ID, not a discussion ID prefix", last)
}

// deduplicateNote checks whether a note with the same body already exists on the MR.
// If a duplicate is found, it prints the URL and returns (true, nil).
// If no duplicate is found, returns (false, nil).
func deduplicateNote(io *iostreams.IOStreams, client *gitlab.Client, repo string, mrIID int64, body, webURL string) (bool, error) {
	opts := &gitlab.ListMergeRequestNotesOptions{ListOptions: gitlab.ListOptions{PerPage: api.DefaultListLimit}}
	for {
		notes, resp, err := client.Notes.ListMergeRequestNotes(repo, mrIID, opts)
		if err != nil {
			return false, fmt.Errorf("failed to list merge request notes: %w", err)
		}
		for _, noteInfo := range notes {
			if strings.TrimSpace(noteInfo.Body) == strings.TrimSpace(body) {
				io.LogInfof("%s#note_%d\n", webURL, noteInfo.ID)
				return true, nil
			}
		}
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return false, nil
}
