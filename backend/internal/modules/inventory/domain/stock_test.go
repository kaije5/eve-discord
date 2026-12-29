package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

func invalid(err error) bool {
	var inv *domain.InvalidError
	return errors.As(err, &inv)
}

func TestQuantityBounds(t *testing.T) {
	for _, q := range []uint64{0, domain.MaxQuantity + 1} {
		if !invalid(domain.CheckQuantity(q)) {
			t.Errorf("%d must be refused", q)
		}
	}
	for _, q := range []uint64{1, domain.MaxQuantity} {
		if err := domain.CheckQuantity(q); err != nil {
			t.Errorf("%d: %v", q, err)
		}
	}
}

func TestFloorAllowsZeroToClear(t *testing.T) {
	if err := domain.CheckFloor(0); err != nil {
		t.Fatal(err)
	}
	if !invalid(domain.CheckFloor(domain.MaxQuantity + 1)) {
		t.Fatal("a floor above the limit must be refused")
	}
}

func TestAliasRules(t *testing.T) {
	for _, bad := range []string{"", "   ", strings.Repeat("x", 81), "tab\there", "line\nbreak", "bell\a"} {
		if _, err := domain.CleanAlias(bad); !invalid(err) {
			t.Errorf("%q must be refused, got %v", bad, err)
		}
	}
	got, err := domain.CleanAlias("  Home keepstar ")
	if err != nil || got != "Home keepstar" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := domain.CleanAlias(strings.Repeat("é", 80)); err != nil {
		t.Fatalf("80 characters (not bytes) are allowed: %v", err)
	}
}

func TestLocationAndAuthor(t *testing.T) {
	if !invalid(domain.CheckLocation(0)) || domain.CheckLocation(60003760) != nil {
		t.Fatal("location 0 is refused, a station is not")
	}
	for _, bad := range []string{"", strings.Repeat("a", 33), "a\nb"} {
		if !invalid(domain.CheckAuthor(bad)) {
			t.Errorf("author %q must be refused", bad)
		}
	}
	if domain.CheckAuthor("web") != nil {
		t.Fatal("web is a valid author")
	}
}

func TestStockIDsAreThirtyTwoLowercaseHexCharacters(t *testing.T) {
	ok := strings.Repeat("a1", 16)
	for s, want := range map[string]bool{ok: true, strings.ToUpper(ok): false, ok[:31]: false, ok + "0": false, strings.Repeat("g", 32): false, "": false} {
		if got := domain.WellFormedStockID(s); got != want {
			t.Errorf("%q: %v", s, got)
		}
	}
}
