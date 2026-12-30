package parity

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// sdeHost stands in for CCP's static data export in a parity run (G06.7D): the same synthetic
// tables for both backends, so the catalog each one imports can be compared row by row, and a
// record of what each one asked for, so the compared requests show that an unchanged release
// costs one index read and no table. Nothing here reaches the real host.
//
// Variants (compare.Seed.SDE):
//
//	""          a release that holds exactly the catalog rows of contracts/parity/snapshot.sql, so
//	            the import every start makes is invisible to the scenarios that do not look at it
//	"newer"     a release with different, richer content: categories, a missing volume, a volume
//	            that rounds, an unpublished type, a name without English, a station that does not
//	            use its operation name, a station whose system is unknown
//	"malformed" a release whose region table has a bad row: the import must fail and keep the
//	            catalog the snapshot loaded
type sdeHost struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []string
}

var sdeTables = []string{"types", "groups", "mapRegions", "mapSolarSystems", "npcStations", "npcCorporations", "stationOperations"}

func lines(rows ...string) []byte { return []byte(strings.Join(rows, "\n") + "\n") }

// sdeTablesOf returns the plain JSON lines of every table of a variant, and the version prefix.
func sdeTablesOf(variant string) (map[string][]byte, string) {
	t := map[string][]byte{
		"types": lines(
			`{"typeID":0,"groupID":0,"name":{"en":"#System"},"published":false}`,
			`{"typeID":34,"name":{"en":"Tritanium"},"published":true,"marketGroupID":1857,"volume":0.01}`,
			`{"typeID":35,"name":{"en":"Pyerite"},"published":true,"marketGroupID":1857,"volume":0.01}`,
			`{"typeID":36,"name":{"en":"Mexallon"},"published":true,"marketGroupID":1857,"volume":0.01}`,
			`{"typeID":2268,"name":{"en":"Water"},"published":true,"marketGroupID":1333,"volume":0.4}`,
			`{"typeID":9999001,"name":{"en":"Parity Product"},"published":true,"marketGroupID":500,"volume":1}`),
		"groups":     lines(`{"groupID":0,"categoryID":0,"name":{"en":"#System"},"published":false}`),
		"mapRegions": lines(`{"regionID":10000002,"name":{"en":"The Forge"}}`),
		// The station name is "<system> - <corporation> <operation>": the snapshot's name is
		// reproduced by a system that carries the moon, as in the snapshot's fictional data.
		"mapSolarSystems":   lines(`{"solarSystemID":30000142,"regionID":10000002,"name":{"en":"Jita IV - Moon 4"}}`),
		"npcCorporations":   lines(`{"corporationID":1000035,"name":{"en":"Caldari Navy"}}`),
		"stationOperations": lines(`{"operationID":14,"operationName":{"en":"Assembly Plant"}}`),
		"npcStations":       lines(`{"stationID":60003760,"ownerID":1000035,"operationID":14,"solarSystemID":30000142,"useOperationName":true}`),
	}
	version := "v1-"
	switch variant {
	case "newer":
		version = "v2-"
		t["types"] = lines(
			`{"typeID":34,"groupID":18,"name":{"en":"Tritanium","de":"Tritanium"},"published":true,"marketGroupID":1857,"volume":0.01}`,
			`{"typeID":35,"groupID":18,"name":{"en":"Pyerite"},"published":true,"marketGroupID":1857}`,
			`{"typeID":77,"groupID":14,"name":{"en":" Ünïcode Ñame "},"published":true,"volume":0.0000005}`,
			`{"typeID":78,"groupID":14,"name":{"en":"Unpublished Thing"},"published":false,"marketGroupID":9}`,
			`{"typeID":79,"groupID":9999,"name":{"de":"Kein Englisch"},"published":true}`,
			`{"typeID":80,"name":{"en":"Huge"},"published":true,"marketGroupID":5,"volume":2000000000}`,
			`{"typeID":81,"name":{"en":"Negative"},"published":true,"volume":-1}`,
			`{"typeID":82,"name":{"en":"Rounds Up"},"published":true,"volume":0.0025004}`)
		t["groups"] = lines(`{"groupID":18,"categoryID":4}`, `{"groupID":14,"categoryID":2}`)
		t["mapRegions"] = lines(`{"regionID":10000002,"name":{"en":"The Forge"}}`, `{"regionID":10000043,"name":{"en":"Domain"}}`, `{"regionID":10000099,"name":{"de":"Nur Deutsch"}}`)
		t["mapSolarSystems"] = lines(`{"solarSystemID":30000142,"regionID":10000002,"name":{"en":"Jita"}}`, `{"solarSystemID":30002187,"regionID":10000043,"name":{"en":"Amarr"}}`)
		t["npcCorporations"] = lines(`{"corporationID":1000035,"name":{"en":"Caldari Navy"}}`, `{"corporationID":1000086,"name":{"en":"Emperor Family"}}`)
		t["stationOperations"] = lines(`{"operationID":14,"operationName":{"en":"Assembly Plant"}}`, `{"operationID":32,"operationName":{"en":"Academy"}}`)
		t["npcStations"] = lines(
			`{"stationID":60003760,"ownerID":1000035,"operationID":14,"solarSystemID":30000142,"useOperationName":true}`,
			`{"stationID":60008494,"ownerID":1000086,"operationID":32,"solarSystemID":30002187,"useOperationName":false}`,
			`{"stationID":60000001,"ownerID":1000086,"operationID":32,"solarSystemID":777,"useOperationName":true}`)
	case "malformed":
		version = "v3-"
		t["mapRegions"] = []byte("{\"regionID\":10000002,\"name\":{\"en\":\"The Forge\"}}\nnot json\n")
	}
	return t, version
}

func gzipBytes(b []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	_, _ = w.Write(b)
	_ = w.Close()
	return out.Bytes()
}

func newSDEHost(tb testing.TB, variant string) *sdeHost {
	tables, version := sdeTablesOf(variant)
	h := &sdeHost{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.reqs = append(h.reqs, r.Method+" "+r.URL.Path)
		h.mu.Unlock()
		switch {
		case r.URL.Path == "/tranquility/latest/":
			http.Redirect(w, r, "/tranquility/R1/index", http.StatusFound)
		case r.URL.Path == "/tranquility/R1/index":
			idx := map[string]any{}
			for _, name := range sdeTables {
				idx[name] = map[string]any{"version": version + name, "jsonl": map[string]string{"url": h.srv.URL + "/tranquility/R1/" + name + ".jsonl"}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"release": "R1", "buildNumber": 1, "tables": idx})
		case strings.HasPrefix(r.URL.Path, "/tranquility/R1/") && strings.HasSuffix(r.URL.Path, ".jsonl"):
			name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/tranquility/R1/"), ".jsonl")
			body, ok := tables[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipBytes(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	tb.Cleanup(h.srv.Close)
	return h
}

// requests is what the backend asked this host for, sorted: the order tables are read in is each
// reader's own, the set and the count are what must agree.
func (h *sdeHost) requests() []any {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := append([]string(nil), h.reqs...)
	sort.Strings(out)
	list := make([]any, len(out))
	for i, s := range out {
		list[i] = s
	}
	return list
}

func (h *sdeHost) String() string { return fmt.Sprintf("sde host %s", h.srv.URL) }
