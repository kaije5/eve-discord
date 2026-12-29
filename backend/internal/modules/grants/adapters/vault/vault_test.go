package vault_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/vault"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func binding(t *testing.T, g, ws string, ch uint64) application.Binding {
	t.Helper()
	gid, err := id.ParseGrant(g)
	if err != nil {
		t.Fatal(err)
	}
	w, err := id.ParseWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	return application.Binding{Grant: gid, Workspace: w, Character: id.NewCharacter(ch)}
}

const (
	g1 = "0000000000000000000000000000000a"
	g2 = "0000000000000000000000000000000b"
	w1 = "000000000000000000000000000000a1"
	w2 = "000000000000000000000000000000b2"
)

func TestSealThenOpenReturnsTheTokenAndNeverTheSameCiphertextTwice(t *testing.T) {
	r, err := vault.New(key(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	b := binding(t, g1, w1, 42)
	a, err := r.Seal(secret.New("refresh-token"), b)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := r.Seal(secret.New("refresh-token"), b)
	if bytes.Equal(a.Bytes, c.Bytes) {
		t.Fatal("nonce reused")
	}
	if bytes.Contains(a.Bytes, []byte("refresh-token")) {
		t.Fatal("plaintext in the ciphertext")
	}
	got, err := r.Open(a, b)
	if err != nil || got.Reveal() != "refresh-token" {
		t.Fatalf("%v", err)
	}
	if !strings.HasPrefix(a.KeyID, "g1-") || len(a.KeyID) != 11 || a.KeyID != r.CurrentKeyID() {
		t.Fatalf("key id %q", a.KeyID)
	}
}

func TestACiphertextOpensOnlyForTheRowItWasSealedFor(t *testing.T) {
	r, _ := vault.New(key(1), nil)
	s, _ := r.Seal(secret.New("t"), binding(t, g1, w1, 42))
	for name, b := range map[string]application.Binding{
		"other grant":     binding(t, g2, w1, 42),
		"other workspace": binding(t, g1, w2, 42),
		"other character": binding(t, g1, w1, 43),
	} {
		if _, err := r.Open(s, b); !errors.Is(err, application.ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTamperedOrTruncatedCiphertextDoesNotOpen(t *testing.T) {
	r, _ := vault.New(key(1), nil)
	b := binding(t, g1, w1, 42)
	s, _ := r.Seal(secret.New("t"), b)
	flipped := application.Sealed{KeyID: s.KeyID, Bytes: append([]byte(nil), s.Bytes...)}
	flipped.Bytes[len(flipped.Bytes)-1] ^= 1
	for name, x := range map[string]application.Sealed{"flipped": flipped, "short": {KeyID: s.KeyID, Bytes: s.Bytes[:5]}, "empty": {KeyID: s.KeyID}} {
		if _, err := r.Open(x, b); !errors.Is(err, application.ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPreviousKeyOnlyDecryptsAndAWrongKeyFailsClosed(t *testing.T) {
	old, _ := vault.New(key(1), nil)
	b := binding(t, g1, w1, 42)
	sealedOld, _ := old.Seal(secret.New("t"), b)
	rotated, _ := vault.New(key(2), key(1))
	if got, err := rotated.Open(sealedOld, b); err != nil || got.Reveal() != "t" {
		t.Fatalf("previous key must still open: %v", err)
	}
	fresh, _ := rotated.Seal(secret.New("t"), b)
	if fresh.KeyID == sealedOld.KeyID || fresh.KeyID != rotated.CurrentKeyID() {
		t.Fatal("new seals must use the current key")
	}
	other, _ := vault.New(key(3), nil)
	if _, err := other.Open(sealedOld, b); !errors.Is(err, application.ErrUnknownKey) {
		t.Fatalf("unknown key: %v", err)
	}
}

func TestACredentialSealedByTheRustBackendIsNeverOpened(t *testing.T) {
	r, _ := vault.New(key(1), nil)
	// The Rust backend names its keys with eight hex digits and no prefix, and binds the ciphertext
	// to a different associated-data string: even the right key must not be tried.
	rust := application.Sealed{KeyID: "a1b2c3d4", Bytes: bytes.Repeat([]byte{7}, 40)}
	if _, err := r.Open(rust, binding(t, g1, w1, 42)); !errors.Is(err, application.ErrLegacyKey) {
		t.Fatalf("%v", err)
	}
}

func TestKeyLengthIsChecked(t *testing.T) {
	if _, err := vault.New(make([]byte, 16), nil); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := vault.New(key(1), make([]byte, 5)); err == nil {
		t.Fatal("short previous key accepted")
	}
}

func TestNoFormattingOfTheRingRevealsKeyMaterial(t *testing.T) {
	r, _ := vault.New(key(9), key(8))
	for _, s := range []string{fmt.Sprintf("%v", r), fmt.Sprintf("%+v", r), fmt.Sprintf("%#v", r)} {
		if strings.Contains(s, string(key(9))) || strings.Contains(s, "\t\t\t\t") {
			t.Fatalf("key bytes in %q", s)
		}
	}
}
