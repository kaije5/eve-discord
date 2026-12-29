package esi_test

import (
	"context"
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
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/adapters/esi"
	"github.com/kaije5/eve-discord/backend/internal/modules/inventory/domain"
	platform "github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const lm = "Tue, 15 Dec 2026 14:34:22 GMT"

var pilot = id.NewCharacter(90000001)

type rig struct {
	api  *esi.Assets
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
	r.api = esi.NewAssets(c)
	return r
}

func asset(item, typ int, qty int, loc int, locType, flag string, singleton bool) string {
	return fmt.Sprintf(`{"item_id":%d,"type_id":%d,"quantity":%d,"location_id":%d,"location_type":%q,"location_flag":%q,"is_singleton":%t}`, item, typ, qty, loc, locType, flag, singleton)
}

// pages serves body(page) as a consistent snapshot of n pages.
func pages(n int, body func(page int) string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		p, _ := strconv.Atoi(req.URL.Query().Get("page"))
		w.Header().Set("X-Pages", strconv.Itoa(n))
		w.Header().Set("Last-Modified", lm)
		w.Header().Set("Expires", "Tue, 15 Dec 2026 15:34:22 GMT")
		_, _ = w.Write([]byte(body(p)))
	}
}

func TestEveryPageIsReadAndRowsKeepTheirFieldsAndTheSnapshotTime(t *testing.T) {
	r := newRig(t, pages(2, func(p int) string {
		if p == 1 {
			return "[" + asset(1, 34, 100, 60003760, "station", "Hangar", false) + "," + asset(2, 587, 1, 60003760, "station", "Hangar", true) + "]"
		}
		return "[" + asset(3, 35, 7, 2, "item", "Cargo", false) + "," + asset(4, 36, 3, 30000142, "solar_system", "Unlocked", false) + "," + asset(5, 37, 1, 1_030_000_000_001, "other", "Hangar", false) + "]"
	}))
	got, err := r.api.CharacterAssets(context.Background(), pilot, secret.New("access-token-1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 5 || got.SkippedInvalid != 0 || got.ObservedAt == nil || *got.ObservedAt != 1_797_345_262_000 {
		t.Fatalf("%+v", got)
	}
	want := domain.AssetRow{ItemID: 2, TypeID: 587, Quantity: 1, LocationID: 60003760, LocationKind: domain.LocationStation, Flag: "Hangar", Singleton: true}
	if got.Rows[1] != want {
		t.Fatalf("row 2: %+v", got.Rows[1])
	}
	kinds := []domain.LocationKind{domain.LocationStation, domain.LocationStation, domain.LocationItem, domain.LocationSolarSystem, domain.LocationOther}
	for i, k := range kinds {
		if got.Rows[i].LocationKind != k {
			t.Fatalf("row %d kind %v want %v", i+1, got.Rows[i].LocationKind, k)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.seen) != 2 || r.seen[0].URL.Path != "/characters/90000001/assets" || r.seen[1].URL.Query().Get("page") != "2" {
		t.Fatalf("requests: %v", r.seen)
	}
	if r.seen[0].Header.Get("Authorization") != "Bearer access-token-1" {
		t.Fatal("the access token was not sent as a bearer token")
	}
}

func TestRowsWithMissingOrMalformedFieldsAreCountedAndDropped(t *testing.T) {
	good := asset(1, 34, 5, 60003760, "station", "Hangar", false)
	r := newRig(t, pages(1, func(int) string {
		return "[" + good +
			`,{"item_id":2,"type_id":34,"quantity":5,"location_id":60003760,"location_type":"station","location_flag":"Hangar"}` + // no is_singleton
			`,{"item_id":3,"type_id":4294967296,"quantity":5,"location_id":1,"location_type":"station","location_flag":"Hangar","is_singleton":false}` + // type id too large
			`,{"item_id":4,"type_id":34,"quantity":-1,"location_id":1,"location_type":"station","location_flag":"Hangar","is_singleton":false}` + // negative quantity
			`,{"item_id":5,"type_id":34,"quantity":1.5,"location_id":1,"location_type":"station","location_flag":"Hangar","is_singleton":false}` + // fractional
			`,"not an object",null]`
	}))
	got, err := r.api.CharacterAssets(context.Background(), pilot, secret.New("t"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Rows) != 1 || got.SkippedInvalid != 6 {
		t.Fatalf("rows %d skipped %d", len(got.Rows), got.SkippedInvalid)
	}
}

func TestAnEmptyListIsAnEmptyResult(t *testing.T) {
	r := newRig(t, pages(1, func(int) string { return "[]" }))
	got, err := r.api.CharacterAssets(context.Background(), pilot, secret.New("t"))
	if err != nil || len(got.Rows) != 0 || got.ObservedAt == nil {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestAListThatChangesBetweenPagesIsAnErrorAndNothingIsReturned(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, req *http.Request) {
		p, _ := strconv.Atoi(req.URL.Query().Get("page"))
		w.Header().Set("X-Pages", "2")
		w.Header().Set("Last-Modified", []string{lm, "Tue, 15 Dec 2026 14:40:00 GMT"}[p-1])
		_, _ = w.Write([]byte("[" + asset(p, 34, 1, 60003760, "station", "Hangar", false) + "]"))
	})
	got, err := r.api.CharacterAssets(context.Background(), pilot, secret.New("t"))
	if fault.CategoryOf(err) != fault.TransientInfra || len(got.Rows) != 0 {
		t.Fatalf("%v %+v", err, got)
	}
}

func TestFailuresKeepTheirClassAndNeverContainTheToken(t *testing.T) {
	cases := map[string]struct {
		status int
		header map[string]string
		want   fault.Category
	}{
		"token refused":   {http.StatusForbidden, nil, fault.Authentication},
		"rate limited":    {http.StatusTooManyRequests, map[string]string{"Retry-After": "30"}, fault.RateLimited},
		"server error":    {http.StatusBadGateway, nil, fault.TransientInfra},
		"request refused": {http.StatusNotFound, nil, fault.PermanentInfra},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range c.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte("body mentioning access-token-secret"))
			})
			_, err := r.api.CharacterAssets(context.Background(), pilot, secret.New("access-token-secret"))
			if fault.CategoryOf(err) != c.want {
				t.Fatalf("category %v want %v (%v)", fault.CategoryOf(err), c.want, err)
			}
			if strings.Contains(err.Error(), "access-token-secret") {
				t.Fatalf("the error leaks the token: %v", err)
			}
			if c.want == fault.RateLimited {
				if rt := fault.RetryOf(err); rt.After != 30*time.Second {
					t.Fatalf("retry after %v", rt.After)
				}
			}
		})
	}
}

func TestAResponseThatIsNotAnArrayIsAProtocolError(t *testing.T) {
	r := newRig(t, pages(1, func(int) string { return `{"error":"nope"}` }))
	_, err := r.api.CharacterAssets(context.Background(), pilot, secret.New("t"))
	if fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("%v", err)
	}
}
