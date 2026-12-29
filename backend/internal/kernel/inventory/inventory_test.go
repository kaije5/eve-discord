package inventory_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
)

func TestStockGroupsOrderCharactersByIdBeforeManualThenPlaceThenType(t *testing.T) {
	a := inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(5)), LocationID: 9, TypeID: 9}
	b := inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(6)), LocationID: 1, TypeID: 1}
	manual := inventory.GroupKey{Source: inventory.ManualSource(), LocationID: 1, TypeID: 1}
	if a.Compare(b) >= 0 || b.Compare(manual) >= 0 || manual.Compare(a) <= 0 {
		t.Fatal("characters by id come before manual stock")
	}
	sameSourceLater := inventory.GroupKey{Source: a.Source, LocationID: 9, TypeID: 10}
	earlierPlace := inventory.GroupKey{Source: a.Source, LocationID: 8, TypeID: 100}
	if a.Compare(sameSourceLater) >= 0 || earlierPlace.Compare(a) >= 0 || a.Compare(a) != 0 {
		t.Fatal("within a source the place orders before the type")
	}
}

func TestReservationIdsAreThirtyTwoLowercaseHexCharactersOnly(t *testing.T) {
	good := strings.Repeat("a1", 16)
	if _, err := id.ParseReservation(good); err != nil {
		t.Fatalf("%v", err)
	}
	for name, bad := range map[string]string{
		"empty":     "",
		"short":     good[:31],
		"long":      good + "0",
		"uppercase": strings.ToUpper(good),
		"not hex":   strings.Repeat("g", 32),
		"padded":    " " + good[:31],
		"dashes":    "0123456789abcdef-123456789abcdef",
	} {
		if _, err := id.ParseReservation(bad); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestReservationErrorTextsAreSafeToShow(t *testing.T) {
	if got := (&inventory.InsufficientError{Available: 4}).Error(); !strings.Contains(got, "4") {
		t.Fatalf("the shortfall must be named: %q", got)
	}
	for _, err := range []error{inventory.ErrDisabled, inventory.ErrInvalid, inventory.ErrNotFound, inventory.ErrWrongState, inventory.ErrConflict, inventory.ErrUnavailable} {
		msg := err.Error()
		if msg == "" || strings.ContainsAny(msg, "$\n") || strings.Contains(strings.ToLower(msg), "sql") || strings.Contains(strings.ToLower(msg), "postgres") {
			t.Errorf("unsafe or empty text: %q", msg)
		}
	}
	var ins *inventory.InsufficientError
	if errors.As(inventory.ErrUnavailable, &ins) {
		t.Fatal("a plain error is not an InsufficientError")
	}
}
