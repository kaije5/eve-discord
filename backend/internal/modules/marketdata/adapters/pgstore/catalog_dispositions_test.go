package pgstore_test

import (
	"context"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// The levels belong to their snapshot: removing the snapshot removes every level with it.
func TestRemovingASnapshotRemovesItsLevels(t *testing.T) {
	r := setup(t)
	sid := r.hold("contracts:ws:1", forge)
	snap := application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 1000, OrderCount: 3, WithLevels: true, Ladders: []domain.LocationLadder{ladder(60003760)}}
	if _, err := r.store.StoreSnapshot(context.Background(), sid, snap, rows(1000, 900), nil); err != nil {
		t.Fatal(err)
	}
	if r.count(`SELECT COUNT(*) FROM market_data_snapshot_levels`) == 0 {
		t.Fatal("no levels were stored")
	}
	r.exec(`DELETE FROM market_data_snapshots WHERE subscription_id = $1`, sid)
	if n := r.count(`SELECT COUNT(*) FROM market_data_snapshot_levels`); n != 0 {
		t.Fatalf("%d levels outlived their snapshot", n)
	}
}

// Matching ignores case for ASCII and for other scripts, in the typed text and in the stored name.
func TestSearchIgnoresCaseInAsciiAndUnicodeAndAnEmptyTextListsEverything(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.exec(`INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES (300, 'Ünïcode Ore', 'ünïcode ore', 1)`)

	for _, text := range []string{"TRIT", "tRiTaNiUm"} {
		hits, err := r.store.SearchItems(ctx, text, 10)
		if err != nil || len(hits) != 1 || hits[0].Name != "Tritanium" {
			t.Fatalf("%q: %v %v", text, hits, err)
		}
	}
	for _, text := range []string{"ÜNÏCODE", "ünï"} {
		hits, err := r.store.SearchItems(ctx, text, 10)
		if err != nil || len(hits) != 1 || hits[0].Name != "Ünïcode Ore" {
			t.Fatalf("%q: %v %v", text, hits, err)
		}
	}
	if hits, err := r.store.SearchRegions(ctx, "THE FORGE", 10); err != nil || len(hits) != 1 {
		t.Fatalf("regions: %v %v", hits, err)
	}
	if hits, err := r.store.SearchItems(ctx, "", 25); err != nil || len(hits) != 3 {
		t.Fatalf("an empty text lists the marketable items, got %v %v", hits, err)
	}
}

// Only the first 64 characters of the typed text count, and a very long text is simply a miss.
func TestSearchInputIsBoundedToItsFirstSixtyFourCharacters(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if hits, err := r.store.SearchItems(ctx, strings.Repeat("a", 10_000), 10); err != nil || len(hits) != 0 {
		t.Fatalf("long text: %v %v", hits, err)
	}
	if hits, err := r.store.SearchItems(ctx, "trit"+strings.Repeat("x", 10_000), 10); err != nil || len(hits) != 0 {
		t.Fatalf("padded text: %v %v", hits, err)
	}
	r.exec(`INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES (301, $1, $2, 1)`, strings.Repeat("Q", 64)+"tail", strings.Repeat("q", 64)+"tail")
	if hits, err := r.store.SearchItems(ctx, strings.Repeat("q", 64)+"not-the-tail", 10); err != nil || len(hits) != 1 {
		t.Fatalf("the text past 64 characters must be ignored: %v %v", hits, err)
	}
}

// Of equal matches the prefix ones come first, and the rest sort by bytes, not by the database's
// locale: "É" sorts after "z".
func TestEqualMatchesSortByBytesAndPrefixMatchesComeFirst(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.exec(`INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES
(400, 'Zulu Ore', 'zulu ore', 1), (401, 'Éclair Ore', 'éclair ore', 1), (402, 'Alpha Ore', 'alpha ore', 1),
(403, 'Mega Tritanium Crate', 'mega tritanium crate', 1)`)
	hits, err := r.store.SearchItems(ctx, "ore", 10)
	if err != nil || len(hits) != 3 || hits[0].Name != "Alpha Ore" || hits[1].Name != "Zulu Ore" || hits[2].Name != "Éclair Ore" {
		t.Fatalf("by bytes: %v %v", hits, err)
	}
	hits, err = r.store.SearchItems(ctx, "trit", 10)
	if err != nil || len(hits) != 2 || hits[0].Name != "Tritanium" || hits[1].Name != "Mega Tritanium Crate" {
		t.Fatalf("prefix first: %v %v", hits, err)
	}
}
