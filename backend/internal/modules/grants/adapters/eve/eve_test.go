package eve_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/eve"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

const redirect = "https://app.example.test/auth/callback"

func rig(t *testing.T) (*ssotest.Server, application.SSO, *clock.Manual) {
	t.Helper()
	clk := clock.NewManual(1_800_000_000_000)
	srv := ssotest.New(t, clk)
	c, err := sso.New(srv.Config(redirect, []string{"base"}), clk)
	if err != nil {
		t.Fatal(err)
	}
	return srv, eve.NewSSO(c), clk
}

func TestConsentRoundTripCarriesScopesCharacterAndOwner(t *testing.T) {
	srv, adapter, clk := rig(t)
	ctx := context.Background()
	srv.NextLogin(ssotest.Claims{Character: 7, Name: "Pilot", Owner: "o-1"})
	var s eve.Secrets
	verifier, challenge, err := s.PKCE()
	if err != nil {
		t.Fatal(err)
	}
	u, err := adapter.AuthorizeURL(ctx, "g1.state", challenge, []string{"esi-a.v1", "esi-b.v1"})
	if err != nil || !strings.Contains(u, "esi-a.v1") || !strings.Contains(u, "esi-b.v1") {
		t.Fatalf("%q %v", u, err)
	}
	code := follow(t, u)
	tok, err := adapter.Exchange(ctx, code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	if tok.Character != id.NewCharacter(7) || tok.OwnerHash != "o-1" || tok.Name != "Pilot" || tok.Refresh.Reveal() == "" ||
		len(tok.Scopes) != 2 || tok.ExpiresAt <= clk.Now() {
		t.Fatalf("%+v", tok)
	}
	again, err := adapter.Refresh(ctx, tok.Refresh)
	if err != nil || again.Refresh.Reveal() == tok.Refresh.Reveal() {
		t.Fatalf("refresh should rotate: %v", err)
	}
}

func TestRejectedRefreshIsReportedAsGrantRejectedAndOtherFailuresAreNot(t *testing.T) {
	srv, adapter, _ := rig(t)
	ctx := context.Background()
	srv.RejectRefresh = true
	if _, err := adapter.Refresh(ctx, secret.New("refresh-unknown")); !errors.Is(err, application.ErrGrantRejected) {
		t.Fatalf("invalid_grant must map to ErrGrantRejected: %v", err)
	}
	srv.RejectRefresh = false
	srv.TokenStatus = 503
	_, err := adapter.Refresh(ctx, secret.New("whatever"))
	if err == nil || errors.Is(err, application.ErrGrantRejected) {
		t.Fatalf("an outage is not a rejection: %v", err)
	}
	if strings.Contains(err.Error(), "whatever") {
		t.Fatal("the refresh token appears in an error")
	}
}

func TestRevokeReachesTheEndpoint(t *testing.T) {
	srv, adapter, _ := rig(t)
	if err := adapter.Revoke(context.Background(), secret.New("rt-1")); err != nil {
		t.Fatal(err)
	}
	if len(srv.Revoked) != 1 || srv.Revoked[0] != "rt-1" {
		t.Fatalf("%v", srv.Revoked)
	}
}

func TestSecretsAreFreshAndGrantIDsAreValid(t *testing.T) {
	var s eve.Secrets
	a, _ := s.State()
	b, _ := s.State()
	g1, err := s.Grant()
	g2, _ := s.Grant()
	if a == b || err != nil || g1.IsZero() || g1 == g2 {
		t.Fatal("not random")
	}
}
