package sso_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

const redirect = "https://app.example.test/auth/callback"

type rig struct {
	srv *ssotest.Server
	c   *sso.Client
	clk *clock.Manual
}

func newRig(t *testing.T, scopes ...string) rig {
	t.Helper()
	clk := clock.NewManual(1_800_000_000_000)
	srv := ssotest.New(t, clk)
	c, err := sso.New(srv.Config(redirect, scopes), clk)
	if err != nil {
		t.Fatal(err)
	}
	return rig{srv: srv, c: c, clk: clk}
}

// login plays the browser: authorize at the fake SSO and return the code it redirects with.
func (r rig) login(t *testing.T, claims ssotest.Claims) (code, verifier string) {
	t.Helper()
	r.srv.NextLogin(claims)
	v, challenge, err := sso.PKCE()
	if err != nil {
		t.Fatal(err)
	}
	u, err := r.c.AuthorizeURL(context.Background(), "state-1", challenge)
	if err != nil {
		t.Fatal(err)
	}
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("state") != "state-1" {
		t.Fatalf("redirect %v %v", loc, err)
	}
	return loc.Query().Get("code"), v.Reveal()
}

var pilot = ssotest.Claims{Character: 2112625428, Name: "Test Pilot", Owner: "owner-hash-1"}

func TestAuthorizeURLCarriesPKCEStateScopesAndRedirect(t *testing.T) {
	r := newRig(t, "esi-skills.read_skills.v1")
	u, err := r.c.AuthorizeURL(context.Background(), "S", "C")
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.Parse(u)
	v := q.Query()
	if v.Get("response_type") != "code" || v.Get("client_id") != "test-client" || v.Get("redirect_uri") != redirect ||
		v.Get("state") != "S" || v.Get("code_challenge") != "C" || v.Get("code_challenge_method") != "S256" || v.Get("scope") != "esi-skills.read_skills.v1" {
		t.Fatalf("%v", v)
	}
	none := newRig(t)
	u2, _ := none.c.AuthorizeURL(context.Background(), "S", "C")
	if strings.Contains(u2, "scope=") {
		t.Fatal("scope parameter present for identity-only login")
	}
}

func TestPKCEIsS256OfTheVerifierAndStatesDiffer(t *testing.T) {
	v, ch, err := sso.PKCE()
	if err != nil || len(v.Reveal()) != 43 || ch != sso.ChallengeFor(v.Reveal()) {
		t.Fatalf("%v %v", ch, err)
	}
	// RFC 7636 appendix B test vector.
	if got := sso.ChallengeFor("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("challenge %s", got)
	}
	a, _ := sso.RandomState()
	b, _ := sso.RandomState()
	if a == b || len(a) != 43 {
		t.Fatal("state not random")
	}
}

func TestExchangeValidatesTheTokenAndReturnsTheIdentity(t *testing.T) {
	r := newRig(t)
	code, verifier := r.login(t, pilot)
	id, err := r.c.ExchangeCode(context.Background(), code, secretOf(verifier))
	if err != nil || id.Character.Get() != 2112625428 || id.Name != "Test Pilot" || id.OwnerHash != "owner-hash-1" {
		t.Fatalf("%+v %v", id, err)
	}
	// A code is single use at EVE; a second exchange is refused and carries no body text.
	_, err = r.c.ExchangeCode(context.Background(), code, secretOf(verifier))
	var se *sso.Error
	if !errors.As(err, &se) || se.Kind != sso.KindTokenRejected {
		t.Fatalf("replay: %v", err)
	}
}

func TestExchangeWithAWrongPKCEVerifierIsRefused(t *testing.T) {
	r := newRig(t)
	code, _ := r.login(t, pilot)
	if _, err := r.c.ExchangeCode(context.Background(), code, secretOf("not-the-verifier")); err == nil {
		t.Fatal("accepted a foreign verifier")
	}
}

func TestIdentityWithoutOwnerClaimHasEmptyOwner(t *testing.T) {
	r := newRig(t)
	code, v := r.login(t, ssotest.Claims{Character: 5, Name: "No Owner"})
	id, err := r.c.ExchangeCode(context.Background(), code, secretOf(v))
	if err != nil || id.OwnerHash != "" {
		t.Fatalf("%+v %v", id, err)
	}
}

func TestTokenValidationRefusesEveryBadClaim(t *testing.T) {
	r := newRig(t)
	good := func() map[string]any {
		return map[string]any{"iss": r.srv.URL, "aud": []string{"test-client", "EVE Online"}, "sub": "CHARACTER:EVE:42", "name": "N",
			"exp": int64(r.clk.Now())/1000 + 600, "scp": []string{}}
	}
	hdr := map[string]any{"alg": "RS256", "kid": "key-1"}
	mut := map[string]func(map[string]any){
		"expired":        func(c map[string]any) { c["exp"] = int64(r.clk.Now())/1000 - 1 },
		"no exp":         func(c map[string]any) { delete(c, "exp") },
		"wrong issuer":   func(c map[string]any) { c["iss"] = "https://evil.example" },
		"no audience":    func(c map[string]any) { c["aud"] = []string{"EVE Online"} },
		"string aud":     func(c map[string]any) { c["aud"] = "test-client" },
		"no sub":         func(c map[string]any) { delete(c, "sub") },
		"not character":  func(c map[string]any) { c["sub"] = "CORPORATION:EVE:42" },
		"zero id":        func(c map[string]any) { c["sub"] = "CHARACTER:EVE:0" },
		"huge id":        func(c map[string]any) { c["sub"] = "CHARACTER:EVE:99999999999999999999" },
		"signed id":      func(c map[string]any) { c["sub"] = "CHARACTER:EVE:-5" },
		"empty name":     func(c map[string]any) { c["name"] = "" },
		"control name":   func(c map[string]any) { c["name"] = "a\nb" },
		"long name":      func(c map[string]any) { c["name"] = strings.Repeat("x", 101) },
		"owner number":   func(c map[string]any) { c["owner"] = 5 },
		"owner control":  func(c map[string]any) { c["owner"] = "a\x00b" },
		"too many scope": func(c map[string]any) { c["scp"] = make([]string, 51) },
		"scope object":   func(c map[string]any) { c["scp"] = map[string]any{} },
	}
	for name, m := range mut {
		t.Run(name, func(t *testing.T) {
			c := good()
			m(c)
			if _, err := r.c.ValidateForTest(context.Background(), r.srv.Sign(hdr, c)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := r.c.ValidateForTest(context.Background(), r.srv.Sign(hdr, good())); err != nil {
		t.Fatalf("the unmodified token must pass: %v", err)
	}
	for name, h := range map[string]map[string]any{"alg none": {"alg": "none", "kid": "key-1"}, "HS256": {"alg": "HS256", "kid": "key-1"}, "no kid": {"alg": "RS256"}, "unknown kid": {"alg": "RS256", "kid": "other"}} {
		t.Run(name, func(t *testing.T) {
			if _, err := r.c.ValidateForTest(context.Background(), r.srv.Sign(h, good())); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	t.Run("tampered payload", func(t *testing.T) {
		tok := r.srv.Sign(hdr, good())
		parts := strings.Split(tok, ".")
		other := r.srv.Sign(hdr, map[string]any{"iss": r.srv.URL, "aud": []string{"test-client", "EVE Online"}, "sub": "CHARACTER:EVE:999", "name": "N", "exp": int64(r.clk.Now())/1000 + 600})
		forged := parts[0] + "." + strings.Split(other, ".")[1] + "." + parts[2]
		if _, err := r.c.ValidateForTest(context.Background(), forged); err == nil {
			t.Fatal("signature not checked against the payload")
		}
	})
}

func TestTokenExpiryUsesTheInjectedClock(t *testing.T) {
	r := newRig(t)
	tok := r.srv.Mint(pilot, 100)
	if _, err := r.c.ValidateForTest(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(101 * time.Second)
	if _, err := r.c.ValidateForTest(context.Background(), tok); err == nil {
		t.Fatal("expired token accepted")
	}
}

func TestWrongAudienceFromTheServerIsRefused(t *testing.T) {
	r := newRig(t)
	r.srv.WrongAudience = true
	code, v := r.login(t, pilot)
	if _, err := r.c.ExchangeCode(context.Background(), code, secretOf(v)); err == nil {
		t.Fatal("token for another application accepted")
	}
}

func TestKeySetIsCachedAndAnUnknownKeyRefetchesAtMostOncePerThirtySeconds(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := r.c.ValidateForTest(ctx, r.srv.Mint(pilot, 600)); err != nil {
			t.Fatal(err)
		}
	}
	if _, jwks := r.srv.Counts(); jwks != 1 {
		t.Fatalf("key set fetched %d times", jwks)
	}
	forged := r.srv.Sign(map[string]any{"alg": "RS256", "kid": "rotated"}, map[string]any{"exp": 1})
	for i := 0; i < 5; i++ {
		_, _ = r.c.ValidateForTest(ctx, forged)
	}
	if _, jwks := r.srv.Counts(); jwks != 1 {
		t.Fatalf("forged key ids drove %d fetches", jwks)
	}
	r.clk.Advance(31 * time.Second)
	_, _ = r.c.ValidateForTest(ctx, forged)
	if _, jwks := r.srv.Counts(); jwks != 2 {
		t.Fatalf("no refetch after the minimum interval: %d", jwks)
	}
}

func grantLogin(t *testing.T, r rig) sso.GrantTokens {
	t.Helper()
	claims := pilot
	claims.Scopes = []string{"esi-skills.read_skills.v1"}
	code, v := r.login(t, claims)
	g, err := r.c.ExchangeCodeForGrant(context.Background(), code, secretOf(v))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGrantExchangeKeepsTheRefreshTokenAndReportsExpiryAndScopes(t *testing.T) {
	r := newRig(t, "esi-skills.read_skills.v1")
	g := grantLogin(t, r)
	if g.RefreshToken.Reveal() == "" || g.AccessToken.Reveal() == "" || g.Identity.Scopes[0] != "esi-skills.read_skills.v1" {
		t.Fatalf("%+v", g.Identity)
	}
	if want := r.clk.Now().Plus(1199 * time.Second); g.ExpiresAt != want {
		t.Fatalf("expires %v want %v", g.ExpiresAt, want)
	}
	if s := g.RefreshToken.GoString() + g.AccessToken.GoString(); strings.Contains(s, "refresh-") {
		t.Fatal("token visible in GoString")
	}
}

func TestRefreshRotatesOrKeepsTheTokenAndMapsInvalidGrant(t *testing.T) {
	r := newRig(t, "esi-skills.read_skills.v1")
	g := grantLogin(t, r)
	ctx := context.Background()
	g2, err := r.c.Refresh(ctx, g.RefreshToken)
	if err != nil || g2.RefreshToken.Reveal() == g.RefreshToken.Reveal() {
		t.Fatalf("expected a rotated token: %v", err)
	}
	r.srv.NoRotation = true
	g3, err := r.c.Refresh(ctx, g2.RefreshToken)
	if err != nil || g3.RefreshToken.Reveal() != g2.RefreshToken.Reveal() {
		t.Fatalf("a response without a new token keeps the old one: %v", err)
	}
	r.srv.RejectRefresh = true
	_, err = r.c.Refresh(ctx, g3.RefreshToken)
	if !sso.IsGrantRejected(err) {
		t.Fatalf("invalid_grant: %v", err)
	}
	if fault.CategoryOf(err) != fault.Authentication {
		t.Fatalf("category %v", fault.CategoryOf(err))
	}
}

func TestServerTroubleIsTransientAndErrorsNeverCarryTokens(t *testing.T) {
	r := newRig(t, "esi-skills.read_skills.v1")
	g := grantLogin(t, r)
	r.srv.TokenStatus = 503
	_, err := r.c.Refresh(context.Background(), g.RefreshToken)
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("503 is %v", fault.CategoryOf(err))
	}
	if strings.Contains(err.Error(), g.RefreshToken.Reveal()) || strings.Contains(err.Error(), "test-secret") {
		t.Fatalf("secret in error: %v", err)
	}
}

func TestRevokeSendsTheRefreshTokenWithClientCredentials(t *testing.T) {
	r := newRig(t, "esi-skills.read_skills.v1")
	g := grantLogin(t, r)
	if err := r.c.Revoke(context.Background(), g.RefreshToken); err != nil {
		t.Fatal(err)
	}
	if len(r.srv.Revoked) != 1 || r.srv.Revoked[0] != g.RefreshToken.Reveal() {
		t.Fatalf("revoked %v", r.srv.Revoked)
	}
}

func TestMetadataOnAnotherOriginIsRefusedBeforeTheSecretIsSent(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("secret sent to a foreign origin") }))
	defer evil.Close()
	var base string
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"issuer":"` + base + `","authorization_endpoint":"` + base + `/a","token_endpoint":"` + evil.URL + `/token","jwks_uri":"` + base + `/j"}`))
	}))
	defer meta.Close()
	base = meta.URL
	u, _ := url.Parse(base)
	c, err := sso.New(sso.Config{BaseURL: u, ClientID: "x", ClientSecret: secretOf("s"), RedirectURI: redirect}, clock.NewManual(1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExchangeCode(context.Background(), "code", secretOf("v")); err == nil {
		t.Fatal("token endpoint on a foreign origin accepted")
	}
}

func TestIssuerMismatchAndPlainHTTPToARemoteHostAreRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"issuer":"https://other.example","authorization_endpoint":"/a","token_endpoint":"/t","jwks_uri":"/j"}`))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	c, _ := sso.New(sso.Config{BaseURL: u, ClientID: "x", ClientSecret: secretOf("s")}, clock.NewManual(1))
	if _, err := c.AuthorizeURL(context.Background(), "s", "c"); err == nil {
		t.Fatal("issuer mismatch accepted")
	}
	remote, _ := url.Parse("http://login.example.test")
	if _, err := sso.New(sso.Config{BaseURL: remote, ClientID: "x"}, clock.NewManual(1)); err == nil {
		t.Fatal("client secret could be sent over plain http to a remote host")
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	hit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	c, _ := sso.New(sso.Config{BaseURL: u, ClientID: "x", ClientSecret: secretOf("s")}, clock.NewManual(1))
	if _, err := c.AuthorizeURL(context.Background(), "s", "c"); err == nil || hit {
		t.Fatalf("redirect followed: hit=%v err=%v", hit, err)
	}
}
