package application_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
)

type fixedClock struct{ at clock.Millis }

func (c fixedClock) Now() clock.Millis { return c.at }

type fakeCatalogSource struct {
	latest    application.ReleaseInfo
	latestErr error
	data      application.CatalogData
	fetchErr  error
	fetches   int
}

func (s *fakeCatalogSource) Latest(context.Context) (application.ReleaseInfo, error) {
	return s.latest, s.latestErr
}

func (s *fakeCatalogSource) Fetch(_ context.Context, _ application.ReleaseInfo) (application.CatalogData, error) {
	s.fetches++
	return s.data, s.fetchErr
}

type fakeCatalogStore struct {
	fingerprint string
	has         bool
	replaceErr  error
	replaced    []application.CatalogData
	at          []clock.Millis
}

func (s *fakeCatalogStore) StoredFingerprint(context.Context) (string, bool, error) {
	return s.fingerprint, s.has, nil
}

func (s *fakeCatalogStore) ReplaceCatalog(_ context.Context, d application.CatalogData, at clock.Millis) error {
	if s.replaceErr != nil {
		return s.replaceErr
	}
	s.replaced = append(s.replaced, d)
	s.at = append(s.at, at)
	s.fingerprint, s.has = d.Release.Fingerprint, true
	return nil
}

func goodCatalog(release, fingerprint string) application.CatalogData {
	group, vol, cat := uint32(1857), uint64(10_000), uint32(4)
	return application.CatalogData{
		Release: application.ReleaseInfo{ID: release, Fingerprint: fingerprint},
		Types: []application.CatalogType{
			{ID: 34, Name: "Tritanium", MarketGroup: &group, Published: true, VolumeMicroM3: &vol, Category: &cat},
			{ID: 35, Name: "Unpublished", Published: false},
		},
		Regions:  []application.CatalogRegion{{ID: 10000002, Name: "The Forge"}},
		Stations: []application.CatalogStation{{ID: 60003760, Name: "Jita IV - Moon 4", Region: 10000002}},
	}
}

func importer(src *fakeCatalogSource, st *fakeCatalogStore) *application.CatalogImporter {
	return application.NewCatalogImporter(st, src, fixedClock{t0})
}

func TestAFirstImportFetchesValidatesAndStoresTheCatalogWithTheClockTime(t *testing.T) {
	src := &fakeCatalogSource{latest: application.ReleaseInfo{ID: "R1", Fingerprint: "f1"}, data: goodCatalog("R1", "f1")}
	st := &fakeCatalogStore{}
	out, err := importer(src, st).Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The unpublished type is not stored, so it is not counted.
	if !out.Imported || out.Types != 1 || out.Regions != 1 || out.Stations != 1 || out.Release != "R1" {
		t.Fatalf("outcome %+v", out)
	}
	if len(st.replaced) != 1 || st.at[0] != t0 {
		t.Fatalf("replaced %d at %v", len(st.replaced), st.at)
	}
}

func TestTheSameFingerprintIsANoOpWithoutADownload(t *testing.T) {
	src := &fakeCatalogSource{latest: application.ReleaseInfo{ID: "R1", Fingerprint: "f1"}, data: goodCatalog("R1", "f1")}
	st := &fakeCatalogStore{fingerprint: "f1", has: true}
	out, err := importer(src, st).Import(context.Background())
	if err != nil || out.Imported {
		t.Fatalf("outcome %+v err %v", out, err)
	}
	if src.fetches != 0 || len(st.replaced) != 0 {
		t.Fatalf("fetches %d replaced %d", src.fetches, len(st.replaced))
	}
}

func TestANewFingerprintOfTheSameReleaseIdImportsAgain(t *testing.T) {
	src := &fakeCatalogSource{latest: application.ReleaseInfo{ID: "R1", Fingerprint: "f2"}, data: goodCatalog("R1", "f2")}
	st := &fakeCatalogStore{fingerprint: "f1", has: true}
	if out, err := importer(src, st).Import(context.Background()); err != nil || !out.Imported {
		t.Fatalf("outcome %+v err %v", out, err)
	}
}

func TestAnEmptyStoredFingerprintDoesNotMatchAnEmptyOne(t *testing.T) {
	// Nothing stored (a fresh database, or the migration cleared the release) always imports.
	src := &fakeCatalogSource{latest: application.ReleaseInfo{ID: "R1", Fingerprint: ""}, data: goodCatalog("R1", "")}
	st := &fakeCatalogStore{}
	if _, err := importer(src, st).Import(context.Background()); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("an empty fingerprint must be refused as a malformed release: %v", err)
	}
}

func TestUpstreamAndStoreFailuresKeepTheirCategoryAndStoreNothing(t *testing.T) {
	boom := fault.New(fault.TransientInfra, "down")
	src := &fakeCatalogSource{latestErr: boom}
	st := &fakeCatalogStore{fingerprint: "f0", has: true}
	if _, err := importer(src, st).Import(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("latest: %v", err)
	}
	src = &fakeCatalogSource{latest: application.ReleaseInfo{ID: "R1", Fingerprint: "f1"}, fetchErr: boom}
	if _, err := importer(src, st).Import(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("fetch: %v", err)
	}
	src = &fakeCatalogSource{latest: application.ReleaseInfo{ID: "R1", Fingerprint: "f1"}, data: goodCatalog("R1", "f1")}
	st.replaceErr = boom
	if _, err := importer(src, st).Import(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("replace: %v", err)
	}
	if len(st.replaced) != 0 || st.fingerprint != "f0" {
		t.Fatalf("a failed import left %d replacements, fingerprint %q", len(st.replaced), st.fingerprint)
	}
}

// Every invalid catalog is refused before the store is asked to replace anything: the good catalog
// stays, and the refusal is an upstream protocol fault (the export is wrong; asking again later
// may find it fixed).
func TestAnInvalidCatalogIsRefusedWhole(t *testing.T) {
	big := uint64(1) << 63
	cases := map[string]func(d *application.CatalogData){
		"no published type":                        func(d *application.CatalogData) { d.Types = d.Types[1:] },
		"no type at all":                           func(d *application.CatalogData) { d.Types = nil },
		"no region":                                func(d *application.CatalogData) { d.Regions = nil },
		"duplicate type":                           func(d *application.CatalogData) { d.Types = append(d.Types, d.Types[0]) },
		"duplicate region":                         func(d *application.CatalogData) { d.Regions = append(d.Regions, d.Regions[0]) },
		"duplicate station":                        func(d *application.CatalogData) { d.Stations = append(d.Stations, d.Stations[0]) },
		"station id past int64":                    func(d *application.CatalogData) { d.Stations[0].ID = big },
		"blank type name":                          func(d *application.CatalogData) { d.Types[0].Name = "  " },
		"NUL in a type name":                       func(d *application.CatalogData) { d.Types[0].Name = "a\x00b" },
		"blank region name":                        func(d *application.CatalogData) { d.Regions[0].Name = "" },
		"blank station name":                       func(d *application.CatalogData) { d.Stations[0].Name = "" },
		"volume past int64":                        func(d *application.CatalogData) { d.Types[0].VolumeMicroM3 = &big },
		"no release id":                            func(d *application.CatalogData) { d.Release.ID = "" },
		"downloaded release without a fingerprint": func(d *application.CatalogData) { d.Release.Fingerprint = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			data := goodCatalog("R1", "f1")
			mutate(&data)
			src := &fakeCatalogSource{latest: application.ReleaseInfo{ID: "R1", Fingerprint: "f1"}, data: data}
			st := &fakeCatalogStore{fingerprint: "f0", has: true}
			_, err := importer(src, st).Import(context.Background())
			if fault.CategoryOf(err) != fault.UpstreamProtocol {
				t.Fatalf("err %v", err)
			}
			if len(st.replaced) != 0 {
				t.Fatal("an invalid catalog reached the store")
			}
		})
	}
}
