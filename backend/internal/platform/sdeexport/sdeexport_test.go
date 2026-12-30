package sdeexport_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/platform/sdeexport"
)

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

// serve is a fake export host: the index names one table, "things", served gzip encoded.
func serve(t *testing.T, indexTableURL string, body []byte) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/tranquility/latest/", func(w http.ResponseWriter, _ *http.Request) {
		u := indexTableURL
		if u == "" {
			u = srv.URL + "/tranquility/R9/things.jsonl"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"release": "R9", "tables": map[string]any{
			"things": map[string]any{"version": "tv-1", "jsonl": map[string]string{"url": u}}}})
	})
	mux.HandleFunc("/tranquility/R9/things.jsonl", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(body)
	})
	return srv
}

func client(t *testing.T, base string, max int64) *sdeexport.Client {
	t.Helper()
	c, err := sdeexport.New(sdeexport.Config{BaseURL: base, Timeout: 5 * time.Second, MaxBytes: max, UserAgent: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestIndexNamesReleaseAndTableVersionAndDownloadsOnDemand(t *testing.T) {
	srv := serve(t, "", gz(t, "a\nb\n"))
	c := client(t, srv.URL, 1<<20)
	idx, err := c.Index(context.Background())
	if err != nil || idx.Release != "R9" {
		t.Fatalf("index %+v %v", idx, err)
	}
	tbl, ok, err := idx.Table("things")
	if err != nil || !ok || tbl.Version != "tv-1" {
		t.Fatalf("table %+v %v %v", tbl, ok, err)
	}
	if _, ok, err := idx.Table("absent"); err != nil || ok {
		t.Fatalf("a table the release lacks is not an error: %v %v", ok, err)
	}
	body, err := c.Download(context.Background(), tbl)
	if err != nil || string(body) != "a\nb\n" {
		t.Fatalf("body %q %v", body, err)
	}
}

func TestATableOnAnotherOriginIsRefusedButDefaultPortsAreOneOrigin(t *testing.T) {
	srv := serve(t, "http://127.0.0.1:1/x.jsonl", nil)
	idx, err := client(t, srv.URL, 1<<20).Index(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := idx.Table("things"); fault.CategoryOf(err) != fault.UpstreamProtocol || !strings.Contains(err.Error(), "same-origin") {
		t.Fatalf("err %v", err)
	}
}

func TestDownloadOverTheLimitIsPermanentAndACutOffBodyTransient(t *testing.T) {
	full := gz(t, strings.Repeat("row\n", 500))
	srv := serve(t, "", full)
	idx, _ := client(t, srv.URL, 100).Index(context.Background())
	tbl, _, _ := idx.Table("things")
	if _, err := client(t, srv.URL, 100).Download(context.Background(), tbl); fault.CategoryOf(err) != fault.PermanentInfra {
		t.Fatalf("over the limit: %v", err)
	}
	cut := serve(t, "", full[:len(full)/2])
	idx, _ = client(t, cut.URL, 1<<20).Index(context.Background())
	tbl, _, _ = idx.Table("things")
	if _, err := client(t, cut.URL, 1<<20).Download(context.Background(), tbl); fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("cut off: %v", err)
	}
}

func TestStatusAndTransportClassification(t *testing.T) {
	for status, want := range map[int]fault.Category{404: fault.PermanentInfra, 429: fault.TransientInfra, 502: fault.TransientInfra} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		_, err := client(t, srv.URL, 1<<20).Index(context.Background())
		srv.Close()
		if fault.CategoryOf(err) != want {
			t.Fatalf("status %d: %v want %v", status, err, want)
		}
	}
	if _, err := client(t, "http://127.0.0.1:1", 1<<20).Index(context.Background()); fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("transport: %v", err)
	}
}

func TestAnIndexThatIsNotAnIndexIsAnUpstreamProtocolFault(t *testing.T) {
	for name, body := range map[string]string{"not json": "<html>", "no release": `{"tables":{}}`, "no tables": `{"release":"R"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		_, err := client(t, srv.URL, 1<<20).Index(context.Background())
		srv.Close()
		if fault.CategoryOf(err) != fault.UpstreamProtocol {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestACancelledRequestIsACancellationNotAnOutage(t *testing.T) {
	srv := serve(t, "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client(t, srv.URL, 1<<20).Index(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v", err)
	}
}

func TestUnusableConfigurationIsRefused(t *testing.T) {
	for _, base := range []string{"", "ftp://h", "not a url", "/relative"} {
		if _, err := sdeexport.New(sdeexport.Config{BaseURL: base, MaxBytes: 1}); fault.CategoryOf(err) != fault.Configuration {
			t.Fatalf("%q accepted: %v", base, err)
		}
	}
	if _, err := sdeexport.New(sdeexport.Config{BaseURL: "https://h", MaxBytes: 0}); fault.CategoryOf(err) != fault.Configuration {
		t.Fatal("a zero size limit was accepted")
	}
}

func TestLinesNumberFromOneCountBlankLinesAndStopAtTheFirstBadRow(t *testing.T) {
	var got []string
	err := sdeexport.Lines("things", []byte("a\n\n  \nb\nBAD\nc\n"), func(line []byte) error {
		if string(line) == "BAD" {
			return errors.New("x")
		}
		got = append(got, string(line))
		return nil
	})
	if fault.CategoryOf(err) != fault.UpstreamProtocol || !strings.Contains(err.Error(), "table things has an invalid row at line 5") {
		t.Fatalf("err %v", err)
	}
	if strings.Join(got, ",") != "a,b" {
		t.Fatalf("rows before the bad one: %v", got)
	}
}
