// Package eve connects the grants module to EVE single sign-on and to the operating system's
// randomness: it implements the SSO and Secrets ports.
package eve

import (
	"context"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
)

// client is the part of the SSO client this adapter calls.
type client interface {
	AuthorizeURLWithScopes(ctx context.Context, state, challenge string, scopes []string) (string, error)
	ExchangeCodeForGrant(ctx context.Context, code string, verifier secret.Secret) (sso.GrantTokens, error)
	Refresh(ctx context.Context, refresh secret.Secret) (sso.GrantTokens, error)
	Revoke(ctx context.Context, refresh secret.Secret) error
}

// SSO implements application.SSO.
type SSO struct{ c client }

// NewSSO wraps the SSO client.
func NewSSO(c client) SSO { return SSO{c: c} }

var _ application.SSO = SSO{}

func tokens(t sso.GrantTokens) application.Tokens {
	return application.Tokens{Character: t.Identity.Character, Name: t.Identity.Name, OwnerHash: t.Identity.OwnerHash,
		Scopes: t.Identity.Scopes, Access: t.AccessToken, Refresh: t.RefreshToken, ExpiresAt: t.ExpiresAt}
}

func (s SSO) AuthorizeURL(ctx context.Context, state, challenge string, scopes []string) (string, error) {
	return s.c.AuthorizeURLWithScopes(ctx, state, challenge, scopes)
}

func (s SSO) Exchange(ctx context.Context, code string, verifier secret.Secret) (application.Tokens, error) {
	t, err := s.c.ExchangeCodeForGrant(ctx, code, verifier)
	if err != nil {
		return application.Tokens{}, err
	}
	return tokens(t), nil
}

// Refresh reports a refresh token EVE refuses as application.ErrGrantRejected; any other failure
// keeps its category and is retried by the caller later.
func (s SSO) Refresh(ctx context.Context, refresh secret.Secret) (application.Tokens, error) {
	t, err := s.c.Refresh(ctx, refresh)
	if err != nil {
		if sso.IsGrantRejected(err) {
			return application.Tokens{}, fmt.Errorf("%w", application.ErrGrantRejected)
		}
		return application.Tokens{}, err
	}
	return tokens(t), nil
}

func (s SSO) Revoke(ctx context.Context, refresh secret.Secret) error {
	return s.c.Revoke(ctx, refresh)
}

// Secrets implements application.Secrets with operating system randomness.
type Secrets struct{}

var _ application.Secrets = Secrets{}

func (Secrets) State() (string, error) { return sso.RandomState() }

func (Secrets) PKCE() (secret.Secret, string, error) { return sso.PKCE() }

func (Secrets) Grant() (id.Grant, error) { return id.ParseGrant(id.Random{}.Hex()) }
