package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"gitlab.com/gitlab-org/cli/internal/oauth2"
)

// CredentialKind names the scheme a caller must use to present a credential.
type CredentialKind string

const (
	CredentialPAT      CredentialKind = "pat"
	CredentialOAuth2   CredentialKind = "oauth2"
	CredentialJobToken CredentialKind = "job-token"
)

var (
	ErrUnauthenticated = errors.New("glab is not authenticated; run `glab auth login` to authenticate")

	// Callers that need a particular kind should report this as "not that kind"
	// in their own words rather than surfacing the wrapped Go type name.
	ErrUnsupportedAuthSource = errors.New("unsupported authentication method")

	// ErrRefreshFailed marks a failed OAuth2 token refresh.
	ErrRefreshFailed = errors.New("failed to refresh the OAuth2 token")

	// ErrLoginExpired marks a failed refresh that only logging in again fixes,
	// unlike a GitLab or network that is down.
	ErrLoginExpired = errors.New("the OAuth2 login has expired")
)

// refreshFailedError matches ErrRefreshFailed, and ErrLoginExpired when
// expired, with the message of ErrRefreshFailed: the Duo CLI shows its
// "session expired" message only when the error contains it.
type refreshFailedError struct {
	err     error
	expired bool
}

func (e refreshFailedError) Error() string {
	return ErrRefreshFailed.Error() + ": " + e.err.Error()
}

func (e refreshFailedError) Unwrap() []error {
	if e.expired {
		return []error{ErrRefreshFailed, ErrLoginExpired, e.err}
	}
	return []error{ErrRefreshFailed, e.err}
}

// unauthenticatedError matches ErrUnauthenticated but keeps its own message,
// which names the host to log in to.
type unauthenticatedError struct {
	err error
}

func (e unauthenticatedError) Error() string {
	return e.err.Error()
}

func (e unauthenticatedError) Unwrap() []error {
	return []error{e.err, ErrUnauthenticated}
}

// Credential is the resolved credential a client authenticates with. Callers
// that only need to set a request header should use AuthSource().Header().
type Credential struct {
	Kind  CredentialKind
	Token string

	// Zero and empty respectively when the credential does not expire and when
	// the session behind it cannot be renewed.
	Expiry       time.Time
	RefreshToken string
}

// CredentialKind reports the kind of credential the client holds without
// resolving it, so a caller that accepts only some kinds can refuse before
// Credential renews an OAuth2 token it is not going to use.
func (c *Client) CredentialKind() (CredentialKind, error) {
	return credentialKind(c.AuthSource())
}

// Credential resolves the credential the client authenticates with, renewing an
// expired OAuth2 access token on the way. ctx does not reach that renewal:
// x/oauth2's TokenSource has no context-aware Token method.
func (c *Client) Credential(ctx context.Context) (Credential, error) {
	as := c.AuthSource()

	kind, err := credentialKind(as)
	if err != nil {
		return Credential{}, err
	}

	cred := Credential{Kind: kind}
	switch as := as.(type) {
	case gitlab.OAuthTokenSource:
		token, err := as.TokenSource.Token()
		if err != nil {
			return Credential{}, refreshFailedError{err: err, expired: oauth2.RefreshRefused(err)}
		}
		cred.Token = token.AccessToken
		cred.Expiry = token.Expiry
		cred.RefreshToken = token.RefreshToken
	case oauth2AccessTokenOnlyAuthSource:
		if err := as.checkExpiry(); err != nil {
			return Credential{}, refreshFailedError{err: err, expired: true}
		}
		cred.Token = as.token
		cred.Expiry = as.expiry
	case gitlab.AccessTokenAuthSource:
		cred.Token = as.Token
	case gitlab.JobTokenAuthSource:
		cred.Token = as.Token
	}

	if cred.Token == "" {
		return Credential{}, fmt.Errorf("%w: %T holds no token", ErrUnsupportedAuthSource, as)
	}
	return cred, nil
}

// credentialKind is the single place that maps an auth source onto a kind.
func credentialKind(as gitlab.AuthSource) (CredentialKind, error) {
	switch as.(type) {
	case gitlab.OAuthTokenSource, oauth2AccessTokenOnlyAuthSource:
		return CredentialOAuth2, nil
	case gitlab.AccessTokenAuthSource:
		return CredentialPAT, nil
	case gitlab.JobTokenAuthSource:
		return CredentialJobToken, nil
	case gitlab.Unauthenticated:
		return "", ErrUnauthenticated
	default:
		return "", fmt.Errorf("%w: %T", ErrUnsupportedAuthSource, as)
	}
}
