package ciutils

import gitlab "gitlab.com/gitlab-org/api/client-go/v3"

// IsBlockingManualJob reports whether job is manual and has allow_failure false, so it holds the pipeline until run.
func IsBlockingManualJob(job *gitlab.Job) bool {
	return job.Status == string(gitlab.Manual) && !job.AllowFailure
}
