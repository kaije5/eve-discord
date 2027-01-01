package vault_test

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/adapters/vault"
)

// Any text that can be a token opens again exactly as sealed, whatever its bytes are.
func TestAnyPlaintextRoundTrips(t *testing.T) {
	r, err := vault.New(key(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	b := binding(t, g1, w1, 100)
	rng := rand.New(rand.NewSource(7))
	cases := []string{"", "a", "refresh-token", "ünïcödé ✓ 日本語", strings.Repeat("x", 4096), "\x00\x01 nul bytes \x00"}
	for i := 0; i < 300; i++ {
		buf := make([]byte, rng.Intn(200))
		for j := range buf {
			buf[j] = byte(rng.Intn(256))
		}
		cases = append(cases, string(buf))
	}
	for _, plain := range cases {
		sealed, err := r.Seal(secret.New(plain), b)
		if err != nil {
			t.Fatalf("seal %q: %v", plain, err)
		}
		got, err := r.Open(sealed, b)
		if err != nil || got.Reveal() != plain {
			t.Fatalf("round trip of %q: got %q, %v", plain, got.Reveal(), err)
		}
	}
}

// The id of the current key tells keys apart, so rotation can find what needs re-sealing, and says
// nothing about the key.
func TestTheCurrentKeyIDChangesWithTheKeyAndHoldsNoKeyMaterial(t *testing.T) {
	a, err := vault.New(key(1), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := vault.New(key(2), nil)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := vault.New(key(1), nil)
	if a.CurrentKeyID() == b.CurrentKeyID() || a.CurrentKeyID() != again.CurrentKeyID() {
		t.Fatalf("ids %q %q %q", a.CurrentKeyID(), b.CurrentKeyID(), again.CurrentKeyID())
	}
	if !strings.HasPrefix(a.CurrentKeyID(), "g1-") || len(a.CurrentKeyID()) != len("g1-")+8 {
		t.Fatalf("id shape %q", a.CurrentKeyID())
	}
}
