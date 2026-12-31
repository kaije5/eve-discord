package pgstore_test

import (
	"context"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
)

// The inventory module reads item volumes, station names and SDE categories through the market data
// catalog, never from the tables directly (modules do not read each other's tables).

func TestCatalogAnswersVolumesStationNamesAndCategories(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.exec(`UPDATE market_data_types SET volume_micro_m3 = 1000000, category_id = 4 WHERE type_id = 34`)
	r.exec(`UPDATE market_data_types SET category_id = 6 WHERE type_id = 35`)

	if v, known, err := r.store.Volume(ctx, 34); err != nil || !known || v != 1_000_000 {
		t.Fatalf("volume = %d %v %v", v, known, err)
	}
	if _, known, err := r.store.Volume(ctx, 35); err != nil || known {
		t.Fatalf("a type with no stored volume must stay unknown, got known=%v err=%v", known, err)
	}
	if _, known, err := r.store.Volume(ctx, 987654); err != nil || known {
		t.Fatalf("an unknown type must stay unknown, got known=%v err=%v", known, err)
	}

	if n, ok, err := r.store.StationName(ctx, 60003760); err != nil || !ok || n != "Jita IV - Moon 4" {
		t.Fatalf("station name = %q %v %v", n, ok, err)
	}
	if _, ok, err := r.store.StationName(ctx, 1_000_000_000_001); err != nil || ok {
		t.Fatalf("a structure id has no catalog name, got ok=%v err=%v", ok, err)
	}
	if _, ok, err := r.store.StationName(ctx, 1<<63); err != nil || ok {
		t.Fatalf("an id above int64 must miss cleanly, got ok=%v err=%v", ok, err)
	}

	got, err := r.store.Categories(ctx, []id.Type{34, 35, 99, 424242})
	if err != nil {
		t.Fatal(err)
	}
	// 99 has no category and 424242 is not in the catalog: both are absent, never guessed.
	if len(got) != 2 || got[34] != 4 || got[35] != 6 {
		t.Fatalf("categories = %v", got)
	}
	if got, err := r.store.Categories(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no types = %v %v", got, err)
	}
}

// The Discord autocompletes search the catalog by name: prefix matches first, wildcards typed by the
// user match literally, and a result is never longer than Discord accepts.

func TestCatalogSearchFindsMarketableItemsRegionsAndStations(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.exec(`INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES (36, 'Mexallon', 'mexallon', 1), (37, 'Isogen', 'isogen', 1), (38, 'Trit_100%', 'trit_100%', 1)`)

	items, err := r.store.SearchItems(ctx, "TRI", 25)
	if err != nil || len(items) != 2 || items[0].Name != "Trit_100%" || items[1].Name != "Tritanium" || items[1].ID != 34 {
		t.Fatalf("items = %v %v", items, err)
	}
	// A prefix match sorts before a match inside the name.
	if items, err = r.store.SearchItems(ctx, "ex", 25); err != nil || len(items) != 1 || items[0].Name != "Mexallon" {
		t.Fatalf("contains = %v %v", items, err)
	}
	if items, err = r.store.SearchItems(ctx, "Not Tradable", 25); err != nil || len(items) != 0 {
		t.Fatalf("an item that is not on the market must not be offered: %v %v", items, err)
	}
	// % and _ are plain characters, not wildcards.
	if items, err = r.store.SearchItems(ctx, "t_i", 25); err != nil || len(items) != 0 {
		t.Fatalf("underscore must not match any character: %v %v", items, err)
	}
	if items, err = r.store.SearchItems(ctx, "100%", 25); err != nil || len(items) != 1 || items[0].ID != 38 {
		t.Fatalf("a literal percent must match itself: %v %v", items, err)
	}
	if items, err = r.store.SearchItems(ctx, "", 1); err != nil || len(items) != 1 {
		t.Fatalf("limit must hold: %v %v", items, err)
	}
	if items, err = r.store.SearchItems(ctx, "", 500); err != nil || len(items) > 25 {
		t.Fatalf("limit must be clamped to 25: %d %v", len(items), err)
	}

	regions, err := r.store.SearchRegions(ctx, "forge", 25)
	if err != nil || len(regions) != 1 || regions[0].ID != 10000002 || regions[0].Name != "The Forge" {
		t.Fatalf("regions = %v %v", regions, err)
	}
	stations, err := r.store.SearchStations(ctx, "jita", 25)
	if err != nil || len(stations) != 1 || stations[0].ID != 60003760 {
		t.Fatalf("stations = %v %v", stations, err)
	}
}

// The build planner shows names for ids. Each batch read answers only what the catalog holds: an id
// it does not know is absent from the answer, never guessed and never an error. Any published type
// has a name, marketable or not (a blueprint, a part).

func TestCatalogNamesAnswerKnownIdsAndLeaveOutUnknownOnes(t *testing.T) {
	r := setup(t)
	ctx := context.Background()

	types, err := r.store.TypeNames(ctx, []id.Type{34, 99, 424242})
	if err != nil || len(types) != 2 || types[34] != "Tritanium" || types[99] != "Not Tradable" {
		t.Fatalf("type names = %v %v", types, err)
	}
	stations, err := r.store.StationNames(ctx, []uint64{60003760, 1_000_000_000_001, 1 << 63})
	if err != nil || len(stations) != 1 || stations[60003760] != "Jita IV - Moon 4" {
		t.Fatalf("station names = %v %v", stations, err)
	}
	regions, err := r.store.RegionNames(ctx, []id.Region{10000002, 1})
	if err != nil || len(regions) != 1 || regions[10000002] != "The Forge" {
		t.Fatalf("region names = %v %v", regions, err)
	}
	if got, err := r.store.TypeNames(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no ids = %v %v", got, err)
	}
	if got, err := r.store.StationNames(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no ids = %v %v", got, err)
	}
	if got, err := r.store.RegionNames(ctx, nil); err != nil || len(got) != 0 {
		t.Fatalf("no ids = %v %v", got, err)
	}
}
