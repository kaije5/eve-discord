package sso_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

// issuerServer is an SSO issuer whose metadata and key set the test controls. Tokens are signed by
// a ssotest server, with this server as the issuer.
type issuerServer struct {
	*httptest.Server
	meta   map[string]any
	jwks   http.HandlerFunc
	token  http.HandlerFunc
	metaN  atomic.Int32
	client *sso.Client
	clk    *clock.Manual
	signer *ssotest.Server
}

func newIssuer(t *testing.T, mutate func(meta map[string]any), timeout time.Duration) *issuerServer {
	t.Helper()
	clk := clock.NewManual(1_800_000_000_000)
	s := &issuerServer{clk: clk, signer: ssotest.New(t, clk)}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		s.metaN.Add(1)
		_ = json.NewEncoder(w).Encode(s.meta)
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) { s.jwks(w, r) })
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) { s.token(w, r) })
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	s.meta = map[string]any{"issuer": s.URL, "authorization_endpoint": s.URL + "/authorize", "token_endpoint": s.URL + "/token",
		"jwks_uri": s.URL + "/jwks", "code_challenge_methods_supported": []string{"S256"}}
	if mutate != nil {
		mutate(s.meta)
	}
	base, _ := url.Parse(s.URL)
	c, err := sso.New(sso.Config{BaseURL: base, ClientID: "test-client", ClientSecret: secretOf("test-secret"), RedirectURI: redirect, Timeout: timeout}, clk)
	if err != nil {
		t.Fatal(err)
	}
	s.client = c
	return s
}

func kindOf(err error) sso.Kind {
	var e *sso.Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// The client sends S256 and trusts the issuer's PKCE support: an issuer that does not publish S256
// could ignore the challenge, which would turn the protection off without anyone noticing.
func TestMetadataThatDoesNotOfferS256IsRefused(t *testing.T) {
	for name, methods := range map[string]any{"plain only": []string{"plain"}, "none listed": []string{}, "absent": nil} {
		s := newIssuer(t, func(m map[string]any) {
			if methods == nil {
				delete(m, "code_challenge_methods_supported")
			} else {
				m["code_challenge_methods_supported"] = methods
			}
		}, time.Second)
		if _, err := s.client.AuthorizeURL(context.Background(), "s", "c"); kindOf(err) != sso.KindMetadata {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok := newIssuer(t, nil, time.Second)
	if _, err := ok.client.AuthorizeURL(context.Background(), "s", "c"); err != nil {
		t.Fatalf("an issuer that offers S256 must work: %v", err)
	}
}

func TestMetadataFailuresNameNothingFromTheBody(t *testing.T) {
	s := newIssuer(t, nil, time.Second)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(503)
		_, _ = w.Write([]byte("secret-internal-detail"))
	}))
	defer bad.Close()
	base, _ := url.Parse(bad.URL)
	c, _ := sso.New(sso.Config{BaseURL: base, ClientID: "x", ClientSecret: secretOf("s")}, s.clk)
	_, err := c.AuthorizeURL(context.Background(), "a", "b")
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("a 503 from the issuer is %v", fault.CategoryOf(err))
	}
	if strings.Contains(err.Error(), "secret-internal-detail") {
		t.Fatalf("the body reached the error: %v", err)
	}
}

func TestMetadataWithoutAnAuthorizeEndpointIsRefused(t *testing.T) {
	s := newIssuer(t, func(m map[string]any) { delete(m, "authorization_endpoint") }, time.Second)
	if _, err := s.client.AuthorizeURL(context.Background(), "a", "b"); kindOf(err) != sso.KindMetadata {
		t.Fatalf("%v", err)
	}
}

func TestMetadataThatStreamsForeverIsCutAtTheSizeLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 64*1024)
		for i := 0; i < 64; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	c, _ := sso.New(sso.Config{BaseURL: base, ClientID: "x", ClientSecret: secretOf("s"), Timeout: 10 * time.Second}, clock.NewManual(1))
	started := time.Now()
	_, err := c.AuthorizeURL(context.Background(), "s", "c")
	if err == nil || time.Since(started) > 5*time.Second {
		t.Fatalf("the endless body was not cut: %v after %v", err, time.Since(started))
	}
}

func TestMetadataIsCachedForOneHour(t *testing.T) {
	s := newIssuer(t, nil, time.Second)
	ctx := context.Background()
	for _, advance := range []time.Duration{0, 59 * time.Minute, 2 * time.Minute} {
		s.clk.Advance(advance)
		if _, err := s.client.AuthorizeURL(ctx, "a", "b"); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.metaN.Load(); n != 2 {
		t.Fatalf("metadata fetched %d times, want 2 (first use and after the hour)", n)
	}
}

func TestTheTokenRequestUsesBasicAuthAndCarriesTheVerifierAndFailuresKeepTheirClass(t *testing.T) {
	s := newIssuer(t, nil, time.Second)
	var gotAuth, gotVerifier string
	var status int
	var body string
	s.token = func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = r.ParseForm()
		gotVerifier = r.PostForm.Get("code_verifier")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
	exchange := func() error {
		_, err := s.client.ExchangeCode(context.Background(), "the-code", secretOf("the-verifier"))
		return err
	}

	status, body = 400, `{"error":"invalid_request","error_description":"secret-detail"}`
	err := exchange()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("test-client:test-secret"))
	if gotAuth != want || gotVerifier != "the-verifier" {
		t.Fatalf("auth %q verifier %q", gotAuth, gotVerifier)
	}
	if kindOf(err) != sso.KindTokenRejected || fault.CategoryOf(err) == fault.TransientInfra || strings.Contains(err.Error(), "secret-detail") {
		t.Fatalf("400: %v (%v)", err, fault.CategoryOf(err))
	}
	status, body = 503, `internal detail`
	if err := exchange(); fault.CategoryOf(err) != fault.TransientInfra || strings.Contains(err.Error(), "internal detail") {
		t.Fatalf("503: %v (%v)", err, fault.CategoryOf(err))
	}
	status, body = 200, `<html>not json</html>`
	if err := exchange(); err == nil || strings.Contains(err.Error(), "not json") {
		t.Fatalf("a garbage body: %v", err)
	}
}

func TestASlowTokenEndpointTimesOutAsTransient(t *testing.T) {
	s := newIssuer(t, nil, 100*time.Millisecond)
	s.token = func(_ http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm() // the server notices a closed connection only once the body is read
		<-r.Context().Done()
	}
	_, err := s.client.ExchangeCode(context.Background(), "c", secretOf("v"))
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v (%v)", err, fault.CategoryOf(err))
	}
}

func TestKeySetFailuresAreTypedAndNeverCarryTheBody(t *testing.T) {
	cases := map[string]struct {
		h         http.HandlerFunc
		transient bool
	}{
		// Any status but 200 is a transport failure here (the Rust client called a 404 a key set fault
		// and a 5xx transient); both fail closed and a later attempt may succeed.
		"not found":    {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "secret-internal-detail", 404) }, true},
		"server error": {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "secret-internal-detail", 503) }, true},
		"invalid json": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("secret-internal-detail")) }, false},
		"oversized":    {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(strings.Repeat("x", 2<<20))) }, false},
		"slow":         {func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := newIssuer(t, nil, 150*time.Millisecond)
			s.jwks = c.h
			tok := s.signer.Sign(map[string]any{"alg": "RS256", "kid": "key-1"}, map[string]any{"iss": s.URL, "aud": []string{"test-client", "EVE Online"},
				"sub": "CHARACTER:EVE:42", "name": "N", "exp": int64(s.clk.Now())/1000 + 600})
			_, err := s.client.ValidateForTest(context.Background(), tok)
			if err == nil {
				t.Fatal("accepted without a key set")
			}
			if (fault.CategoryOf(err) == fault.TransientInfra) != c.transient {
				t.Errorf("category %v, transient want %v", fault.CategoryOf(err), c.transient)
			}
			if strings.Contains(err.Error(), "secret-internal-detail") {
				t.Errorf("the body reached the error: %v", err)
			}
		})
	}
}

func TestEveryIssuerFormScopeFormAndTheLargestSignedIDAreAccepted(t *testing.T) {
	r := newRig(t)
	host := strings.TrimPrefix(r.srv.URL, "http://")
	host = host[:strings.LastIndex(host, ":")]
	hdr := map[string]any{"alg": "RS256", "kid": "key-1"}
	claims := func(iss string, scp any, sub string) map[string]any {
		c := map[string]any{"iss": iss, "aud": []string{"test-client", "EVE Online"}, "sub": sub, "name": "N", "exp": int64(r.clk.Now())/1000 + 600}
		if scp != nil {
			c["scp"] = scp
		}
		return c
	}
	for _, iss := range []string{host, r.srv.URL, r.srv.URL + "/"} {
		if _, err := r.c.ValidateForTest(context.Background(), r.srv.Sign(hdr, claims(iss, nil, "CHARACTER:EVE:42"))); err != nil {
			t.Errorf("issuer form %q: %v", iss, err)
		}
	}
	for name, scp := range map[string]any{"array": []string{"a.v1", "b.v1"}, "string": "a.v1 b.v1", "absent": nil} {
		id, err := r.c.ValidateForTest(context.Background(), r.srv.Sign(hdr, claims(r.srv.URL, scp, "CHARACTER:EVE:42")))
		if err != nil || len(id.Scopes) != map[string]int{"array": 2, "string": 2, "absent": 0}[name] {
			t.Errorf("scopes as %s: %+v %v", name, id.Scopes, err)
		}
	}
	id, err := r.c.ValidateForTest(context.Background(), r.srv.Sign(hdr, claims(r.srv.URL, nil, "CHARACTER:EVE:9223372036854775807")))
	if err != nil || id.Character.Get() != 1<<63-1 {
		t.Errorf("the largest signed id: %+v %v", id, err)
	}
}

func TestTheOwnerClaimChangesWhenACharacterChangesAccounts(t *testing.T) {
	r := newRig(t)
	owner := func(o string) string {
		code, v := r.login(t, ssotest.Claims{Character: 5, Name: "Mover", Owner: o})
		id, err := r.c.ExchangeCode(context.Background(), code, secretOf(v))
		if err != nil {
			t.Fatal(err)
		}
		return id.OwnerHash
	}
	if a, b := owner("hash-before"), owner("hash-after"); a != "hash-before" || b != "hash-after" || a == b {
		t.Fatalf("owner hashes %q %q", a, b)
	}
}

func TestTheKeySetIsRefetchedOnlyAfterFiveMinutes(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	check := func(wantFetches int) {
		t.Helper()
		if _, err := r.c.ValidateForTest(ctx, r.srv.Mint(pilot, 3600)); err != nil {
			t.Fatal(err)
		}
		if _, n := r.srv.Counts(); n != wantFetches {
			t.Fatalf("key set fetched %d times, want %d", n, wantFetches)
		}
	}
	check(1)
	r.clk.Advance(4*time.Minute + 59*time.Second)
	check(1)
	r.clk.Advance(2 * time.Second)
	check(2)
}

func TestTokensThatAreNotWholeSignedJWTsOrLackEVEOnlineAreRefused(t *testing.T) {
	r := newRig(t)
	hdr := map[string]any{"alg": "RS256", "kid": "key-1"}
	good := r.srv.Sign(hdr, map[string]any{"iss": r.srv.URL, "aud": []string{"test-client", "EVE Online"}, "sub": "CHARACTER:EVE:42", "name": "N", "exp": int64(r.clk.Now())/1000 + 600})
	parts := strings.Split(good, ".")
	for name, tok := range map[string]string{"truncated": parts[0] + "." + parts[1], "one part": parts[0], "empty": "", "garbage": "not.a.jwt", "empty signature": parts[0] + "." + parts[1] + "."} {
		if _, err := r.c.ValidateForTest(context.Background(), tok); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	noEVE := r.srv.Sign(hdr, map[string]any{"iss": r.srv.URL, "aud": []string{"test-client"}, "sub": "CHARACTER:EVE:42", "name": "N", "exp": int64(r.clk.Now())/1000 + 600})
	if _, err := r.c.ValidateForTest(context.Background(), noEVE); err == nil {
		t.Error("a token that is not for EVE Online was accepted")
	}
}

func TestAGrantExchangeWithoutARefreshTokenIsAProtocolFaultAndRefreshChecksTheAudience(t *testing.T) {
	s := newIssuer(t, nil, time.Second)
	claims := ssotest.Claims{Character: 42, Name: "N", Owner: "o"}
	access := func(aud []string) string {
		return s.signer.Sign(map[string]any{"alg": "RS256", "kid": "key-1"}, map[string]any{"iss": s.URL, "aud": aud, "sub": "CHARACTER:EVE:42", "name": claims.Name,
			"owner": claims.Owner, "scp": []string{"esi-skills.read_skills.v1"}, "exp": int64(s.clk.Now())/1000 + 600})
	}
	var body func() map[string]any
	s.token = func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(body()) }
	// Redirects are not followed, so serve the signer's key set directly.
	s.jwks = func(w http.ResponseWriter, r *http.Request) {
		resp, err := http.Get(s.signer.URL + "/oauth/jwks")
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}

	body = func() map[string]any {
		return map[string]any{"access_token": access([]string{"test-client", "EVE Online"}), "token_type": "Bearer", "expires_in": 1199}
	}
	if _, err := s.client.ExchangeCodeForGrant(context.Background(), "c", secretOf("v")); kindOf(err) != sso.KindUpstream {
		t.Fatalf("no refresh token: %v", err)
	}
	body = func() map[string]any {
		return map[string]any{"access_token": access([]string{"another-client", "EVE Online"}), "refresh_token": "r2", "token_type": "Bearer", "expires_in": 1199}
	}
	if _, err := s.client.Refresh(context.Background(), secretOf("r1")); kindOf(err) != sso.KindInvalidToken {
		t.Fatalf("a refreshed token for another application: %v", err)
	}
}

func TestRevokingWithoutARevocationEndpointIsAMetadataError(t *testing.T) {
	s := newIssuer(t, nil, time.Second) // the metadata above has no revocation_endpoint
	if err := s.client.Revoke(context.Background(), secretOf("r1")); kindOf(err) != sso.KindMetadata {
		t.Fatalf("%v", err)
	}
}
