package oauth2

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MakeNowJust/heredoc/v2"
	"golang.org/x/oauth2"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/dbg"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

const (
	redirectURL              = "http://localhost:7171/auth/redirect"
	callbackServerListenAddr = ":7171"
)

var scopes = []string{"openid", "profile", "read_user", "write_repository", "api"}

const (
	clientIDChoicePaste  = "I have an Application ID to paste"
	clientIDChoiceShow   = "Show me how to create an OAuth application"
	clientIDChoiceCancel = "Cancel"
)

func nonInteractiveClientIDErr(hostname string) error {
	return fmt.Errorf("set 'client_id' first with `glab config set client_id <client_id> -g --host %s`", hostname)
}

func refreshClientIDErr(hostname string) error {
	return fmt.Errorf("can't refresh the OAuth token for %s without the client ID of the application you signed in with; set it with `glab config set client_id <client_id> -g --host %s` or GITLAB_CLIENT_ID, or sign in again with `glab auth login --hostname %s`", hostname, hostname, hostname)
}

// oauthClientID returns the OAuth client_id for hostname without prompting.
// GitLab.com always uses glab's built-in application. A self-managed or
// Dedicated hostname uses its configured client_id, falling back to the same
// built-in ID, which GitLab seeds from 19.7.
func oauthClientID(cfg config.Config, hostname string) (string, error) {
	if !glinstance.IsSelfHosted(hostname) {
		return glinstance.DefaultClientID, nil
	}
	clientID, err := cfg.Get(hostname, "client_id")
	if err != nil {
		return "", err
	}
	if clientID = strings.TrimSpace(clientID); clientID != "" {
		return clientID, nil
	}
	return glinstance.DefaultClientID, nil
}

// tokenClientID returns the client ID the stored token was issued to, because
// GitLab only refreshes a token with the application that issued it. GitLab.com
// logins always use the built-in ID, so a top-level value can't override it. A
// self-managed login saved before glab recorded it never falls back to the
// built-in ID: those versions couldn't refresh without a configured client_id,
// so the token came from the user's own application.
func tokenClientID(cfg config.Config, hostname string) (string, error) {
	if !glinstance.IsSelfHosted(hostname) {
		return glinstance.DefaultClientID, nil
	}
	issued, err := cfg.Get(hostname, "oauth2_issuing_client_id")
	if err != nil {
		return "", err
	}
	if issued != "" {
		return issued, nil
	}
	configured, err := cfg.Get(hostname, "client_id")
	if err != nil {
		return "", err
	}
	if configured = strings.TrimSpace(configured); configured != "" {
		return configured, nil
	}
	return "", refreshClientIDErr(hostname)
}

// resolveClientID returns the OAuth client_id to start a login with,
// rejecting a malformed configured value before any request is made.
func resolveClientID(cfg config.Config, hostname string) (string, error) {
	clientID, err := oauthClientID(cfg, hostname)
	if err != nil {
		return "", err
	}
	if err := ValidateClientID(clientID); err != nil {
		return "", fmt.Errorf("invalid 'client_id' for %s: %w; update it with `glab config set client_id <client_id> -g --host %s`, or update or unset GITLAB_CLIENT_ID", hostname, err, hostname)
	}
	return clientID, nil
}

func noPersist() error { return nil }

// usesBuiltInClientID reports whether a login to hostname relies on an
// instance having seeded glab's application.
func usesBuiltInClientID(hostname, clientID string) bool {
	return glinstance.IsSelfHosted(hostname) && clientID == glinstance.DefaultClientID
}

var (
	errBuiltInAppMissing = errors.New("glab's built-in OAuth application is missing")
	errBuiltInAppScopes  = errors.New("glab's built-in OAuth application doesn't allow the scopes glab needs")

	errDeviceGrantDisabled = errors.New("the OAuth application doesn't allow the device authorization grant")
	errNoDeviceEndpoint    = errors.New("the device authorization endpoint wasn't found")
)

// builtInRejection reports why an instance refused glab's built-in
// application, or returns nil when err is not such a refusal.
func builtInRejection(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrClientIDRejected):
		return errBuiltInAppMissing
	}

	if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok && retrieveErr.ErrorCode == "invalid_scope" {
		return errBuiltInAppScopes
	}

	// GitLab renders authorize errors such as invalid_scope in the browser
	// instead of redirecting them, so the web flow can't detect them.
	return nil
}

// authorizeWithFallback runs authorize with clientID. When an instance
// refuses glab's built-in application, it retries once with an ID from the
// setup prompt. It returns the client ID that issued the token, and a persist
// func that follows promptClientID's contract.
func authorizeWithFallback(ctx context.Context, cfg config.Config, io *iostreams.IOStreams, hostname, clientID string, authorize func(clientID string) (*oauth2.Token, error)) (*oauth2.Token, string, func() error, error) {
	token, err := authorize(clientID)
	if !usesBuiltInClientID(hostname, clientID) {
		return token, clientID, noPersist, err
	}
	reason := builtInRejection(err)
	if reason == nil {
		return token, clientID, noPersist, err
	}

	clientID, persist, err := promptAfterBuiltInRejected(ctx, cfg, io, hostname, reason)
	if err != nil {
		return nil, "", nil, err
	}
	token, err = authorize(clientID)
	if errors.Is(err, ErrClientIDRejected) {
		return nil, "", nil, pastedClientIDRejectedErr(hostname)
	}
	if err != nil {
		return nil, "", nil, err
	}
	return token, clientID, persist, nil
}

// promptAfterBuiltInRejected explains why hostname refused glab's built-in
// application and, when io is interactive, offers the client_id setup prompt.
// The returned persist func follows promptClientID's contract.
func promptAfterBuiltInRejected(ctx context.Context, cfg config.Config, io *iostreams.IOStreams, hostname string, reason error) (string, func() error, error) {
	hint := "the instance doesn't have it yet, or an administrator removed it"
	if errors.Is(reason, errBuiltInAppScopes) {
		hint = fmt.Sprintf("an administrator can add %s to it, or you can use another application", strings.Join(scopes, " "))
	}

	if !io.IsInteractive() {
		return "", nil, fmt.Errorf("%w on %s (%s); %w", reason, hostname, hint, nonInteractiveClientIDErr(hostname))
	}

	io.LogErrorf("%s on %s (%s).\n\n", reason, hostname, hint)
	return promptClientIDChoice(ctx, cfg, io, hostname)
}

// promptClientIDChoice asks how to proceed once hostname refused glab's
// built-in application. Someone may already have registered another
// application, so pasting its ID and learning how to create one are
// separate choices.
func promptClientIDChoice(ctx context.Context, cfg config.Config, io *iostreams.IOStreams, hostname string) (string, func() error, error) {
	var choice string
	title := fmt.Sprintf("Sign in to %s with another OAuth application.\n\nHow do you want to continue?", hostname)
	if err := io.Select(ctx, &choice, title, []string{clientIDChoicePaste, clientIDChoiceShow, clientIDChoiceCancel}); err != nil {
		if errors.Is(err, iostreams.ErrUserCancelled) {
			return "", nil, nonInteractiveClientIDErr(hostname)
		}
		return "", nil, err
	}

	switch choice {
	case clientIDChoicePaste:
		return promptClientID(ctx, cfg, io, hostname)
	case clientIDChoiceShow:
		printClientIDRegistrationInstructions(io)
		return "", nil, nonInteractiveClientIDErr(hostname)
	default: // clientIDChoiceCancel
		return "", nil, nonInteractiveClientIDErr(hostname)
	}
}

// printClientIDRegistrationInstructions prints the values needed to
// register an OAuth application for glab. It never
// persists anything: the caller still returns nonInteractiveClientIDErr
// afterwards, so the exact `config set` command to run once an ID exists has
// one source of truth regardless of which exit path got here.
func printClientIDRegistrationInstructions(io *iostreams.IOStreams) {
	io.LogError()
	io.LogError(heredoc.Docf(`
		Create an OAuth application in User settings > Applications, or ask an
		administrator to create one in Admin Area > Applications or
		Group > Settings > Applications:
		  Redirect URI: %[1]s
		  Scopes:       %[2]s
		  Confidential: off (glab is a public client and cannot hold a secret)

		See also: https://docs.gitlab.com/cli/authentication/#use-your-own-oauth-application
	`, redirectURL, strings.Join(scopes, " ")))
}

// promptClientID asks for the Application ID to paste. It does not persist
// it: the returned func does, exactly the way
// `glab config set client_id <id> -g --host <hostname>` would, once the
// caller has proven the value by completing an OAuth round trip with it.
func promptClientID(ctx context.Context, cfg config.Config, io *iostreams.IOStreams, hostname string) (string, func() error, error) {
	var clientID string
	err := io.Input(ctx, &clientID, "Paste the Application ID here:", "", ValidateClientID)
	if err != nil {
		if errors.Is(err, iostreams.ErrUserCancelled) {
			return "", nil, nonInteractiveClientIDErr(hostname)
		}
		return "", nil, err
	}
	clientID = strings.TrimSpace(clientID)

	persist := func() error {
		if err := cfg.Set(hostname, "client_id", clientID); err != nil {
			return fmt.Errorf("failed to set 'client_id': %w", err)
		}
		if err := cfg.Write(); err != nil {
			return fmt.Errorf("failed to write configuration to disk: %w", err)
		}
		return nil
	}

	return clientID, persist, nil
}

// unmarshal reads the OAuth2 token for hostname out of cfg. The "token" key
// is also resolvable from GITLAB_TOKEN/GITLAB_ACCESS_TOKEN/OAUTH_TOKEN, so
// searchEnvForIdentity gates that lookup the same way it does in
// api.NewClientFromConfig: callers that act on behalf of another process
// inheriting the environment (the Docker credential helper) must pass false
// so a stray environment variable cannot substitute a different identity's
// access token here.
// ParseExpiryDate reads a stored oauth2_expiry_date, accepting the RFC822 forms
// older versions of glab wrote.
func ParseExpiryDate(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, time.RFC822, time.RFC822Z} {
		if expiry, err := time.Parse(layout, s); err == nil {
			return expiry, nil
		}
	}

	return time.Time{}, fmt.Errorf("could not parse %q as an expiry date", s)
}

func unmarshal(hostname string, cfg config.Config, searchEnvForIdentity bool) (*oauth2.Token, error) {
	result := &oauth2.Token{}
	var err error

	expiryDateString, err := cfg.Get(hostname, "oauth2_expiry_date")
	if err != nil {
		return nil, err
	}

	result.Expiry, err = ParseExpiryDate(expiryDateString)
	if err != nil {
		return nil, err
	}

	result.RefreshToken, err = cfg.Get(hostname, "oauth2_refresh_token")
	if err != nil {
		return nil, err
	}

	result.AccessToken, _, err = cfg.GetWithSource(hostname, "token", searchEnvForIdentity)
	if err != nil {
		return nil, err
	}

	return result, nil
}

func marshal(hostname string, cfg config.Config, token *oauth2.Token, clientID string) error {
	err := cfg.Set(hostname, "is_oauth2", "true")
	if err != nil {
		return err
	}

	err = cfg.Set(hostname, "oauth2_issuing_client_id", clientID)
	if err != nil {
		return err
	}

	if token.RefreshToken != "" {
		err = cfg.Set(hostname, "oauth2_refresh_token", token.RefreshToken)
		if err != nil {
			return err
		}
	}

	err = cfg.Set(hostname, "oauth2_expiry_date", token.Expiry.Format(time.RFC3339))
	if err != nil {
		return err
	}

	err = cfg.Set(hostname, "token", token.AccessToken)
	if err != nil {
		return err
	}

	return nil
}

func init() {
	config.SetCredentialMerger(mergeFresherCredentialsFromDisk)
}

// oauthCredentialKeys rotate together on every token refresh.
var oauthCredentialKeys = []string{"token", "oauth2_refresh_token", "oauth2_expiry_date", "oauth2_issuing_client_id"}

// mergeFresherCredentialsFromDisk keeps credentials another process rotated, so
// a stale write can't roll back a single-use refresh token. Empty disk values
// are skipped, so keyring-backed hosts take only the newer expiry.
func mergeFresherCredentialsFromDisk(mem, disk *config.HostConfig) {
	diskExpiry, _ := disk.GetStringValue("oauth2_expiry_date")
	memExpiry, _ := mem.GetStringValue("oauth2_expiry_date")
	if !expiryNewer(diskExpiry, memExpiry) {
		return
	}

	for _, key := range oauthCredentialKeys {
		v, err := disk.GetStringValue(key)
		if err != nil || v == "" {
			continue
		}
		if setErr := mem.SetStringValue(key, v); setErr != nil {
			dbg.Debugf("oauth2: could not copy %q for %q from config.yml: %v", key, mem.Host, setErr)
		}
	}
	dbg.Debugf("oauth2: %q has newer credentials in config.yml, keeping them", mem.Host)
}

// expiryNewer reports whether disk is strictly newer than mem.
func expiryNewer(disk, mem string) bool {
	dt, err := ParseExpiryDate(disk)
	if err != nil {
		return false
	}
	mt, err := ParseExpiryDate(mem)
	if err != nil {
		// An empty in-memory expiry usually means `glab auth logout` cleared the
		// credentials. Adopting the disk copy would undo it.
		return false
	}
	return dt.After(mt)
}
