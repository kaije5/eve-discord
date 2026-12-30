// Package ssotest is a controllable stand-in for EVE SSO: authorization, token, key set and
// revocation endpoints that sign real RS256 tokens with a throwaway key. Tests of the SSO client,
// the web sign-in and the grants use it so no test reaches the real service.
package ssotest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso"
)

// Claims is the identity a token proves.
type Claims struct {
	Character uint64
	Name      string
	Owner     string
	Scopes    []string
}

// Server is the fake SSO. The exported fields can be changed between calls.
type Server struct {
	URL      string
	ClientID string
	Secret   string
	Key      *rsa.PrivateKey
	KeyID    string

	clk clock.Clock
	srv *httptest.Server

	mu         sync.Mutex
	next       Claims
	codes      map[string]codeGrant
	refreshes  map[string]Claims
	seq        int
	TokenCalls int
	JWKSCalls  int
	Revoked    []string
	// RejectRefresh makes refresh requests answer invalid_grant.
	RejectRefresh bool
	// TokenStatus, when not zero, makes the token endpoint answer that status with an empty body.
	TokenStatus int
	// NoRotation keeps the refresh token the same instead of issuing a new one.
	NoRotation bool
	// WrongAudience signs tokens for another client id.
	WrongAudience bool
	// TokenLifetimeSeconds is the access token lifetime; default 1199 like EVE.
	TokenLifetimeSeconds int64
}

type codeGrant struct {
	claims    Claims
	challenge string
}

// New starts the server and stops it when the test ends.
func New(tb testing.TB, clk clock.Clock) *Server {
	tb.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		tb.Fatal(err)
	}
	s := &Server{ClientID: "test-client", Secret: "test-secret", Key: key, KeyID: "key-1", clk: clk,
		codes: map[string]codeGrant{}, refreshes: map[string]Claims{}, TokenLifetimeSeconds: 1199}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-authorization-server", s.metadata)
	mux.HandleFunc("/v2/oauth/authorize", s.authorize)
	mux.HandleFunc("/v2/oauth/token", s.token)
	mux.HandleFunc("/v2/oauth/revoke", s.revoke)
	mux.HandleFunc("/oauth/jwks", s.jwks)
	s.srv = httptest.NewServer(mux)
	s.URL = s.srv.URL
	tb.Cleanup(s.srv.Close)
	return s
}

// CurrentRefresh is the newest refresh token the server issued for the character and has not had
// revoked; empty when there is none. A client that rotates correctly stores exactly this one.
func (s *Server) CurrentRefresh(character uint64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	best, bestSeq := "", -1
	for tok, c := range s.refreshes {
		var n int
		if c.Character != character {
			continue
		}
		if _, err := fmt.Sscanf(tok, "refresh-%d", &n); err == nil && n > bestSeq {
			best, bestSeq = tok, n
		}
	}
	return best
}

// NextLogin sets who the next authorization will sign in.
func (s *Server) NextLogin(c Claims) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = c
}

func (s *Server) metadata(w http.ResponseWriter, _ *http.Request) {
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer": s.URL, "authorization_endpoint": s.URL + "/v2/oauth/authorize", "token_endpoint": s.URL + "/v2/oauth/token",
		"jwks_uri": s.URL + "/oauth/jwks", "revocation_endpoint": s.URL + "/v2/oauth/revoke",
		// EVE publishes the supported PKCE methods; the Rust client refuses an issuer without S256.
		"code_challenge_methods_supported": []string{"S256"}})
}

// authorize plays the user's consent: it redirects to the registered redirect URI with a fresh code
// bound to the PKCE challenge of this request.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != s.ClientID || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("response_type") != "code" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.seq++
	code := fmt.Sprintf("code-%d", s.seq)
	claims := s.next
	if sc := q.Get("scope"); sc != "" {
		claims.Scopes = strings.Fields(sc)
	}
	s.codes[code] = codeGrant{claims: claims, challenge: q.Get("code_challenge")}
	s.mu.Unlock()
	to, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect", http.StatusBadRequest)
		return
	}
	v := to.Query()
	v.Set("code", code)
	v.Set("state", q.Get("state"))
	to.RawQuery = v.Encode()
	http.Redirect(w, r, to.String(), http.StatusFound)
}

func (s *Server) basicOK(r *http.Request) bool {
	u, p, ok := r.BasicAuth()
	return ok && u == s.ClientID && p == s.Secret
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.TokenCalls++
	if !s.basicOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if s.TokenStatus != 0 {
		w.WriteHeader(s.TokenStatus)
		return
	}
	_ = r.ParseForm()
	var claims Claims
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		g, ok := s.codes[r.PostForm.Get("code")]
		delete(s.codes, r.PostForm.Get("code")) // single use
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		claims = g.claims
	case "refresh_token":
		c, ok := s.refreshes[r.PostForm.Get("refresh_token")]
		if !ok || s.RejectRefresh {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		claims = c
	default:
		http.Error(w, "unsupported", http.StatusBadRequest)
		return
	}
	out := map[string]any{"access_token": s.mint(claims, s.TokenLifetimeSeconds), "token_type": "Bearer", "expires_in": s.TokenLifetimeSeconds}
	if len(claims.Scopes) > 0 || r.PostForm.Get("grant_type") == "refresh_token" {
		old := r.PostForm.Get("refresh_token")
		if s.NoRotation && old != "" {
			out["refresh_token"] = old
		} else {
			s.seq++
			rt := fmt.Sprintf("refresh-%d", s.seq)
			s.refreshes[rt] = claims
			out["refresh_token"] = rt
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.basicOK(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	_ = r.ParseForm()
	s.Revoked = append(s.Revoked, r.PostForm.Get("token"))
	delete(s.refreshes, r.PostForm.Get("token"))
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (s *Server) jwks(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	s.JWKSCalls++
	s.mu.Unlock()
	e := []byte{0, 0, 0, 0}
	e[0], e[1], e[2], e[3] = byte(s.Key.E>>24), byte(s.Key.E>>16), byte(s.Key.E>>8), byte(s.Key.E)
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": s.KeyID, "n": b64(s.Key.N.Bytes()), "e": b64(trimZeros(e))}}})
}

func trimZeros(b []byte) []byte {
	for len(b) > 1 && b[0] == 0 {
		b = b[1:]
	}
	return b
}

// Mint signs an access token for claims that lives lifetime seconds from the server's clock.
func (s *Server) Mint(c Claims, lifetimeSeconds int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mint(c, lifetimeSeconds)
}

func (s *Server) mint(c Claims, lifetime int64) string {
	aud := []string{s.ClientID, "EVE Online"}
	if s.WrongAudience {
		aud = []string{"someone-else", "EVE Online"}
	}
	pl := map[string]any{"iss": s.URL, "aud": aud, "sub": fmt.Sprintf("CHARACTER:EVE:%d", c.Character), "name": c.Name,
		"exp": int64(s.clk.Now())/1000 + lifetime, "scp": c.Scopes}
	if c.Owner != "" {
		pl["owner"] = c.Owner
	}
	return s.Sign(map[string]any{"alg": "RS256", "typ": "JWT", "kid": s.KeyID}, pl)
}

// Sign signs arbitrary header and claims with the server's key, for tests of malformed tokens.
func (s *Server) Sign(header, claims map[string]any) string {
	hb, _ := json.Marshal(header)
	pb, _ := json.Marshal(claims)
	signing := b64(hb) + "." + b64(pb)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.Key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return signing + "." + b64(sig)
}

// Config returns a client configuration pointed at this server.
func (s *Server) Config(redirect string, scopes []string) sso.Config {
	u, _ := url.Parse(s.URL)
	return sso.Config{BaseURL: u, ClientID: s.ClientID, ClientSecret: secretOf(s.Secret), RedirectURI: redirect, Scopes: scopes, UserAgent: "test-agent"}
}

// Counts returns the token and key-set requests so far.
func (s *Server) Counts() (token, jwks int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.TokenCalls, s.JWKSCalls
}
