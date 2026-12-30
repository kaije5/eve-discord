package sde_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/sde"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/sdeexport"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

// tables are the seven tables of the catalog, the names the reference reads.
var tables = []string{"types", "groups", "mapRegions", "mapSolarSystems", "npcStations", "npcCorporations", "stationOperations"}

// fixture reads a table of the reference's own fixtures (crates/platform-eve/tests/fixtures/sde):
// the Rust reader and this one parse the same bytes.
func fixture(t *testing.T, table string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(cases.Root(t), "..", "crates", "platform-eve", "tests", "fixtures", "sde", table+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func gz(t *testing.T, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// host is a controlled SDE host; no test reaches the real one.
type host struct {
	srv     *httptest.Server
	body    map[string][]byte // gzip bodies by table, replaced per test
	version map[string]string
	drop    map[string]bool // tables the index leaves out
	foreign string          // when set, the index sends every table to this origin
	release string
	indexes atomic.Int32
	reads   map[string]*atomic.Int32
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{body: map[string][]byte{}, version: map[string]string{}, drop: map[string]bool{}, release: "R1", reads: map[string]*atomic.Int32{}}
	for _, name := range tables {
		h.body[name] = gz(t, fixture(t, name))
		h.version[name] = "v-" + name
		h.reads[name] = new(atomic.Int32)
	}
	mux := http.NewServeMux()
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	// The real host redirects latest/ to the index of the release; the client must follow.
	mux.HandleFunc("/tranquility/latest/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/tranquility/"+h.release+"/index", http.StatusFound)
	})
	mux.HandleFunc("/tranquility/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/tranquility/")
		if strings.HasSuffix(path, "/index") {
			h.indexes.Add(1)
			base := h.srv.URL
			if h.foreign != "" {
				base = h.foreign
			}
			tbl := map[string]any{}
			for _, name := range tables {
				if !h.drop[name] {
					tbl[name] = map[string]any{"version": h.version[name], "jsonl": map[string]string{"url": base + "/tranquility/" + h.release + "/" + name + ".jsonl"}}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"release": h.release, "buildNumber": 1, "tables": tbl})
			return
		}
		name := strings.TrimSuffix(path[strings.LastIndex(path, "/")+1:], ".jsonl")
		body, ok := h.body[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h.reads[name].Add(1)
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(body)
	})
	return h
}

func (h *host) source(t *testing.T, max int64) *sde.Source {
	t.Helper()
	s, err := sde.New(sdeexport.Config{BaseURL: h.srv.URL, Timeout: 5 * time.Second, MaxBytes: max, UserAgent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (h *host) fetch(t *testing.T) application.CatalogData {
	t.Helper()
	s := h.source(t, 1<<20)
	rel, err := s.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Fetch(context.Background(), rel)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func typeOf(t *testing.T, d application.CatalogData, tid id.Type) application.CatalogType {
	t.Helper()
	for _, x := range d.Types {
		if x.ID == tid {
			return x
		}
	}
	t.Fatalf("type %d not in the catalog", tid)
	return application.CatalogType{}
}

func TestLatestReadsTheRedirectTargetAndFingerprintsTheTableVersionsInTheReferencesFormat(t *testing.T) {
	h := newHost(t)
	rel, err := h.source(t, 1<<20).Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// BTreeMap order of the reference: bytewise by table name. A catalog the Rust backend stored
	// must match this string, or the switch would download a release that is already there.
	want := "groups=v-groups;mapRegions=v-mapRegions;mapSolarSystems=v-mapSolarSystems;npcCorporations=v-npcCorporations;npcStations=v-npcStations;stationOperations=v-stationOperations;types=v-types"
	if rel.ID != "R1" || rel.Fingerprint != want {
		t.Fatalf("release %+v", rel)
	}
	for name, n := range h.reads {
		if n.Load() != 0 {
			t.Fatalf("table %s was downloaded to read the version", name)
		}
	}
}

func TestFetchBuildsTypesRegionsAndStationsFromTheReferencesFixtures(t *testing.T) {
	d := newHost(t).fetch(t)
	if len(d.Types) != 4 || len(d.Regions) != 2 || len(d.Stations) != 2 {
		t.Fatalf("%d types %d regions %d stations", len(d.Types), len(d.Regions), len(d.Stations))
	}
	trit := typeOf(t, d, 34)
	if trit.Name != "Tritanium" || trit.MarketGroup == nil || *trit.MarketGroup != 1857 || !trit.Published {
		t.Fatalf("tritanium %+v", trit)
	}
	if typeOf(t, d, 0).Published {
		t.Fatal("the #System type is unpublished")
	}
	var jita *application.CatalogStation
	for i := range d.Stations {
		if d.Stations[i].ID == 60003760 {
			jita = &d.Stations[i]
		}
	}
	if jita == nil || jita.Name != "Jita - Caldari Navy Assembly Plant" || jita.Region != 10000002 {
		t.Fatalf("jita %+v", jita)
	}
	if d.Release.ID != "R1" || !strings.HasSuffix(d.Release.Fingerprint, ";types=v-types") {
		t.Fatalf("release %+v", d.Release)
	}
}

func TestATypeCarriesTheCategoryOfItsGroupAndUnknownStaysNil(t *testing.T) {
	h := newHost(t)
	h.body["types"] = gz(t, []byte(strings.Join([]string{
		`{"typeID":34,"groupID":18,"name":{"en":"Tritanium"},"published":true}`,
		`{"typeID":25,"groupID":14,"name":{"en":"Corpse"},"published":true}`,
		`{"typeID":99,"groupID":9999,"name":{"en":"Orphan"},"published":true}`,
		`{"typeID":98,"name":{"en":"No group"},"published":true}`, ""}, "\n")))
	d := h.fetch(t)
	cat := func(i id.Type) *uint32 { return typeOf(t, d, i).Category }
	if c := cat(34); c == nil || *c != 4 {
		t.Fatalf("34: %v", c)
	}
	if c := cat(25); c == nil || *c != 2 {
		t.Fatalf("25: %v", c)
	}
	if cat(99) != nil || cat(98) != nil {
		t.Fatal("a group outside the export, or none, must stay unknown")
	}
}

func TestVolumeIsWholeMicroCubicMetresAndUnusableValuesAreNil(t *testing.T) {
	h := newHost(t)
	h.body["types"] = gz(t, []byte(strings.Join([]string{
		`{"typeID":1,"name":{"en":"a"},"published":true,"volume":0.01}`,
		`{"typeID":2,"name":{"en":"b"},"published":true,"volume":0.0025}`,
		`{"typeID":3,"name":{"en":"c"},"published":true,"volume":0}`,
		`{"typeID":4,"name":{"en":"d"},"published":true,"volume":-1}`,
		`{"typeID":5,"name":{"en":"e"},"published":true,"volume":1e30}`,
		`{"typeID":6,"name":{"en":"f"},"published":true}`,
		`{"typeID":7,"name":{"en":"g"},"published":true,"volume":1000000000}`, ""}, "\n")))
	d := h.fetch(t)
	want := map[id.Type]*uint64{1: u64(10_000), 2: u64(2_500), 3: u64(0), 4: nil, 5: nil, 6: nil, 7: u64(1_000_000_000_000_000)}
	for tid, w := range want {
		got := typeOf(t, d, tid).VolumeMicroM3
		if (got == nil) != (w == nil) || (got != nil && *got != *w) {
			t.Errorf("type %d: got %v want %v", tid, got, w)
		}
	}
}

func u64(v uint64) *uint64 { return &v }

func TestRowsWithoutAnEnglishNameAreLeftOutAndStationsNeedASystemAndACorporation(t *testing.T) {
	h := newHost(t)
	h.body["types"] = gz(t, []byte(`{"typeID":1,"name":{"de":"x"},"published":true}`+"\n"+`{"typeID":2,"name":{"en":"  "},"published":true}`+"\n"+`{"typeID":3,"name":{"en":" Kept "},"published":true}`+"\n"))
	h.body["npcStations"] = gz(t, []byte(strings.Join([]string{
		`{"stationID":1,"ownerID":1000035,"operationID":14,"solarSystemID":30000142,"useOperationName":false}`,
		`{"stationID":2,"ownerID":1000035,"operationID":14,"solarSystemID":777,"useOperationName":true}`,
		`{"stationID":3,"ownerID":555,"operationID":14,"solarSystemID":30000142,"useOperationName":true}`,
		`{"stationID":4,"ownerID":1000035,"operationID":999,"solarSystemID":30000142,"useOperationName":true}`, ""}, "\n")))
	d := h.fetch(t)
	if len(d.Types) != 1 || d.Types[0].Name != "Kept" {
		t.Fatalf("types %+v", d.Types)
	}
	names := map[uint64]string{}
	for _, s := range d.Stations {
		names[s.ID] = s.Name
	}
	// 2: no such system, 3: no such corporation. 1 skips the operation name by flag, 4 has none to use.
	if len(names) != 2 || names[1] != "Jita - Caldari Navy" || names[4] != "Jita - Caldari Navy" {
		t.Fatalf("stations %v", names)
	}
}

func TestFetchWithoutALatestFirstReadsTheIndexItself(t *testing.T) {
	h := newHost(t)
	s := h.source(t, 1<<20)
	d, err := s.Fetch(context.Background(), application.ReleaseInfo{ID: "R1", Fingerprint: "stale"})
	if err != nil {
		t.Fatal(err)
	}
	// What was downloaded carries the identity it was downloaded under, not the one asked for.
	if d.Release.ID != "R1" || d.Release.Fingerprint == "stale" || h.indexes.Load() != 1 {
		t.Fatalf("release %+v indexes %d", d.Release, h.indexes.Load())
	}
}

func TestFetchAfterLatestReusesTheIndexItReadAndAReleaseThatMovedOnIsReadAgain(t *testing.T) {
	h := newHost(t)
	s := h.source(t, 1<<20)
	rel, err := s.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Fetch(context.Background(), rel); err != nil {
		t.Fatal(err)
	}
	if h.indexes.Load() != 1 {
		t.Fatalf("the index was read %d times for one import", h.indexes.Load())
	}
	h.release = "R2"
	d, err := s.Fetch(context.Background(), application.ReleaseInfo{ID: "R2"})
	if err != nil || d.Release.ID != "R2" || h.indexes.Load() != 2 {
		t.Fatalf("release %+v err %v indexes %d", d.Release, err, h.indexes.Load())
	}
}

func TestFailuresKeepTheCategoriesTheJobSystemRetriesBy(t *testing.T) {
	t.Run("a table over the size limit is permanent", func(t *testing.T) {
		h := newHost(t)
		s := h.source(t, 60)
		rel, _ := s.Latest(context.Background())
		_, err := s.Fetch(context.Background(), rel)
		if fault.CategoryOf(err) != fault.PermanentInfra {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("a cut-off gzip body is transient", func(t *testing.T) {
		h := newHost(t)
		h.body["groups"] = h.body["groups"][:len(h.body["groups"])/2]
		s := h.source(t, 1<<20)
		rel, _ := s.Latest(context.Background())
		if _, err := s.Fetch(context.Background(), rel); fault.CategoryOf(err) != fault.TransientInfra {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("a bad row names its table and line", func(t *testing.T) {
		h := newHost(t)
		h.body["mapRegions"] = gz(t, []byte("{\"regionID\":1,\"name\":{\"en\":\"A\"}}\nnot json\n"))
		s := h.source(t, 1<<20)
		rel, _ := s.Latest(context.Background())
		_, err := s.Fetch(context.Background(), rel)
		if fault.CategoryOf(err) != fault.UpstreamProtocol || !strings.Contains(err.Error(), "table mapRegions has an invalid row at line 2") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("a row with a missing or out of range id is a bad row, not a zero", func(t *testing.T) {
		for name, row := range map[string]string{
			"no id":              `{"name":{"en":"x"},"published":true}`,
			"negative id":        `{"typeID":-1,"name":{"en":"x"},"published":true}`,
			"id over u32":        `{"typeID":4294967296,"name":{"en":"x"},"published":true}`,
			"fractional id":      `{"typeID":1.5,"name":{"en":"x"},"published":true}`,
			"name not an object": `{"typeID":1,"name":"x","published":true}`,
		} {
			h := newHost(t)
			h.body["types"] = gz(t, []byte(row+"\n"))
			s := h.source(t, 1<<20)
			rel, _ := s.Latest(context.Background())
			if _, err := s.Fetch(context.Background(), rel); fault.CategoryOf(err) != fault.UpstreamProtocol {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("a table the index lacks is an upstream protocol fault", func(t *testing.T) {
		h := newHost(t)
		h.drop["npcStations"] = true
		_, err := h.source(t, 1<<20).Latest(context.Background())
		if fault.CategoryOf(err) != fault.UpstreamProtocol || !strings.Contains(err.Error(), "table npcStations") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("a table on another origin is refused", func(t *testing.T) {
		h := newHost(t)
		h.foreign = "http://127.0.0.1:1"
		_, err := h.source(t, 1<<20).Latest(context.Background())
		if fault.CategoryOf(err) != fault.UpstreamProtocol || !strings.Contains(err.Error(), "same-origin") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("an unreachable host is transient", func(t *testing.T) {
		s, err := sde.New(sdeexport.Config{BaseURL: "http://127.0.0.1:1", Timeout: time.Second, MaxBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Latest(context.Background()); fault.CategoryOf(err) != fault.TransientInfra {
			t.Fatalf("err %v", err)
		}
	})
}
