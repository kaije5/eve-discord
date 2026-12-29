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
