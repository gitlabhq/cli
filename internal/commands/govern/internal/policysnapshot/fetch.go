package policysnapshot

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// maxSnapshotSize caps a successful response, far above any real snapshot.
// client-go reads error responses itself, before the cap applies, the same way
// it does for every other glab request.
const maxSnapshotSize = 4 << 20

// ErrNoSnapshot means GitLab answered 404. That can mean the feature is off,
// but GitLab also answers 404 to a user who cannot see a private project, and
// a misconfigured host or a proxy can answer it too, so it does not mean that
// no policy applies. A caller keeps any snapshot it saved.
var ErrNoSnapshot = errors.New("GitLab serves no policy snapshot for this project")

var errIncomplete = errors.New("policy snapshot has no policies list or no project")

var errTooLarge = fmt.Errorf("policy snapshot is larger than %d bytes", maxSnapshotSize)

// Fetch downloads the snapshot GitLab compiled for projectFullPath, bounded by
// ctx. When the feature is on and no policy applies, GitLab serves a snapshot
// without policies, and writing it is what stops enforcement. A 404 returns
// ErrNoSnapshot, which can also mean the user has no access, so a caller keeps
// any saved snapshot rather than treat it as no policies. Every other failure,
// 401 and 403 included, is returned as an error, and a caller keeps its
// snapshot then too, so an expired token does not stop enforcement.
func Fetch(ctx context.Context, client *gitlab.Client, projectFullPath string) (*Snapshot, error) {
	// client-go drains the rest of a body the writer refused, so cancelling
	// the request is what bounds an endless body.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := client.NewRequest(
		http.MethodGet,
		fmt.Sprintf("projects/%s/security/policy_store/ai_tool_call_snapshot", gitlab.PathEscape(projectFullPath)),
		nil,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx)},
	)
	if err != nil {
		return nil, err
	}
	body := &cappedBuffer{cancel: cancel}
	_, err = client.Do(req, body)
	if errResp, ok := errors.AsType[*gitlab.ErrorResponse](err); ok && errResp.HasStatusCode(http.StatusNotFound) {
		return nil, ErrNoSnapshot
	}
	if err != nil {
		return nil, fmt.Errorf("could not fetch the policy snapshot: %w", err)
	}
	snapshot, err := Parse(body.data)
	if err != nil {
		return nil, err
	}
	// Saving a snapshot without policies stops enforcement, so only an
	// explicit "policies":[] may do that, not a body that left the key out.
	if snapshot.Policies == nil || snapshot.Project.FullPath == "" {
		return nil, errIncomplete
	}
	return snapshot, nil
}

// cappedBuffer does not embed bytes.Buffer, because io.Copy would then call
// its ReadFrom, which bypasses the cap in Write.
type cappedBuffer struct {
	data   []byte
	cancel context.CancelFunc
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if len(b.data)+len(p) > maxSnapshotSize {
		b.cancel()
		return 0, errTooLarge
	}
	b.data = append(b.data, p...)
	return len(p), nil
}
