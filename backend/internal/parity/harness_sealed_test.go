package parity

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/vault"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
)

// encryptionKey is SECURITY__ENCRYPTION_KEY of both backends (a synthetic key of this harness only).
const encryptionKey = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="

// openSealed opens a stored refresh token the way the backend under test does. The Go backend uses
// its own vault. The Rust reference's format is AES-256-GCM with nonce || ciphertext || tag, the key
// id the first four bytes of the key's SHA-256 in hex and "grants/v1|grant|workspace|character" as
// associated data (modules/grants/src/vault.rs); it is opened here with the standard library, so a
// wrong reading of the format shows as a credential that does not open.
func (b *Backend) openSealed(row map[string]any, keyID string, sealed []byte) (string, bool, error) {
	plain, current, err := b.openRaw(row, keyID, sealed)
	if err != nil {
		return "", false, err
	}
	// The stand-in numbers its tokens in the order requests arrive, which two jobs running at once
	// decide: the number is incidental, whether the stored token is the character's newest is not.
	character, _ := row["character_id"].(int64)
	if plain == b.sso.CurrentRefresh(uint64(character)) {
		return "the newest refresh token of the character", current, nil
	}
	return "an older refresh token or one the stand-in never issued", current, nil
}

func (b *Backend) openRaw(row map[string]any, keyID string, sealed []byte) (string, bool, error) {
	key, err := base64.StdEncoding.DecodeString(encryptionKey)
	if err != nil {
		return "", false, err
	}
	grant, _ := row["grant_id"].(string)
	ws, _ := row["workspace_id"].(string)
	var character uint64
	switch c := row["character_id"].(type) {
	case int64:
		character = uint64(c)
	default:
		return "", false, errors.New("the character is not a number")
	}
	if b.kind == Go {
		g, err := id.ParseGrant(grant)
		if err != nil {
			return "", false, err
		}
		w, err := id.ParseWorkspace(ws)
		if err != nil {
			return "", false, err
		}
		ring, err := vault.New(key, nil)
		if err != nil {
			return "", false, err
		}
		plain, err := ring.Open(application.Sealed{KeyID: keyID, Bytes: sealed}, application.Binding{Grant: g, Workspace: w, Character: id.NewCharacter(character)})
		if err != nil {
			return "", false, err
		}
		return plain.Reveal(), keyID == ring.CurrentKeyID(), nil
	}
	sum := sha256.Sum256(key)
	current := hex.EncodeToString(sum[:4])
	if keyID != current {
		return "", false, errors.New("another key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", false, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", false, err
	}
	if len(sealed) < aead.NonceSize()+aead.Overhead() {
		return "", false, errors.New("too short")
	}
	plain, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte(fmt.Sprintf("grants/v1|%s|%s|%d", grant, ws, character)))
	if err != nil {
		return "", false, err
	}
	return string(plain), true, nil
}
