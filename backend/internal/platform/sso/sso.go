// Package sso is the client of EVE Online single sign-on: the authorization URL, the code and
// refresh-token exchanges, token revocation and the validation of the access token's signature and
// claims. Tokens never reach an error message, a log line or a Debug-like output: failures carry a
// fixed reason and a kind, never the response body.
package sso

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
)

const (
	eveAudience = "EVE Online"
	subPrefix   = "CHARACTER:EVE:"
	maxName     = 100
	maxOwner    = 100
	maxScopes   = 50
	maxBody     = 1 << 20

	metadataTTL  = time.Hour
	jwksTTL      = 5 * time.Minute
	jwksMinFetch = 30 * time.Second
)

// Config configures the client.
type Config struct {
	// BaseURL is the SSO issuer, https://login.eveonline.com in production. Plain http is accepted
	// only for a loopback host, so a test server can stand in and a secret never leaves in clear.
	BaseURL      *url.URL
	ClientID     string
	ClientSecret secret.Secret
	RedirectURI  string
	Scopes       []string
	UserAgent    string
	Timeout      time.Duration
}

// Kind classifies a failure.
type Kind uint8

const (
	// KindTransport: the request failed or the answer was cut off. Nothing was learned.
	KindTransport Kind = iota + 1
	// KindTokenRejected: the token endpoint refused with a status.
	KindTokenRejected
	// KindGrantRejected: the refresh token is no longer valid (invalid_grant). Permanent for that grant.
	KindGrantRejected
	// KindInvalidToken: the access token failed validation.
	KindInvalidToken
	// KindUpstream: the answer was not what the protocol promises.
	KindUpstream
	// KindMetadata: the issuer's published metadata is unusable.
	KindMetadata
)

// Error is a failure of EVE SSO. Reason is a fixed phrase that holds no token or response text.
type Error struct {
	Kind   Kind
	Reason string
	Status int
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("eve sso: %s (status %d)", e.Reason, e.Status)
	}
	return "eve sso: " + e.Reason
}

// Category is how the failure is retried: transport and server trouble is transient, a rejected
// grant needs the user, everything else is a protocol or configuration fault.
func (e *Error) Category() fault.Category {
	switch e.Kind {
	case KindTransport:
		return fault.TransientInfra
	case KindGrantRejected, KindInvalidToken:
		return fault.Authentication
	case KindTokenRejected:
		switch {
		case e.Status == 429 || e.Status >= 500:
			return fault.TransientInfra
		case e.Status == 400 || e.Status == 401 || e.Status == 403:
			return fault.Authentication
		}
		return fault.UpstreamProtocol
	case KindMetadata:
		return fault.UpstreamProtocol
	}
	return fault.UpstreamProtocol
}

// Unwrap lets fault.CategoryOf find the category.
func (e *Error) Unwrap() error { return fault.New(e.Category(), e.Reason) }

func fail(k Kind, reason string) *Error { return &Error{Kind: k, Reason: reason} }
func rejected(status int) *Error {
	return &Error{Kind: KindTokenRejected, Reason: "token endpoint refused the request", Status: status}
}
func invalid(reason string) *Error { return fail(KindInvalidToken, reason) }
func IsGrantRejected(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == KindGrantRejected
}

// Identity is what a validated access token proves. The token itself is not kept.
type Identity struct {
	Character id.Character
	Name      string
	// OwnerHash is the `owner` claim: it identifies the account that holds the character and
	// changes when the character moves. Empty when the token carries none.
	OwnerHash string
	Scopes    []string
}

// GrantTokens is what a consented exchange or a refresh returns.
type GrantTokens struct {
	Identity     Identity
	AccessToken  secret.Secret
	ExpiresAt    clock.Millis
	RefreshToken secret.Secret
}

type metadata struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	RevocationEndpoint    string `json:"revocation_endpoint"`
	// CodeChallengeMethods is what the issuer says it verifies; the client always sends S256.
	CodeChallengeMethods []string `json:"code_challenge_methods_supported"`
}

// Client talks to EVE SSO. Safe for concurrent use.
type Client struct {
	cfg  Config
	http *http.Client
	clk  clock.Clock
	// issuers are the `iss` values accepted in tokens: host, origin, and origin with a slash.
	issuers []string

	mu      sync.Mutex
	meta    *metadata
	metaAt  clock.Millis
	keys    map[string]*rsa.PublicKey
	keysAt  clock.Millis
	keysTry clock.Millis
	keysOK  bool
}

// New validates the configuration.
func New(cfg Config, clk clock.Clock) (*Client, error) {
	if cfg.BaseURL == nil || cfg.BaseURL.Host == "" || cfg.ClientID == "" {
		return nil, errors.New("sso: base URL and client id are required")
	}
	if err := checkScheme(cfg.BaseURL); err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	origin := cfg.BaseURL.Scheme + "://" + cfg.BaseURL.Host
	return &Client{
		cfg: cfg, clk: clk,
		http:    &http.Client{Timeout: cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		issuers: []string{cfg.BaseURL.Hostname(), origin, origin + "/"},
	}, nil
}

func checkScheme(u *url.URL) error {
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if ip := net.ParseIP(u.Hostname()); (ip != nil && ip.IsLoopback()) || u.Hostname() == "localhost" {
			return nil
		}
	}
	return errors.New("sso: the issuer must use https (http only for loopback)")
}

func sameOrigin(a, b *url.URL) bool { return a.Scheme == b.Scheme && a.Host == b.Host }

// readBody reads at most maxBody bytes; a longer body is a protocol fault, a short read a transport one.
func readBody(r io.Reader) ([]byte, *Error) {
	b, err := io.ReadAll(io.LimitReader(r, maxBody+1))
	if err != nil {
		return nil, fail(KindTransport, "response was cut off")
	}
	if len(b) > maxBody {
		return nil, fail(KindUpstream, "response is too large")
	}
	return b, nil
}

func (c *Client) get(ctx context.Context, u string) ([]byte, *Error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fail(KindMetadata, "invalid issuer URL")
	}
	c.decorate(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fail(KindTransport, "request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &Error{Kind: KindTransport, Reason: "unexpected status", Status: resp.StatusCode}
	}
	return readBody(resp.Body)
}

func (c *Client) decorate(req *http.Request) {
	if c.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", c.cfg.UserAgent)
	}
	req.Header.Set("Accept", "application/json")
}

func (c *Client) metadata(ctx context.Context) (*metadata, *url.URL, error) {
	c.mu.Lock()
	m, at := c.meta, c.metaAt
	c.mu.Unlock()
	now := c.clk.Now()
	if m == nil || now.Plus(-metadataTTL) >= at {
		raw, e := c.get(ctx, strings.TrimRight(c.cfg.BaseURL.String(), "/")+"/.well-known/oauth-authorization-server")
		if e != nil {
			return nil, nil, e
		}
		var fresh metadata
		if err := json.Unmarshal(raw, &fresh); err != nil {
			return nil, nil, fail(KindMetadata, "metadata is not valid")
		}
		if strings.TrimRight(fresh.Issuer, "/") != strings.TrimRight(c.cfg.BaseURL.String(), "/") {
			return nil, nil, fail(KindMetadata, "issuer does not match the configured issuer")
		}
		for _, ep := range []string{fresh.AuthorizationEndpoint, fresh.TokenEndpoint, fresh.JWKSURI, fresh.RevocationEndpoint} {
			if ep == "" {
				continue
			}
			u, err := url.Parse(ep)
			// The client secret goes to the token endpoint, so every endpoint stays on the issuer's origin.
			if err != nil || !sameOrigin(u, c.cfg.BaseURL) {
				return nil, nil, fail(KindMetadata, "endpoint is not on the issuer's origin")
			}
		}
		if fresh.AuthorizationEndpoint == "" || fresh.TokenEndpoint == "" || fresh.JWKSURI == "" {
			return nil, nil, fail(KindMetadata, "metadata is incomplete")
		}
		// An issuer that does not say it verifies S256 could ignore the challenge, which would switch
		// PKCE off without anyone noticing.
		if !slices.Contains(fresh.CodeChallengeMethods, "S256") {
			return nil, nil, fail(KindMetadata, "S256 code challenge is not supported")
		}
		c.mu.Lock()
		c.meta, c.metaAt = &fresh, now
		c.mu.Unlock()
		m = &fresh
	}
	return m, c.cfg.BaseURL, nil
}

// AuthorizeURL is the page the user opens to log in, with the configured scopes.
func (c *Client) AuthorizeURL(ctx context.Context, state, challenge string) (string, error) {
	return c.AuthorizeURLWithScopes(ctx, state, challenge, c.cfg.Scopes)
}

// AuthorizeURLWithScopes asks for exactly scopes (a grant consent); none omits the parameter.
func (c *Client) AuthorizeURLWithScopes(ctx context.Context, state, challenge string, scopes []string) (string, error) {
	m, _, err := c.metadata(ctx)
	if err != nil {
		return "", err
	}
	u, perr := url.Parse(m.AuthorizationEndpoint)
	if perr != nil {
		return "", fail(KindMetadata, "invalid authorization endpoint")
	}
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", c.cfg.ClientID)
	q.Set("redirect_uri", c.cfg.RedirectURI)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *Client) tokenRequest(ctx context.Context, endpoint string, form url.Values, mapInvalidGrant bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fail(KindTransport, "token request failed")
	}
	req.SetBasicAuth(c.cfg.ClientID, c.cfg.ClientSecret.Reveal())
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.decorate(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fail(KindTransport, "token request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if mapInvalidGrant && (resp.StatusCode == 400 || resp.StatusCode == 401) {
			if body, e := readBody(resp.Body); e == nil {
				var eb struct {
					Error string `json:"error"`
				}
				if json.Unmarshal(body, &eb) == nil && eb.Error == "invalid_grant" {
					return nil, fail(KindGrantRejected, "the refresh token was rejected")
				}
			}
		}
		return nil, rejected(resp.StatusCode)
	}
	body, e := readBody(resp.Body)
	if e != nil {
		return nil, e
	}
	return body, nil
}

// ExchangeCode trades an authorization code for a token, validates it and returns the identity.
// No token is kept.
func (c *Client) ExchangeCode(ctx context.Context, code string, verifier secret.Secret) (Identity, error) {
	m, _, err := c.metadata(ctx)
	if err != nil {
		return Identity{}, err
	}
	body, err := c.tokenRequest(ctx, m.TokenEndpoint, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier.Reveal()}, "redirect_uri": {c.cfg.RedirectURI},
	}, false)
	if err != nil {
		return Identity{}, err
	}
	var tr struct {
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(body, &tr) != nil || tr.AccessToken == "" {
		return Identity{}, fail(KindUpstream, "token response is not valid")
	}
	ident, _, err := c.validate(ctx, tr.AccessToken, m.JWKSURI)
	return ident, err
}

// ExchangeCodeForGrant is ExchangeCode for a consented grant (ADR 0029): it keeps the refresh token.
func (c *Client) ExchangeCodeForGrant(ctx context.Context, code string, verifier secret.Secret) (GrantTokens, error) {
	m, _, err := c.metadata(ctx)
	if err != nil {
		return GrantTokens{}, err
	}
	body, err := c.tokenRequest(ctx, m.TokenEndpoint, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier.Reveal()}, "redirect_uri": {c.cfg.RedirectURI},
	}, false)
	if err != nil {
		return GrantTokens{}, err
	}
	return c.grantTokens(ctx, body, m, nil)
}

// Refresh trades a refresh token for a new access token. A response without a new refresh token
// keeps the one that was sent. invalid_grant is KindGrantRejected.
func (c *Client) Refresh(ctx context.Context, refresh secret.Secret) (GrantTokens, error) {
	m, _, err := c.metadata(ctx)
	if err != nil {
		return GrantTokens{}, err
	}
	body, err := c.tokenRequest(ctx, m.TokenEndpoint, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh.Reveal()}}, true)
	if err != nil {
		return GrantTokens{}, err
	}
	return c.grantTokens(ctx, body, m, &refresh)
}

// Revoke asks EVE to revoke a refresh token.
func (c *Client) Revoke(ctx context.Context, refresh secret.Secret) error {
	m, _, err := c.metadata(ctx)
	if err != nil {
		return err
	}
	if m.RevocationEndpoint == "" {
		return fail(KindMetadata, "no revocation endpoint is published")
	}
	_, err = c.tokenRequest(ctx, m.RevocationEndpoint, url.Values{"token": {refresh.Reveal()}, "token_type_hint": {"refresh_token"}}, false)
	return err
}

func (c *Client) grantTokens(ctx context.Context, body []byte, m *metadata, previous *secret.Secret) (GrantTokens, error) {
	var tr struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if json.Unmarshal(body, &tr) != nil || tr.AccessToken == "" {
		return GrantTokens{}, fail(KindUpstream, "token response is not valid")
	}
	var refresh secret.Secret
	switch {
	case tr.RefreshToken != "":
		refresh = secret.New(tr.RefreshToken)
	case previous != nil:
		refresh = *previous
	default:
		return GrantTokens{}, fail(KindUpstream, "token response has no refresh token")
	}
	ident, exp, err := c.validate(ctx, tr.AccessToken, m.JWKSURI)
	if err != nil {
		return GrantTokens{}, err
	}
	return GrantTokens{Identity: ident, AccessToken: secret.New(tr.AccessToken), ExpiresAt: clock.Millis(exp * 1000), RefreshToken: refresh}, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// keyFor returns the signing key by id. The set is cached for five minutes; an unknown key id
// triggers a refetch, at most one every thirty seconds, so a rotation is picked up without letting
// forged key ids drive traffic.
func (c *Client) keyFor(ctx context.Context, uri, kid string) (*rsa.PublicKey, error) {
	now := c.clk.Now()
	c.mu.Lock()
	k, have := c.keys[kid]
	fresh := c.keysOK && now.Plus(-jwksTTL) < c.keysAt
	canTry := !c.keysOK || now.Plus(-jwksMinFetch) >= c.keysTry
	c.mu.Unlock()
	if have && fresh {
		return k, nil
	}
	if !canTry {
		if have {
			return k, nil
		}
		return nil, invalid("signing key is unknown")
	}
	c.mu.Lock()
	c.keysTry = now
	c.mu.Unlock()
	raw, e := c.get(ctx, uri)
	if e != nil {
		return nil, e
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if json.Unmarshal(raw, &set) != nil {
		return nil, fail(KindUpstream, "key set is not valid")
	}
	keys := map[string]*rsa.PublicKey{}
	for _, j := range set.Keys {
		if j.Kty != "RSA" || (j.Alg != "" && j.Alg != "RS256") || j.Kid == "" {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(j.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(j.E)
		if err1 != nil || err2 != nil || len(nb) < 256 || len(eb) == 0 || len(eb) > 4 {
			continue
		}
		e := 0
		for _, b := range eb {
			e = e<<8 | int(b)
		}
		keys[j.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}
	}
	c.mu.Lock()
	c.keys, c.keysAt, c.keysOK = keys, now, true
	c.mu.Unlock()
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, invalid("signing key is unknown")
}

func parseOwner(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil || s == "" || utf8.RuneCountInString(s) > maxOwner || hasControl(s) {
		return "", invalid("owner claim is not acceptable")
	}
	return s, nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func parseSub(sub string) (id.Character, error) {
	digits, ok := strings.CutPrefix(sub, subPrefix)
	if !ok {
		return id.Character{}, invalid("subject is not a character")
	}
	if digits == "" || len(digits) > 19 {
		return id.Character{}, invalid("subject id is malformed")
	}
	var v uint64
	for _, r := range digits {
		if r < '0' || r > '9' {
			return id.Character{}, invalid("subject id is malformed")
		}
		v = v*10 + uint64(r-'0')
		if v > 1<<63-1 {
			return id.Character{}, invalid("subject id is out of range")
		}
	}
	if v == 0 {
		return id.Character{}, invalid("subject id is out of range")
	}
	return id.NewCharacter(v), nil
}

func parseScopes(raw json.RawMessage) ([]string, error) {
	var out []string
	switch {
	case len(raw) == 0 || string(raw) == "null":
	case raw[0] == '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil, invalid("scope list is malformed")
		}
		out = strings.Fields(s)
	case raw[0] == '[':
		if json.Unmarshal(raw, &out) != nil {
			return nil, invalid("scope list is malformed")
		}
	default:
		return nil, invalid("scope list is malformed")
	}
	if len(out) > maxScopes {
		return nil, invalid("too many scopes")
	}
	return out, nil
}

func audienceOK(raw json.RawMessage, clientID string) bool {
	var items []string
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &items) != nil {
		return false
	}
	has := func(w string) bool {
		for _, i := range items {
			if i == w {
				return true
			}
		}
		return false
	}
	return has(clientID) && has(eveAudience)
}

// validate checks the signature and every claim. Expiry uses the injected clock.
func (c *Client) validate(ctx context.Context, jwt, jwksURI string) (Identity, int64, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return Identity{}, 0, invalid("token is malformed")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return Identity{}, 0, invalid("token is malformed")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if json.Unmarshal(hb, &header) != nil {
		return Identity{}, 0, invalid("token is malformed")
	}
	if header.Alg != "RS256" {
		return Identity{}, 0, invalid("unsupported signing algorithm")
	}
	if header.Kid == "" {
		return Identity{}, 0, invalid("token has no key id")
	}
	key, err := c.keyFor(ctx, jwksURI, header.Kid)
	if err != nil {
		return Identity{}, 0, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return Identity{}, 0, invalid("token is malformed")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return Identity{}, 0, invalid("signature or claims are invalid")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Identity{}, 0, invalid("token is malformed")
	}
	var cl struct {
		Iss   string          `json:"iss"`
		Aud   json.RawMessage `json:"aud"`
		Sub   string          `json:"sub"`
		Name  string          `json:"name"`
		Owner json.RawMessage `json:"owner"`
		Scp   json.RawMessage `json:"scp"`
		Exp   *int64          `json:"exp"`
	}
	if json.Unmarshal(pb, &cl) != nil {
		return Identity{}, 0, invalid("token is malformed")
	}
	if cl.Exp == nil {
		return Identity{}, 0, invalid("token has no expiry")
	}
	if *cl.Exp <= int64(c.clk.Now())/1000 {
		return Identity{}, 0, invalid("token has expired")
	}
	trusted := false
	for _, f := range c.issuers {
		if cl.Iss == f {
			trusted = true
		}
	}
	if !trusted {
		return Identity{}, 0, invalid("issuer is not trusted")
	}
	if !audienceOK(cl.Aud, c.cfg.ClientID) {
		return Identity{}, 0, invalid("audience is wrong")
	}
	ch, err := parseSub(cl.Sub)
	if err != nil {
		return Identity{}, 0, err
	}
	if cl.Name == "" || utf8.RuneCountInString(cl.Name) > maxName || hasControl(cl.Name) {
		return Identity{}, 0, invalid("character name is not acceptable")
	}
	owner, err := parseOwner(cl.Owner)
	if err != nil {
		return Identity{}, 0, err
	}
	scopes, err := parseScopes(cl.Scp)
	if err != nil {
		return Identity{}, 0, err
	}
	return Identity{Character: ch, Name: cl.Name, OwnerHash: owner, Scopes: scopes}, *cl.Exp, nil
}
