package secret_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

const canary = "canary-value-9f3a"

// Every way a value can be printed must hide it.
func TestSecretNeverPrints(t *testing.T) {
	s := secret.New(canary)
	type holder struct {
		Token secret.Secret
		Key   secret.Bytes
	}
	h := holder{Token: s, Key: secret.NewBytes([]byte(canary))}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "token", s, "holder", h)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "token", s, "holder", h)
	js, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	outputs := []string{
		fmt.Sprint(s), fmt.Sprintf("%v %+v %#v %s %q %x %d", s, s, s, s, s, s, s),
		fmt.Sprintf("%v %+v %#v %s %q %x", h, h, h, h, h, h), fmt.Sprint(&h), fmt.Sprint(h.Key),
		string(js), buf.String(),
	}
	for i, out := range outputs {
		if strings.Contains(out, canary) || strings.Contains(out, fmt.Sprintf("%x", canary)) {
			t.Errorf("output %d leaks the value: %s", i, out)
		}
	}
}

func TestRevealReturnsTheValue(t *testing.T) {
	if got := secret.New(canary).Reveal(); got != canary {
		t.Fatalf("Reveal = %q", got)
	}
	if got := secret.NewBytes([]byte("ab")).Reveal(); string(got) != "ab" {
		t.Fatalf("Reveal = %q", got)
	}
}

func TestZeroValueIsEmptyAndRedacted(t *testing.T) {
	var s secret.Secret
	if !s.IsEmpty() || s.Reveal() != "" || fmt.Sprint(s) != "[redacted]" {
		t.Fatalf("zero value: empty=%v reveal=%q print=%s", s.IsEmpty(), s.Reveal(), s)
	}
}

func TestBytesRevealIsACopy(t *testing.T) {
	src := []byte("abc")
	b := secret.NewBytes(src)
	src[0] = 'x'
	b.Reveal()[1] = 'y'
	if string(b.Reveal()) != "abc" {
		t.Fatalf("stored value changed: %q", b.Reveal())
	}
}
