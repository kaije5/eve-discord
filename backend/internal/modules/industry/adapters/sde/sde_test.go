package sde_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/sde"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
)

const bpRows = `{"blueprintTypeID":681,"activities":{"manufacturing":{"time":600,"materials":[{"typeID":38,"quantity":86},{"typeID":34,"quantity":5}],"products":[{"typeID":165,"quantity":2}]}}}
{"blueprintTypeID":682,"activities":{"reaction":{"time":10,"materials":[{"typeID":1,"quantity":1}],"products":[{"typeID":2,"quantity":1}]}}}
{"blueprintTypeID":683,"activities":{"manufacturing":{"time":60,"materials":[{"typeID":34,"quantity":0}],"products":[{"typeID":9,"quantity":1}]}}}
{"blueprintTypeID":684,"activities":{"manufacturing":{"time":60,"materials":[{"typeID":34,"quantity":1}],"products":[{"typeID":9,"quantity":1},{"typeID":10,"quantity":1}]}}}
`

func gz(t *testing.T, data string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// host is a fake SDE host. tables counts downloads of the blueprints table.
type host struct {
	srv    *httptest.Server
	tables int
}

// serve runs an SDE host. tableHost is the host the index names for the blueprints table (empty:
// this server); none leaves the table out of the index.
func serve(t *testing.T, body []byte, tableHost string, none bool) *host {
	t.Helper()
	h := &host{}
	mux := http.NewServeMux()
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	if tableHost == "" {
		tableHost = h.srv.URL
	}
	mux.HandleFunc("/tranquility/latest/", func(w http.ResponseWriter, _ *http.Request) {
		tables := map[string]any{
			"types": map[string]any{"version": "v", "jsonl": map[string]string{"url": h.srv.URL + "/tranquility/R1/types.jsonl"}},
		}
		if !none {
			tables["blueprints"] = map[string]any{"version": "bp-version-1", "jsonl": map[string]string{"url": tableHost + "/tranquility/R1/blueprints.jsonl"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"release": "R1", "buildNumber": 1, "tables": tables})
	})
	mux.HandleFunc("/tranquility/R1/blueprints.jsonl", func(w http.ResponseWriter, _ *http.Request) {
		h.tables++
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(body)
	})
	return h
}

func client(t *testing.T, h *host, max int64) *sde.Client {
	t.Helper()
	c, err := sde.New(sde.Config{BaseURL: h.srv.URL, Timeout: 5 * time.Second, MaxBytes: max, UserAgent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOnlyValidManufacturingRecipesAreKept(t *testing.T) {
	h := serve(t, gz(t, bpRows), "", false)
	got, err := client(t, h, 1<<20).Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := application.SDERecipe{
		BlueprintType: id.Type(681), ProductType: id.Type(165), ProductPerRun: 2, TimeSeconds: 600,
		Materials: []industry.Material{{Type: 38, Base: 86}, {Type: 34, Base: 5}},
	}
	if got.ReleaseID != "R1" || got.TableVersion != "bp-version-1" {
		t.Fatalf("release %q table %q", got.ReleaseID, got.TableVersion)
	}
	if len(got.Recipes) != 1 || got.Recipes[0].BlueprintType != want.BlueprintType ||
		got.Recipes[0].ProductType != want.ProductType || got.Recipes[0].ProductPerRun != 2 ||
		got.Recipes[0].TimeSeconds != 600 || len(got.Recipes[0].Materials) != 2 ||
		got.Recipes[0].Materials[0] != want.Materials[0] || got.Recipes[0].Materials[1] != want.Materials[1] {
		t.Fatalf("recipes %+v", got.Recipes)
	}
	// A reaction, a zero quantity and two products are skipped, not guessed.
	if got.Skipped != 3 {
		t.Fatalf("skipped %d, want 3", got.Skipped)
	}
}

func TestAnIndexWithoutBlueprintsIsNoError(t *testing.T) {
	h := serve(t, nil, "", true)
	_, _, ok, err := client(t, h, 1<<20).Version(context.Background())
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if _, err := client(t, h, 1<<20).Fetch(context.Background()); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("fetch without a table: %v", err)
	}
}

func TestVersionNamesReleaseAndTableWithoutDownloading(t *testing.T) {
	h := serve(t, gz(t, bpRows), "", false)
	rel, table, ok, err := client(t, h, 1<<20).Version(context.Background())
	if err != nil || !ok || rel != "R1" || table != "bp-version-1" {
		t.Fatalf("%q %q %v %v", rel, table, ok, err)
	}
	if h.tables != 0 {
		t.Fatalf("the table was downloaded %d times to read its version", h.tables)
	}
}

func TestATableOnAnotherHostIsRefused(t *testing.T) {
	h := serve(t, nil, "http://127.0.0.1:1", false)
	_, _, _, err := client(t, h, 1<<20).Version(context.Background())
	if fault.CategoryOf(err) != fault.UpstreamProtocol || !strings.Contains(err.Error(), "same-origin") {
		t.Fatalf("err %v", err)
	}
}

func TestAnInvalidRowNamesItsLine(t *testing.T) {
	h := serve(t, gz(t, bpRows+"not json\n"), "", false)
	_, err := client(t, h, 1<<20).Fetch(context.Background())
	if fault.CategoryOf(err) != fault.UpstreamProtocol || !strings.Contains(err.Error(), "line 5") {
		t.Fatalf("err %v", err)
	}
}

func TestARowWithoutAQuantityIsInvalidNotZero(t *testing.T) {
	row := `{"blueprintTypeID":9,"activities":{"manufacturing":{"materials":[{"typeID":34}],"products":[{"typeID":9,"quantity":1}]}}}` + "\n"
	h := serve(t, gz(t, row), "", false)
	_, err := client(t, h, 1<<20).Fetch(context.Background())
	if fault.CategoryOf(err) != fault.UpstreamProtocol || !strings.Contains(err.Error(), "line 1") {
		t.Fatalf("err %v", err)
	}
}

func TestATableOverTheLimitIsRefusedAndPermanent(t *testing.T) {
	h := serve(t, gz(t, bpRows), "", false)
	_, err := client(t, h, 100).Fetch(context.Background())
	if fault.CategoryOf(err) != fault.PermanentInfra {
		t.Fatalf("err %v", err)
	}
}

func TestACutOffGzipBodyIsTransient(t *testing.T) {
	full := gz(t, bpRows)
	h := serve(t, full[:len(full)/2], "", false)
	_, err := client(t, h, 1<<20).Fetch(context.Background())
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("err %v", err)
	}
}

func TestStatusClassification(t *testing.T) {
	for status, want := range map[int]fault.Category{
		http.StatusNotFound:        fault.PermanentInfra,
		http.StatusTooManyRequests: fault.TransientInfra,
		http.StatusBadGateway:      fault.TransientInfra,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		c, err := sde.New(sde.Config{BaseURL: srv.URL, Timeout: time.Second, MaxBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, err = c.Version(context.Background())
		srv.Close()
		if fault.CategoryOf(err) != want {
			t.Fatalf("status %d: %v, want %v", status, err, want)
		}
	}
}

func TestATransportFailureIsTransient(t *testing.T) {
	c, err := sde.New(sde.Config{BaseURL: "http://127.0.0.1:1", Timeout: time.Second, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.Version(context.Background()); fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("err %v", err)
	}
}

func TestAnUnusableBaseURLIsRefused(t *testing.T) {
	for _, base := range []string{"", "ftp://h", "not a url", "/relative"} {
		if _, err := sde.New(sde.Config{BaseURL: base, MaxBytes: 1}); fault.CategoryOf(err) != fault.Configuration {
			t.Fatalf("%q accepted: %v", base, err)
		}
	}
	if _, err := sde.New(sde.Config{BaseURL: "https://h", MaxBytes: 0}); fault.CategoryOf(err) != fault.Configuration {
		t.Fatal("a zero size limit was accepted")
	}
}
