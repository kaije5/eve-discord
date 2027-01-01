package esi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/esi"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	lm  = "Tue, 15 Dec 2026 14:34:22 GMT"
	exp = "Tue, 15 Dec 2026 14:39:22 GMT"
)

var forge = market.Market{Region: id.Region(10000002), Type: id.Type(34)}

type rig struct {
	src  *esi.Source
	mu   sync.Mutex
	seen []*http.Request
}

func newRig(t *testing.T, h http.HandlerFunc) *rig {
	t.Helper()
	r := &rig{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.seen = append(r.seen, req.Clone(req.Context()))
		r.mu.Unlock()
		h(w, req)
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	c, err := platform.New(platform.Config{BaseURL: base, UserAgent: "eve-companion-test/0.1", CompatibilityDate: "2026-12-01",
		Timeout: 5 * time.Second, MaxBodyBytes: 1 << 20}, clock.NewManual(1_800_000_000_000))
	if err != nil {
		t.Fatal(err)
	}
	r.src = esi.New(c)
	return r
}

func order(id int, price, rng string) string {
	return fmt.Sprintf(`{"order_id":%d,"location_id":60003760,"is_buy_order":false,"price":%s,"volume_remain":5,"min_volume":1,"range":%q,"type_id":34,"system_id":30000142,"issued":"2026-12-15T05:58:09Z","duration":7,"volume_total":10}`, id, price, rng)
}

// pages serves body(page) with the headers of a consistent snapshot of n pages.
func pages(n int, body func(page int) string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		p, _ := strconv.Atoi(req.URL.Query().Get("page"))
		w.Header().Set("X-Pages", strconv.Itoa(n))
		w.Header().Set("Last-Modified", lm)
		w.Header().Set("ETag", `"e1"`)
		w.Header().Set("Expires", exp)
		_, _ = w.Write([]byte(body(p)))
	}
}

func TestOrdersAreReadFromEveryPageWithExactPricesAndTheSnapshotTime(t *testing.T) {
	r := newRig(t, pages(2, func(p int) string {
		return "[" + order(p, []string{"3.8", "1234567890.12"}[p-1], "region") + "]"
	}))
	got, err := r.src.Orders(context.Background(), forge, []string{`"old"`})
	if err != nil {
		t.Fatal(err)
	}
	if got.NotModified || len(got.PageETags) != 2 || got.PageETags[1] != `"e1"` || len(got.Orders) != 2 || got.ObservedAt != clock.Millis(1_797_345_262_000) || got.ETag != `"e1"` ||
		got.Expires != clock.Millis(1_797_345_562_000) || got.SkippedInvalid != 0 {
		t.Fatalf("%+v", got)
	}
	if got.Orders[0].Price.Hundredths() != 380 || got.Orders[1].Price.Hundredths() != 123456789012 || got.Orders[0].LocationID != 60003760 ||
		got.Orders[0].IsBuy || got.Orders[0].VolumeRemain != 5 || got.Orders[0].MinVolume != 1 {
		t.Fatalf("orders %+v", got.Orders)
	}
	first := r.seen[0]
	if first.URL.Path != "/markets/10000002/orders" || first.URL.Query().Get("type_id") != "34" || first.URL.Query().Get("order_type") != "all" ||
		first.URL.Query().Get("page") != "1" || first.Header.Get("If-None-Match") != `"old"` || r.seen[1].Header.Get("If-None-Match") != "" {
		t.Fatalf("requests %v %v", first.URL, first.Header)
	}
}

func TestOrdersWithUnusablePricesOrRangesAreDroppedAndCounted(t *testing.T) {
	body := "[" + strings.Join([]string{
		order(1, "3.8", "region"),
		order(2, "0", "region"),         // a price of zero is not a price
		order(3, "0.001", "region"),     // sub-cent precision would round the money
		order(4, "1e3", "region"),       // no exponent forms
		order(5, "-4", "region"),        // never negative
		order(6, `"3.8"`, "region"),     // a string is not a number
		order(7, "3.8", "somewhere"),    // an unknown range
		order(8, "3.8", "5"),            // a jump count is a valid range
		`{"order_id":9,"price":3.8}`,    // missing fields
		order(10, "3.8", "solarsystem"), // valid
		`"not an object"`,               // wrong element
	}, ",") + "]"
	r := newRig(t, pages(1, func(int) string { return body }))
	got, err := r.src.Orders(context.Background(), forge, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Orders) != 3 || got.SkippedInvalid != 8 {
		t.Fatalf("kept %d skipped %d", len(got.Orders), got.SkippedInvalid)
	}
}

func TestAnEmptyOrderBookIsACompleteSnapshot(t *testing.T) {
	r := newRig(t, pages(1, func(int) string { return "[]" }))
	got, err := r.src.Orders(context.Background(), forge, nil)
	if err != nil || got.NotModified || len(got.Orders) != 0 || got.ObservedAt == 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestANotModifiedOrderBookCarriesOnlyTheNewWindow(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Expires", exp)
		w.Header().Set("X-Pages", "1")
		w.WriteHeader(http.StatusNotModified)
	})
	got, err := r.src.Orders(context.Background(), forge, []string{`"e1"`})
	if err != nil || !got.NotModified || got.Expires != clock.Millis(1_797_345_562_000) || len(r.seen) != 1 {
		t.Fatalf("%+v %v %d", got, err, len(r.seen))
	}
}

func TestAnIncompleteOrderBookIsAnErrorAndNeverAPartialResult(t *testing.T) {
	for name, tc := range map[string]struct {
		h    http.HandlerFunc
		want fault.Category
	}{
		"a page fails": {func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Query().Get("page") == "2" {
				w.WriteHeader(503)
				return
			}
			pages(2, func(int) string { return "[]" })(w, req)
		}, fault.TransientInfra},
		"the snapshot changes between pages": {func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Query().Get("page") == "2" {
				w.Header().Set("X-Pages", "2")
				w.Header().Set("Last-Modified", "Tue, 15 Dec 2026 14:35:00 GMT")
				_, _ = w.Write([]byte("[]"))
				return
			}
			pages(2, func(int) string { return "[]" })(w, req)
		}, fault.TransientInfra},
		"more pages than one market can have": {pages(51, func(int) string { return "[]" }), fault.UpstreamProtocol},
		"no Last-Modified": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("[]"))
		}, fault.UpstreamProtocol},
		"an unreadable Last-Modified": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Last-Modified", "yesterday")
			_, _ = w.Write([]byte("[]"))
		}, fault.UpstreamProtocol},
		"the body is not an array": {pages(1, func(int) string { return `{"error":"x"}` }), fault.UpstreamProtocol},
		"the rate limit":           {func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Retry-After", "7"); w.WriteHeader(429) }, fault.RateLimited},
	} {
		r := newRig(t, tc.h)
		got, err := r.src.Orders(context.Background(), forge, nil)
		if err == nil || len(got.Orders) != 0 || fault.CategoryOf(err) != tc.want {
			t.Fatalf("%s: %+v category %v err %v, want %v", name, got, fault.CategoryOf(err), err, tc.want)
		}
	}
}

func TestHistoryDaysAreReadAsEpochDaysWithExactAveragesAndBadRowsDropped(t *testing.T) {
	body := `[
{"average":4.21,"date":"2025-11-01","highest":4.23,"lowest":4.12,"order_count":2887,"volume":3860353011},
{"average":4.19,"date":"2024-02-29","highest":4.23,"lowest":4.1,"order_count":1859,"volume":5927847452},
{"average":4.2,"date":"2025-02-29","highest":4.2,"lowest":4.1,"order_count":1,"volume":1},
{"average":4.2,"date":"2025-2-9","highest":4.2,"lowest":4.1,"order_count":1,"volume":1},
{"average":4.201,"date":"2025-11-03","highest":4.2,"lowest":4.1,"order_count":1,"volume":1},
{"average":-1,"date":"2025-11-04","highest":4.2,"lowest":4.1,"order_count":1,"volume":1},
{"average":4.2,"date":"1969-12-31","highest":4.2,"lowest":4.1,"order_count":1,"volume":1},
{"average":4.2,"date":"2025-11-05","order_count":1}
]`
	r := newRig(t, pages(1, func(int) string { return body }))
	got, err := r.src.History(context.Background(), forge, `"h0"`)
	if err != nil {
		t.Fatal(err)
	}
	if got.NotModified || len(got.Days) != 2 || got.ETag != `"e1"` || got.Expires != clock.Millis(1_797_345_562_000) {
		t.Fatalf("%+v", got)
	}
	d0, d1 := got.Days[0], got.Days[1]
	if d0.Day != 20393 || d0.Average.Hundredths() != 421 || d0.Volume != 3860353011 || d0.OrderCount != 2887 || d1.Day != 19782 {
		t.Fatalf("days %+v", got.Days)
	}
	req := r.seen[0]
	if req.URL.Path != "/markets/10000002/history" || req.URL.Query().Get("type_id") != "34" || req.Header.Get("If-None-Match") != `"h0"` {
		t.Fatalf("request %v %v", req.URL, req.Header)
	}
}

func TestANotModifiedHistoryAndAHistoryFailure(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Expires", exp)
		w.Header().Set("X-Pages", "1")
		w.WriteHeader(http.StatusNotModified)
	})
	got, err := r.src.History(context.Background(), forge, `"h0"`)
	if err != nil || !got.NotModified || got.Expires == 0 || len(got.Days) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	r = newRig(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("nope")) })
	if _, err := r.src.History(context.Background(), forge, ""); fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("err %v", err)
	}
}

func TestAnOrderBookWithoutAUsableLastModifiedIsAProtocolFaultAndNeverASnapshot(t *testing.T) {
	for name, header := range map[string]string{"missing": "", "not a date": "yesterday"} {
		r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Pages", "1")
			w.Header().Set("Expires", exp)
			if header != "" {
				w.Header().Set("Last-Modified", header)
			}
			_, _ = w.Write([]byte("[" + order(1, "3.8", "region") + "]"))
		})
		got, err := r.src.Orders(context.Background(), forge, nil)
		if err == nil || fault.CategoryOf(err) != fault.UpstreamProtocol || len(got.Orders) != 0 {
			t.Errorf("%s: %+v %v (%v)", name, got, err, fault.CategoryOf(err))
		}
	}
}

// A 429 carries the wait ESI asked for, so the job system retries no sooner than that.
func TestTheRateLimitCarriesTheWaitESIAskedFor(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Retry-After", "42"); w.WriteHeader(429) })
	_, err := r.src.Orders(context.Background(), forge, nil)
	var fe *fault.Error
	if !errors.As(err, &fe) || fe.Category != fault.RateLimited || fe.RetryAfter != 42*time.Second {
		t.Fatalf("err = %v (%+v), want a rate limit asking for 42 s", err, fe)
	}
}
