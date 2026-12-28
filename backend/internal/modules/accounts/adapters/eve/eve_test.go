package eve_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/adapters/eve"
	"github.com/kaije5/eve-discord/backend/internal/modules/accounts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
)

type fakeSSO struct {
	ident sso.Identity
	err   error
}

func (fakeSSO) AuthorizeURL(_ context.Context, state, challenge string) (string, error) {
	return "https://login.example.test/?state=" + state + "&c=" + challenge, nil
}
func (f fakeSSO) ExchangeCode(context.Context, string, secret.Secret) (sso.Identity, error) {
	return f.ident, f.err
}

func TestExchangeMapsTheVerifiedIdentityAndNeverLeaksTheCause(t *testing.T) {
	i := eve.NewIdentity(fakeSSO{ident: sso.Identity{Character: id.NewCharacter(7), Name: "P", OwnerHash: "o"}})
	c, err := i.Exchange(context.Background(), "code", secret.New("v"))
	if err != nil || c.Character != id.NewCharacter(7) || c.Name != "P" || c.OwnerHash != "o" {
		t.Fatalf("%+v %v", c, err)
	}
	bad := eve.NewIdentity(fakeSSO{err: &sso.Error{Kind: sso.KindTransport, Reason: "request failed"}})
	_, err = bad.Exchange(context.Background(), "code", secret.New("v"))
	var de *domain.Error
	if !errors.As(err, &de) || de.Category() != fault.TransientInfra {
		t.Fatalf("%v", err)
	}
}

func TestSecretsAreRandomAndPKCEIsS256(t *testing.T) {
	var s eve.Secrets
	a, _ := s.State()
	b, _ := s.State()
	v, ch, err := s.PKCE()
	if a == b || err != nil || ch != sso.ChallengeFor(v.Reveal()) {
		t.Fatal("bad secrets")
	}
}
