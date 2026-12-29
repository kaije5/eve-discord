// Package vault seals refresh tokens (ADR 0029) with AES-256-GCM: a random nonce per seal, and the
// grant, workspace and character as associated data so a stored value cannot be moved to another
// row. Keys come from configuration; the ring holds the current key and, while a rotation is in
// progress, the previous one for opening only.
//
// The Go backend never opens a credential the Rust backend sealed: its key ids have no "g1-" prefix
// and its associated data differs. Such a row means the user must consent again.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
)

const keyIDPrefix = "g1-"

type key struct {
	id   string
	aead cipher.AEAD
}

func newKey(raw []byte) (key, error) {
	if len(raw) != 32 {
		return key{}, errors.New("vault: an encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return key{}, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return key{}, err
	}
	// The id names the key without revealing it: four bytes of its digest.
	sum := sha256.Sum256(raw)
	return key{id: keyIDPrefix + hex.EncodeToString(sum[:4]), aead: aead}, nil
}

// Ring is the keys this process holds. It prints key ids only.
type Ring struct {
	current  key
	previous *key
}

var _ application.Vault = (*Ring)(nil)

// New builds a ring from a current key and an optional previous one.
func New(current, previous []byte) (*Ring, error) {
	c, err := newKey(current)
	if err != nil {
		return nil, err
	}
	r := &Ring{current: c}
	if previous != nil {
		p, err := newKey(previous)
		if err != nil {
			return nil, err
		}
		r.previous = &p
	}
	return r, nil
}

// FromSecrets builds a ring from configured key material.
func FromSecrets(current secret.Bytes, previous *secret.Bytes) (*Ring, error) {
	var prev []byte
	if previous != nil {
		prev = previous.Reveal()
	}
	return New(current.Reveal(), prev)
}

func (r *Ring) String() string {
	prev := "none"
	if r.previous != nil {
		prev = r.previous.id
	}
	return fmt.Sprintf("vault.Ring{current: %s, previous: %s}", r.current.id, prev)
}

func (r *Ring) GoString() string { return r.String() }

// CurrentKeyID is the id of the key new credentials are sealed with.
func (r *Ring) CurrentKeyID() string { return r.current.id }

func aad(b application.Binding) []byte {
	return []byte(fmt.Sprintf("grants/go1|%s|%s|%d", b.Grant, b.Workspace, b.Character.Get()))
}

// Seal encrypts plain with the current key.
func (r *Ring) Seal(plain secret.Secret, b application.Binding) (application.Sealed, error) {
	nonce := make([]byte, r.current.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return application.Sealed{}, errors.New("vault: operating system randomness unavailable")
	}
	out := r.current.aead.Seal(nonce, nonce, []byte(plain.Reveal()), aad(b))
	return application.Sealed{KeyID: r.current.id, Bytes: out}, nil
}

// Open decrypts a credential for the row b names. Any mismatch is ErrCorrupt.
func (r *Ring) Open(s application.Sealed, b application.Binding) (secret.Secret, error) {
	if !strings.HasPrefix(s.KeyID, keyIDPrefix) {
		return secret.Secret{}, application.ErrLegacyKey
	}
	var k *key
	switch {
	case s.KeyID == r.current.id:
		k = &r.current
	case r.previous != nil && s.KeyID == r.previous.id:
		k = r.previous
	default:
		return secret.Secret{}, application.ErrUnknownKey
	}
	n := k.aead.NonceSize()
	if len(s.Bytes) < n+k.aead.Overhead() {
		return secret.Secret{}, application.ErrCorrupt
	}
	plain, err := k.aead.Open(nil, s.Bytes[:n], s.Bytes[n:], aad(b))
	if err != nil {
		return secret.Secret{}, application.ErrCorrupt
	}
	return secret.New(string(plain)), nil
}
