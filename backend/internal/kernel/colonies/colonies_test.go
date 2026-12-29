package colonies_test

import (
	"sort"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// Unknown is not zero: it has no amount, and it differs from an assumed zero.
func TestUnknownQuantityHasNoAmount(t *testing.T) {
	u := colonies.Unknown()
	if u.Amount != nil || u.Basis != colonies.Unknown().Basis || u.Basis != colonies.BasisUnknown {
		t.Fatalf("unknown: %+v", u)
	}
	if u == colonies.Assumed(0) {
		t.Fatal("unknown must differ from an assumed zero")
	}
}

func TestConstructorsCarryTheirBasis(t *testing.T) {
	if q := colonies.Observed(5); q.Basis != colonies.BasisObserved || q.Amount == nil || *q.Amount != 5 {
		t.Fatalf("%+v", q)
	}
	if q := colonies.Assumed(5); q.Basis != colonies.BasisAssumed || q.Amount == nil || *q.Amount != 5 {
		t.Fatalf("%+v", q)
	}
}

func TestBasisNamesAreTheWireTokens(t *testing.T) {
	want := map[colonies.Basis]string{colonies.BasisObserved: "observed", colonies.BasisAssumed: "assumed", colonies.BasisUnknown: "unknown"}
	for b, s := range want {
		if b.String() != s {
			t.Fatalf("%d: %q", b, b.String())
		}
	}
}

// Flags are a set shown in a fixed order: by kind, then by type for a missing input.
func TestFlagsSortByKindThenType(t *testing.T) {
	flags := []colonies.Flag{
		{Kind: colonies.ExtractorExpired}, {Kind: colonies.StaleLayout}, colonies.MissingInput(id.Type(9)),
		{Kind: colonies.UnroutedExtractor}, colonies.MissingInput(id.Type(3)), {Kind: colonies.StorageUncertain},
	}
	sort.Slice(flags, func(i, j int) bool { return flags[i].Less(flags[j]) })
	want := []string{"unrouted_extractor", "missing_input", "missing_input", "storage_uncertain", "stale_layout", "extractor_expired"}
	for i, f := range flags {
		if f.Kind.String() != want[i] {
			t.Fatalf("%d: %s, want %s", i, f.Kind, want[i])
		}
	}
	if flags[1].Type != 3 || flags[2].Type != 9 {
		t.Fatalf("missing inputs not sorted by type: %+v", flags[1:3])
	}
}

func TestErrorTextIsSafeToShow(t *testing.T) {
	for _, e := range []error{colonies.ErrNotFound, colonies.ErrInvalid, colonies.ErrWrongState, colonies.ErrConflict, colonies.ErrDisabled, colonies.ErrUnavailable} {
		if e.Error() == "" {
			t.Fatal("empty error text")
		}
	}
}
