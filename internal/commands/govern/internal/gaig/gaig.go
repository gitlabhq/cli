// Package gaig provides shared utilities for GitLab AI Agent Governance (GAIG).
// It handles project ID resolution, machine fingerprint generation, agent identity
// registration, and local caching.
package gaig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/denisbrodbeck/machineid"
	"github.com/google/uuid"
	"github.com/hashicorp/go-retryablehttp"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/api"
	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/glrepo"
)

const (
	// appKey is used to scope the machine fingerprint to glab GAIG.
	// Changing this will invalidate all cached identities.
	appKey = "glab-gaig-v1"

	// identityCacheTTL is how long a cached identity is considered valid.
	// A 24-hour TTL means a revoked identity may remain usable locally for up
	// to 24 hours after server-side revocation.
	identityCacheTTL = 24 * time.Hour
)

// Identity represents a cached agent identity returned from the GitLab API.
type Identity struct {
	ID        int       `json:"id"`
	AgentType string    `json:"agent_type"`
	RevokedAt *string   `json:"revoked_at"`
	CreatedAt time.Time `json:"created_at"`
	CachedAt  time.Time `json:"cached_at"`
}

// MachineFingerprint returns the GAIG-scoped SHA-256 hash of the machine ID.
// The raw machine ID is never transmitted -- only this hash.
func MachineFingerprint() (string, error) {
	id, err := machineid.ProtectedID(appKey)
	if err != nil {
		// Fallback to hostname when machine-id is unavailable (e.g. CI containers)
		hostname, herr := os.Hostname()
		if herr != nil {
			return "", fmt.Errorf("could not generate machine fingerprint: %w", err)
		}
		id = appKey + ":" + hostname
	}
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:]), nil
}

// ResolveProject resolves the GitLab project from the git remote of the
// current directory. Returns the project and the API client scoped to its host.
func ResolveProject(
	baseRepo func() (glrepo.Interface, error),
	apiClient func(repoHost string) (*api.Client, error),
) (*gitlab.Project, *api.Client, error) {
	repo, err := baseRepo()
	if err != nil {
		return nil, nil, fmt.Errorf("could not resolve git remote: %w", err)
	}

	client, err := apiClient(repo.RepoHost())
	if err != nil {
		return nil, nil, fmt.Errorf("could not create API client: %w", err)
	}

	project, err := api.GetProject(client.Lab(), repo.FullName())
	if err != nil {
		return nil, nil, fmt.Errorf("could not fetch project %s: %w", repo.FullName(), err)
	}

	return project, client, nil
}

// MaxEventAge is the age of the oldest activity glab uploads. It stays inside
// the 90 days GitLab accepts, because one older event makes GitLab reject the
// whole batch.
const MaxEventAge = 89 * 24 * time.Hour

// StateDir holds glab's local records of agent sessions: their sync cursors,
// cached agent identities, the agent lists, when the agents were set up, and
// the fallback job's status.
func StateDir() string {
	return filepath.Join(config.ConfigDir(), "gaig")
}

// identityCachePath returns the path to the cached identity file for a given
// project ID and agent type.
func identityCachePath(projectID int64, agentType string) (string, error) {
	if strings.ContainsAny(agentType, "/\\.") {
		return "", fmt.Errorf("invalid agent type: %q", agentType)
	}

	filename := fmt.Sprintf("%d_%s.json", projectID, agentType)
	return filepath.Join(StateDir(), "identities", filename), nil
}

// LoadCachedIdentity loads a cached identity for the given project and agent type.
// Returns nil if no valid cache entry exists.
func LoadCachedIdentity(projectID int64, agentType string) (*Identity, error) {
	path, err := identityCachePath(projectID, agentType)
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("could not read identity cache: %w", err)
	}

	var identity Identity
	if err := json.Unmarshal(data, &identity); err != nil {
		return nil, fmt.Errorf("could not parse identity cache: %w", err)
	}

	// Check TTL
	if time.Since(identity.CachedAt) > identityCacheTTL {
		return nil, nil
	}

	// Check not revoked
	if identity.RevokedAt != nil {
		return nil, nil
	}

	return &identity, nil
}

// SaveCachedIdentity writes an identity to the local cache.
func SaveCachedIdentity(projectID int64, agentType string, identity *Identity) error {
	path, err := identityCachePath(projectID, agentType)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("could not create cache directory: %w", err)
	}

	identity.CachedAt = time.Now()

	data, err := json.MarshalIndent(identity, "", "  ") //nolint:forbidigo // serializing to disk, not stdout
	if err != nil {
		return fmt.Errorf("could not serialise identity: %w", err)
	}

	return os.WriteFile(path, data, 0o600)
}

// RegisterIdentity registers or loads a cached agent identity for the given project.
// It returns (identity, nil) on success, (nil, err) on registration failure,
// and (identity, err) when registration succeeds but the local cache write fails.
func RegisterIdentity(
	ctx context.Context,
	client *api.Client,
	projectID int64,
	agentType string,
) (*Identity, error) {
	fingerprint, err := MachineFingerprint()
	if err != nil {
		return nil, err
	}

	// Attempt to load from cache -- silently fall through to API on any error
	if cached, err := LoadCachedIdentity(projectID, agentType); err != nil {
		dbg.Debugf("could not load cached identity: %v", err)
	} else if cached != nil {
		return cached, nil
	}

	type registerRequest struct {
		AgentType          string `json:"agent_type"`
		MachineFingerprint string `json:"machine_fingerprint"`
	}

	type registerResponse struct {
		ID        int     `json:"id"`
		AgentType string  `json:"agent_type"`
		RevokedAt *string `json:"revoked_at"`
	}

	reqBody := registerRequest{
		AgentType:          agentType,
		MachineFingerprint: fingerprint,
	}

	req, err := client.Lab().NewRequest(
		http.MethodPost,
		fmt.Sprintf("projects/%d/ai_agent/identities", projectID),
		reqBody,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx), api.WithSafeRetries()},
	)
	if err != nil {
		return nil, fmt.Errorf("could not create registration request: %w", err)
	}

	var resp registerResponse
	err = Do(client, req, &resp)
	if err != nil {
		return nil, fmt.Errorf("could not register agent identity: %w", err)
	}

	identity := &Identity{
		ID:        resp.ID,
		AgentType: resp.AgentType,
		RevokedAt: resp.RevokedAt,
	}

	// Cache the result
	if err := SaveCachedIdentity(projectID, agentType, identity); err != nil {
		return identity, fmt.Errorf("could not cache identity: %w", err)
	}

	return identity, nil
}

// GovernanceOn reports whether AI agent governance is on for the project at
// path, from the project's ai_governance_enabled attribute. GitLab returns it
// only to users who can see the setting, from 19.7, so a project without it,
// or one GitLab answers 404 or 403 for, reports false. Any other failure is
// returned. It does not retry, so that a caller can bound how long it waits.
func GovernanceOn(ctx context.Context, client *api.Client, path string) (bool, error) {
	lab := client.Lab()
	req, err := lab.NewRequest(
		http.MethodGet,
		fmt.Sprintf("projects/%s", url.PathEscape(path)),
		nil,
		[]gitlab.RequestOptionFunc{gitlab.WithContext(ctx), gitlab.WithRequestRetry(noRetry)},
	)
	if err != nil {
		return false, err
	}
	var project struct {
		AIGovernanceEnabled bool `json:"ai_governance_enabled"`
	}
	_, err = lab.Do(req, &project)
	if errResp, ok := errors.AsType[*gitlab.ErrorResponse](err); ok &&
		(errResp.HasStatusCode(http.StatusNotFound) || errResp.HasStatusCode(http.StatusForbidden)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return project.AIGovernanceEnabled, nil
}

func noRetry(ctx context.Context, _ *http.Response, _ error) (bool, error) {
	return false, ctx.Err()
}

// Do sends req and returns the error GitLab answers it with. The client drops
// the body of a 404, so it is read here to keep the message that tells a
// project where AI agent governance is off from any other 404.
func Do(client *api.Client, req *retryablehttp.Request, v any) error {
	var body []byte
	req.SetResponseHandler(func(resp *http.Response) error {
		if resp.StatusCode == http.StatusNotFound {
			body, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
		}
		return nil
	})
	_, err := client.Lab().Do(req, v)
	if err == nil || len(body) == 0 || !errors.Is(err, gitlab.ErrNotFound) {
		return err
	}
	msg := strings.TrimSpace(string(body))
	var parsed struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Message != "" {
		msg = parsed.Message
	}
	return &gitlab.ErrorResponse{StatusCode: http.StatusNotFound, Message: msg, Body: body}
}

// DeterministicUUID returns the same UUID for the same source, so that GitLab
// deduplicates an audit event posted again by its cloud_event_id. It derives
// a name-based UUIDv8 from SHA-256, the RFC 9562 replacement for SHA-1
// UUIDv5, which FIPS 140-3 mode rejects.
func DeterministicUUID(source string) string {
	return uuid.NewHash(sha256.New(), uuid.NameSpaceDNS, []byte("gaig.gitlab.com/"+source), 8).String()
}
