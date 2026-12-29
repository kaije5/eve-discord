package market_test

import (
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
)

func TestAScopeNamesItsKindAndLocationForStorage(t *testing.T) {
	for _, tc := range []struct {
		scope market.Scope
		kind  string
		loc   uint64
		has   bool
	}{
		{market.Region(), "region", 0, false},
		{market.NPCStations(), "npc-stations", 0, false},
		{market.Location(60003760), "location", 60003760, true},
	} {
		loc, has := tc.scope.LocationID()
		if tc.scope.Kind() != tc.kind || loc != tc.loc || has != tc.has {
			t.Fatalf("%v: kind %q location %d %v", tc.scope, tc.scope.Kind(), loc, has)
		}
	}
	if _, has := (market.Scope{}).LocationID(); has {
		t.Fatal("the zero scope has a location")
	}
	if (market.Scope{}).Kind() != "" {
		t.Fatal("the zero scope has a kind")
	}
}
