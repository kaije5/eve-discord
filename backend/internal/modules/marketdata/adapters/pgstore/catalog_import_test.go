package pgstore_test

import (
	"context"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
)

func u32(v uint32) *uint32 { return &v }
func u64(v uint64) *uint64 { return &v }

func catalogA() application.CatalogData {
	return application.CatalogData{
		Release: application.ReleaseInfo{ID: "R1", Fingerprint: "fa"},
		Types: []application.CatalogType{
			{ID: 34, Name: "Tritanium", MarketGroup: u32(1857), Published: true, VolumeMicroM3: u64(10_000), Category: u32(4)},
			{ID: 25, Name: "Frigate Ünit", Published: true},
			{ID: 99, Name: "Hidden", MarketGroup: u32(5), Published: false},
		},
		Regions:  []application.CatalogRegion{{ID: 10000002, Name: "The Forge"}},
		Stations: []application.CatalogStation{{ID: 60003760, Name: "Jita IV - Moon 4", Region: 10000002}},
	}
}

func catalogB() application.CatalogData {
	return application.CatalogData{
		Release: application.ReleaseInfo{ID: "R2", Fingerprint: "fb"},
		Types: []application.CatalogType{
			{ID: 34, Name: "Tritanium", MarketGroup: u32(1857), Published: true},
			{ID: 35, Name: "Pyerite", MarketGroup: u32(1857), Published: true},
			{ID: 36, Name: "Mexallon", MarketGroup: u32(1857), Published: true},
		},
		Regions: []application.CatalogRegion{{ID: 10000002, Name: "The Forge"}, {ID: 10000043, Name: "Domain"}},
	}
}

func TestNothingStoredMeansNoFingerprintAndAStoredCatalogReportsItsOwn(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if _, ok, err := r.store.StoredFingerprint(ctx); err != nil || ok {
		t.Fatalf("fresh database: ok=%v err=%v", ok, err)
	}
	if err := r.store.ReplaceCatalog(ctx, catalogA(), t0); err != nil {
		t.Fatal(err)
	}
	if fp, ok, err := r.store.StoredFingerprint(ctx); err != nil || !ok || fp != "fa" {
		t.Fatalf("fingerprint %q ok=%v err=%v", fp, ok, err)
	}
}

func TestReplaceCatalogStoresPublishedTypesWithTheReferencesColumnsAndTheReleaseRecord(t *testing.T) {
	r := setup(t)
	if err := r.store.ReplaceCatalog(context.Background(), catalogA(), t0); err != nil {
		t.Fatal(err)
	}
	type row struct {
		id, marketable          int64
		name, lower             string
		group, volume, category *int64
	}
	rows, err := r.conn.Query(context.Background(),
		`SELECT type_id, marketable, name, name_lower, market_group_id, volume_micro_m3, category_id FROM market_data_types ORDER BY type_id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.id, &x.marketable, &x.name, &x.lower, &x.group, &x.volume, &x.category); err != nil {
			t.Fatal(err)
		}
		got = append(got, x)
	}
	rows.Close()
	if len(got) != 2 || got[0].id != 25 || got[0].marketable != 0 || got[0].lower != "frigate ünit" ||
		got[0].group != nil || got[0].volume != nil || got[0].category != nil {
		t.Fatalf("types %+v", got)
	}
	if got[1].id != 34 || got[1].marketable != 1 || *got[1].group != 1857 || *got[1].volume != 10_000 || *got[1].category != 4 {
		t.Fatalf("tritanium %+v", got[1])
	}
	if n := r.count(`SELECT count(*) FROM market_data_regions WHERE region_id = 10000002 AND name_lower = 'the forge'`); n != 1 {
		t.Fatalf("regions %d", n)
	}
	if n := r.count(`SELECT count(*) FROM market_data_stations WHERE station_id = 60003760 AND region_id = 10000002 AND name_lower = 'jita iv - moon 4'`); n != 1 {
		t.Fatalf("stations %d", n)
	}
	var id, imported int64
	var release, fp string
	if err := r.conn.QueryRow(context.Background(), `SELECT id, release_id, fingerprint, imported_at FROM market_data_sde_release`).Scan(&id, &release, &fp, &imported); err != nil {
		t.Fatal(err)
	}
	if id != 1 || release != "R1" || fp != "fa" || imported != int64(t0) {
		t.Fatalf("release %d %q %q %d", id, release, fp, imported)
	}
}

func TestAReplaceDropsWhatTheNewReleaseLacksAndKeepsTheOneReleaseRow(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if err := r.store.ReplaceCatalog(ctx, catalogA(), t0); err != nil {
		t.Fatal(err)
	}
	if err := r.store.ReplaceCatalog(ctx, catalogB(), t0+1); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT count(*) FROM market_data_types`); n != 3 {
		t.Fatalf("types %d", n)
	}
	if n := r.count(`SELECT count(*) FROM market_data_stations`); n != 0 {
		t.Fatalf("stations %d", n)
	}
	if n := r.count(`SELECT count(*) FROM market_data_sde_release WHERE release_id = 'R2' AND imported_at = $1`, int64(t0+1)); n != 1 {
		t.Fatalf("release rows: %d", n)
	}
	if n := r.count(`SELECT count(*) FROM market_data_sde_release`); n != 1 {
		t.Fatalf("release rows total %d", n)
	}
}

// The failure is injected by a name PostgreSQL cannot store (a NUL byte), which fails after the old
// rows were deleted inside the transaction: the old catalog, its release record and its
// fingerprint must all still be there.
func TestAFailedReplaceKeepsTheOldCatalogAndItsFingerprint(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if err := r.store.ReplaceCatalog(ctx, catalogA(), t0); err != nil {
		t.Fatal(err)
	}
	bad := catalogB()
	bad.Stations = []application.CatalogStation{{ID: 1, Name: "bad\x00name", Region: 10000002}}
	if err := r.store.ReplaceCatalog(ctx, bad, t0+1); err == nil {
		t.Fatal("the bad catalog was stored")
	}
	if n := r.count(`SELECT count(*) FROM market_data_types`); n != 2 {
		t.Fatalf("types after the failure: %d", n)
	}
	if n := r.count(`SELECT count(*) FROM market_data_regions`); n != 1 {
		t.Fatalf("regions after the failure: %d", n)
	}
	if n := r.count(`SELECT count(*) FROM market_data_stations WHERE station_id = 60003760`); n != 1 {
		t.Fatalf("stations after the failure: %d", n)
	}
	if fp, ok, err := r.store.StoredFingerprint(ctx); err != nil || !ok || fp != "fa" {
		t.Fatalf("fingerprint %q %v %v", fp, ok, err)
	}
}

// Readers never see a mixture: one statement counts the types and the regions together while two
// catalogs of different sizes replace each other.
func TestReadersSeeTheOldCatalogOrTheNewOneNeverAMixture(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	if err := r.store.ReplaceCatalog(ctx, catalogA(), t0); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			d := catalogA()
			if i%2 == 0 {
				d = catalogB()
			}
			if err := r.store.ReplaceCatalog(ctx, d, t0+1); err != nil {
				t.Error(err)
				break
			}
		}
		close(stop)
	}()
	reader := r.conn
	for done := false; !done; {
		select {
		case <-stop:
			done = true
		default:
		}
		var types, regions int
		if err := reader.QueryRow(ctx, `SELECT (SELECT count(*) FROM market_data_types), (SELECT count(*) FROM market_data_regions)`).Scan(&types, &regions); err != nil {
			t.Fatal(err)
		}
		if !(types == 2 && regions == 1) && !(types == 3 && regions == 2) {
			t.Fatalf("a mixture: %d types, %d regions", types, regions)
		}
	}
	wg.Wait()
}
