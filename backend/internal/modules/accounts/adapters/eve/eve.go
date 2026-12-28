// Package eve connects the accounts module to EVE single sign-on and to the operating system's
// randomness: it implements the Identity and Secrets ports.
package eve

import (
	"context"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
)

// sso is the part of the SSO client this adapter calls.
type ssoClient interface {
	AuthorizeURL(ctx context.Context, state, challenge string) (string, error)
	ExchangeCode(ctx context.Context, code string, verifier secret.Secret) (sso.Identity, error)
}

// Identity implements application.Identity.
type Identity struct{ c ssoClient }

// NewIdentity wraps the SSO client.
func NewIdentity(c ssoClient) Identity { return Identity{c: c} }

var _ application.Identity = Identity{}

func (i Identity) AuthorizeURL(ctx context.Context, state, challenge string) (string, error) {
	return i.c.AuthorizeURL(ctx, state, challenge)
}

// Exchange trades the code for a verified identity. An unclassified failure is reported as an
// upstream protocol fault, never as success.
func (i Identity) Exchange(ctx context.Context, code string, verifier secret.Secret) (domain.IdentityClaim, error) {
	ident, err := i.c.ExchangeCode(ctx, code, verifier)
	if err != nil {
		return domain.IdentityClaim{}, domain.Identity(fault.CategoryOf(err))
	}
	return domain.IdentityClaim{Character: ident.Character, Name: ident.Name, OwnerHash: ident.OwnerHash}, nil
}

// Secrets implements application.Secrets with operating system randomness.
type Secrets struct{}

var _ application.Secrets = Secrets{}

func (Secrets) State() (string, error) { return sso.RandomState() }

func (Secrets) PKCE() (secret.Secret, string, error) { return sso.PKCE() }
