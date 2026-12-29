package sso

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"

	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
)

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fail(KindTransport, "operating system randomness unavailable")
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// ChallengeFor is BASE64URL(SHA256(verifier)) (RFC 7636, S256).
func ChallengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// PKCE returns a verifier (32 random bytes, base64url, 43 characters) and its S256 challenge.
func PKCE() (secret.Secret, string, error) {
	v, err := randomToken()
	if err != nil {
		return secret.Secret{}, "", err
	}
	return secret.New(v), ChallengeFor(v), nil
}

// RandomState is an OAuth state, a session token or a login binding: 256 bits from the operating system.
func RandomState() (string, error) { return randomToken() }
