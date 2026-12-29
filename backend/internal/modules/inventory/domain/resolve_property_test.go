package domain_test

import (
	"testing"

	"pgregory.net/rapid"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
)

const jita = 60_003_760

// rows draws a small asset list whose parents are other assets (so cycles and orphans occur) or a
// station.
func rows(t *rapid.T) []domain.AssetRow {
	n := rapid.IntRange(1, 12).Draw(t, "rows")
	out := make([]domain.AssetRow, n)
	for i := range out {
		loc := rapid.Uint64Range(0, 14).Draw(t, "parent")
		r := domain.AssetRow{ItemID: uint64(i + 1), TypeID: id.Type(34 + rapid.Uint32Range(0, 2).Draw(t, "type")),
			Quantity: rapid.Uint64Range(1, 999).Draw(t, "qty"), Flag: rapid.SampledFrom([]string{"Hangar", "Cargo", "HiSlot0", "Unlocked", "Weird"}).Draw(t, "flag"),
			Singleton: rapid.Bool().Draw(t, "singleton")}
		if loc == 0 {
			r.LocationID, r.LocationKind = jita, domain.LocationStation
		} else {
			r.LocationID, r.LocationKind = loc, domain.LocationItem
		}
		out[i] = r
	}
	return out
}

func TestResolutionTerminatesAndConservesQuantity(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		in := rows(t)
		resolved, _ := domain.Resolve(in, nil)
		if len(resolved) != len(in) {
			t.Fatalf("%d resolved of %d", len(resolved), len(in))
		}
		var input, output uint64
		for _, r := range in {
			input += r.Quantity
		}
		for _, g := range domain.Group(resolved) {
			output += g.Total()
		}
		if input != output {
			t.Fatalf("quantity changed: %d in, %d out", input, output)
		}
	})
}

func TestOnlyAHangarLastHopIsTrustedUnderAMissingParent(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		in := rows(t)
		ids := map[uint64]domain.AssetRow{}
		for _, r := range in {
			ids[r.ItemID] = r
		}
		resolved, _ := domain.Resolve(in, nil)
		for i, res := range resolved {
			row := in[i]
			if res.RootKind == domain.RootOther && res.RootLocationID != jita && res.Category != domain.Unresolved {
				// Rooted at an id outside the snapshot: the chain must end in a Hangar item.
				if _, inside := ids[res.RootLocationID]; inside {
					t.Fatalf("item %d is rooted at %d, which is in the snapshot", row.ItemID, res.RootLocationID)
				}
				cur := row
				for hops := 0; hops <= domain.MaxDepth; hops++ {
					next, ok := ids[cur.LocationID]
					if !ok {
						break
					}
					cur = next
				}
				if cur.LocationID != res.RootLocationID || cur.Flag != "Hangar" {
					t.Fatalf("item %d: root %d but the last hop is %d with flag %q", row.ItemID, res.RootLocationID, cur.LocationID, cur.Flag)
				}
			}
			if res.Category == domain.Eligible || res.Category == domain.Assembled {
				if _, inside := ids[row.LocationID]; !inside && row.LocationKind == domain.LocationItem && row.Flag != "Hangar" {
					t.Fatalf("item %d under a missing parent counted as %s with flag %q", row.ItemID, res.Category, row.Flag)
				}
			}
		}
	})
}
