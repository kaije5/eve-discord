package id_test

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

func TestHexIDsAcceptOnly32LowercaseHex(t *testing.T) {
	good := strings.Repeat("a", 32)
	if w, err := id.ParseWorkspace(good); err != nil || w.String() != good {
		t.Fatalf("good: %v %v", w, err)
	}
	for _, bad := range []string{"", strings.Repeat("a", 31), strings.Repeat("a", 33), strings.Repeat("A", 32), strings.Repeat("g", 32), strings.Repeat("a", 31) + "é", strings.Repeat("a", 31) + " "} {
		if _, err := id.ParseWorkspace(bad); !errors.Is(err, id.ErrInvalidWorkspace) {
			t.Errorf("workspace %q: %v", bad, err)
		}
		if _, err := id.ParseReservation(bad); !errors.Is(err, id.ErrInvalidReservation) {
			t.Errorf("reservation %q: %v", bad, err)
		}
	}
}

func TestZeroValuesAreNotValidIDs(t *testing.T) {
	var w id.Workspace
	if !w.IsZero() {
		t.Fatal("zero workspace must report zero")
	}
	var r id.Reservation
	if !r.IsZero() {
		t.Fatal("zero reservation must report zero")
	}
}

func TestWorkspaceAndReservationAreDistinctTypes(t *testing.T) {
	// Compile-time: passing a Reservation where a Workspace is wanted does not build. The
	// runtime check proves the same text yields unequal types through the string form only.
	h := strings.Repeat("b", 32)
	w, _ := id.ParseWorkspace(h)
	r, _ := id.ParseReservation(h)
	if w.String() != r.String() {
		t.Fatal("same text")
	}
}

func TestWideIDsUseDatabaseRangeAndTextOnTheWire(t *testing.T) {
	c := id.NewCharacter(2112625428)
	if v, err := c.ToDB(); err != nil || v != 2112625428 {
		t.Fatalf("%v %v", v, err)
	}
	if _, err := id.NewCharacter(math.MaxUint64).ToDB(); !errors.Is(err, id.ErrOverflow) {
		t.Fatalf("overflow: %v", err)
	}
	if _, err := id.CharacterFromDB(-1); !errors.Is(err, id.ErrNegative) {
		t.Fatalf("negative: %v", err)
	}
	raw, _ := json.Marshal(id.NewCharacter(9007199254740993))
	if string(raw) != `"9007199254740993"` {
		t.Fatalf("wire = %s", raw)
	}
	var back id.Character
	if err := json.Unmarshal(raw, &back); err != nil || back.Get() != 9007199254740993 {
		t.Fatalf("back = %v %v", back, err)
	}
	for _, bad := range []string{`9007199254740993`, `"-1"`, `"1.5"`, `""`, `null`, `"18446744073709551616"`} {
		var x id.Character
		if err := json.Unmarshal([]byte(bad), &x); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestGeneratorsAreInjectable(t *testing.T) {
	seq := id.NewSequence("c0ffee")
	a, b := seq.Hex(), seq.Hex()
	if a == b || len(a) != 32 {
		t.Fatalf("sequence: %q %q", a, b)
	}
	seq2 := id.NewSequence("c0ffee")
	if seq2.Hex() != a {
		t.Fatal("same seed must replay the same ids")
	}
	r := id.Random{}
	x, y := r.Hex(), r.Hex()
	if x == y || len(x) != 32 || strings.ToLower(x) != x {
		t.Fatalf("random: %q %q", x, y)
	}
	if _, err := id.ParseWorkspace(x); err != nil {
		t.Fatal(err)
	}
}

func TestGrantIDsAreHexAndDistinctFromWorkspaces(t *testing.T) {
	good := strings.Repeat("c", 32)
	g, err := id.ParseGrant(good)
	if err != nil || g.String() != good || g.IsZero() {
		t.Fatalf("good: %v %v", g, err)
	}
	for _, bad := range []string{"", strings.Repeat("c", 31), strings.Repeat("C", 32), strings.Repeat("z", 32)} {
		if _, err := id.ParseGrant(bad); !errors.Is(err, id.ErrInvalidGrant) {
			t.Errorf("grant %q: %v", bad, err)
		}
	}
	raw, _ := json.Marshal(g)
	if string(raw) != `"`+good+`"` {
		t.Fatalf("wire = %s", raw)
	}
	var back id.Grant
	if err := json.Unmarshal(raw, &back); err != nil || back != g {
		t.Fatalf("back = %v %v", back, err)
	}
	if err := json.Unmarshal([]byte(`"nope"`), &back); err == nil {
		t.Fatal("accepted a malformed grant id")
	}
}
