package oauth2

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"golang.org/x/oauth2"

	"gitlab.com/gitlab-org/api/client-go/v3/gitlaboauth2"

	"gitlab.com/gitlab-org/cli/internal/config"
	"gitlab.com/gitlab-org/cli/internal/glinstance"
	"gitlab.com/gitlab-org/cli/internal/iostreams"
)

// StartDeviceFlow performs the OAuth 2.0 Device Authorization Grant (RFC 8628).
// It displays a one-time user code and verification URL, polls the token endpoint
// until the user completes authorization on a separate device, then persists the
// resulting token using the same on-disk shape as StartFlow.
func StartDeviceFlow(ctx context.Context, cfg config.Config, io *iostreams.IOStreams, httpClient *http.Client, hostname string) (string, error) {
	clientID, err := resolveClientID(cfg, hostname)
	if err != nil {
		return "", err
	}

	ctx = context.WithValue(ctx, oauth2.HTTPClient, httpClient)
	baseURL, err := oauthBaseURL(cfg, hostname, glinstance.DefaultProtocol)
	if err != nil {
		return "", err
	}

	token, clientID, persistClientID, err := authorizeWithFallback(ctx, cfg, io, hostname, clientID, func(clientID string) (*oauth2.Token, error) {
		return authorizeDevice(ctx, io, baseURL, hostname, clientID)
	})
	if err != nil {
		return "", err
	}

	// clientID just completed a real OAuth round trip, so it's proven now:
	// only commit it to config at this point, not on the paste itself.
	if err := persistClientID(); err != nil {
		return "", err
	}

	if err := marshal(hostname, cfg, token, clientID); err != nil {
		return "", err
	}

	return token.AccessToken, nil
}

func authorizeDevice(ctx context.Context, io *iostreams.IOStreams, baseURL, hostname, clientID string) (*oauth2.Token, error) {
	// RFC 8628 has no redirect; pass "" for redirectURL.
	oauthCfg := gitlaboauth2.NewOAuth2Config(baseURL, clientID, "", scopes)

	da, err := oauthCfg.DeviceAuth(ctx)
	if err != nil {
		return nil, deviceAuthErr(err, hostname)
	}

	io.LogErrorf("\nFirst copy your one-time code: %s\n", da.UserCode)
	io.LogErrorf("Then open this URL on any device to authorize: %s\n\n", da.VerificationURI)
	io.LogError("Waiting for authorization...")

	token, err := oauthCfg.DeviceAccessToken(ctx, da)
	if err != nil {
		return nil, fmt.Errorf("device authorization failed: %w", err)
	}
	return token, nil
}

// deviceAuthErr reports a client the device authorization endpoint refused
// the same way the web preflight does.
func deviceAuthErr(err error, hostname string) error {
	if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		switch {
		case retrieveErr.ErrorCode == "invalid_client":
			return rejectedClientIDErr(hostname)
		case retrieveErr.ErrorCode == "access_denied":
			return fmt.Errorf("%w on %s; an administrator can enable it on the application, or you can use --web", errDeviceGrantDisabled, hostname)
		case retrieveErr.Response != nil && retrieveErr.Response.StatusCode == http.StatusNotFound:
			return fmt.Errorf("%w on %s (it needs GitLab 17.9 or later); check the hostname and subfolder, or use --web", errNoDeviceEndpoint, hostname)
		}
	}
	return fmt.Errorf("failed to start device authorization: %w", err)
}
