package esi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/secret"
	industryesi "github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/esi"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/esi"
)

const (
	lm        = "Tue, 15 Dec 2026 14:34:22 GMT"
	character = 2_112_625_428
	bearer    = "tok-secret-123"
)

var bg = context.Background()

func ch() id.Character { return id.NewCharacter(character) }

func tok() secret.Secret { return secret.New(bearer) }

type reply struct {
	status  int
	body    string
	headers map[string]string
}

type rig struct {
	api  *industryesi.API
	mu   sync.Mutex
	auth []string
	// routes maps "path?query" (or "path" for any query) to its reply.
	routes map[string]reply
	seen   []string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{routes: map[string]reply{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.auth = append(r.auth, req.Header.Get("Authorization"))
		r.seen = append(r.seen, req.URL.RequestURI())
		rep, ok := r.routes[req.URL.RequestURI()]
		if !ok {
			rep, ok = r.routes[req.URL.Path]
		}
		r.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for k, v := range rep.headers {
			w.Header().Set(k, v)
		}
		if rep.status == 0 {
			rep.status = 200
		}
		w.WriteHeader(rep.status)
		_, _ = w.Write([]byte(rep.body))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	c, err := esi.New(esi.Config{BaseURL: base, UserAgent: "eve-companion-test/0.1", CompatibilityDate: "2026-12-01",
		Timeout: 5 * time.Second, MaxBodyBytes: 1 << 20}, clock.NewManual(clock.Millis(1_000_000)))
	if err != nil {
		t.Fatal(err)
	}
	r.api = industryesi.New(c)
	return r
}

func (r *rig) serve(route, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes[route] = reply{body: body, headers: map[string]string{"Last-Modified": lm, "Expires": "Tue, 15 Dec 2026 14:39:22 GMT"}}
}

func protocolError(t *testing.T, err error) {
	t.Helper()
	if err == nil || fault.CategoryOf(err) != fault.UpstreamProtocol {
		t.Fatalf("err = %v, want an upstream protocol error", err)
	}
}

func u(v uint64) *uint64 { return &v }

func TestBlueprintsConvertAndHideTheToken(t *testing.T) {
	r := newRig(t)
	rows := `[
 {"item_id":1,"type_id":681,"location_id":60003760,"location_flag":"Hangar","quantity":-1,"runs":-1,"material_efficiency":10,"time_efficiency":20},
 {"item_id":2,"type_id":682,"location_id":60003760,"location_flag":"Hangar","quantity":-2,"runs":30,"material_efficiency":2,"time_efficiency":4},
 {"item_id":3,"type_id":683}]`
	r.routes[fmt.Sprintf("/characters/%d/blueprints?page=1", character)] = reply{body: rows, headers: map[string]string{"X-Pages": "1", "Last-Modified": lm}}
	got, err := r.api.Blueprints(bg, ch(), tok())
	if err != nil {
		t.Fatal(err)
	}
	if got.SkippedInvalid != 1 {
		t.Fatalf("skipped = %d", got.SkippedInvalid)
	}
	want := []application.BlueprintObs{
		{ItemID: 1, Type: 681, LocationID: 60_003_760, LocationFlag: "Hangar", Quantity: -1, Runs: -1, ME: 10, TE: 20},
		{ItemID: 2, Type: 682, LocationID: 60_003_760, LocationFlag: "Hangar", Quantity: -2, Runs: 30, ME: 2, TE: 4},
	}
	if !reflect.DeepEqual(got.Rows, want) {
		t.Fatalf("rows = %+v", got.Rows)
	}
	if got.ObservedAt == nil || *got.ObservedAt != clock.FromTime(time.Date(2026, 12, 15, 14, 34, 22, 0, time.UTC)) {
		t.Fatalf("observed at = %v", got.ObservedAt)
	}
	if strings.Contains(fmt.Sprintf("%+v", got), "tok-secret") {
		t.Fatal("the token is in the result")
	}
	if len(r.auth) != 1 || r.auth[0] != "Bearer "+bearer {
		t.Fatalf("auth = %v", r.auth)
	}
}

func TestBlueprintPagesAreAllReadAndMustAgree(t *testing.T) {
	r := newRig(t)
	page := func(lastModified, body string) reply {
		return reply{body: body, headers: map[string]string{"X-Pages": "2", "Last-Modified": lastModified}}
	}
	one := `[{"item_id":1,"type_id":681,"location_id":1,"location_flag":"Hangar","quantity":-1,"runs":-1,"material_efficiency":0,"time_efficiency":0}]`
	two := `[{"item_id":2,"type_id":681,"location_id":1,"location_flag":"Hangar","quantity":-1,"runs":-1,"material_efficiency":0,"time_efficiency":0}]`
	path := fmt.Sprintf("/characters/%d/blueprints?page=", character)
	r.routes[path+"1"], r.routes[path+"2"] = page(lm, one), page(lm, two)
	got, err := r.api.Blueprints(bg, ch(), tok())
	if err != nil || len(got.Rows) != 2 || got.Rows[1].ItemID != 2 {
		t.Fatalf("rows = %+v %v", got.Rows, err)
	}
	// A second page from another snapshot is refused whole: nothing is returned.
	r.routes[path+"2"] = page("Tue, 15 Dec 2026 14:40:00 GMT", two)
	got, err = r.api.Blueprints(bg, ch(), tok())
	if err == nil || len(got.Rows) != 0 {
		t.Fatalf("mixed snapshot = %+v %v", got, err)
	}
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("category = %v", fault.CategoryOf(err))
	}
}

func TestJobsConvertDatesAndTheOptionalProduct(t *testing.T) {
	r := newRig(t)
	r.serve(fmt.Sprintf("/characters/%d/industry/jobs", character), `[
 {"job_id":9,"activity_id":1,"blueprint_id":1,"blueprint_type_id":681,"product_type_id":165,"runs":3,"facility_id":60003760,"status":"active","start_date":"2026-12-15T05:00:00Z","end_date":"2026-12-15T06:00:00Z"},
 {"job_id":10,"activity_id":3,"blueprint_id":2,"blueprint_type_id":682,"runs":1,"facility_id":60003760,"status":"ready","start_date":"2026-12-15T05:00:00Z","end_date":"2026-12-15T05:30:00Z"},
 {"job_id":11,"activity_id":1,"blueprint_id":2,"blueprint_type_id":682,"runs":1,"facility_id":1,"status":"active","start_date":"bad","end_date":"bad"}]`)
	got, err := r.api.Jobs(bg, ch(), tok())
	if err != nil {
		t.Fatal(err)
	}
	if got.SkippedInvalid != 1 || len(got.Rows) != 2 {
		t.Fatalf("got %d rows, skipped %d", len(got.Rows), got.SkippedInvalid)
	}
	first := got.Rows[0]
	if first.JobID != 9 || first.ProductType == nil || *first.ProductType != 165 || first.End-first.Start != 3_600_000 || first.BlueprintItemID != 1 {
		t.Fatalf("first = %+v", first)
	}
	if got.Rows[1].ProductType != nil || got.Rows[1].Status != "ready" {
		t.Fatalf("second = %+v", got.Rows[1])
	}
	if got.Expires == nil {
		t.Fatal("no expiry")
	}
	if !strings.Contains(r.seen[0], "include_completed=false") {
		t.Fatalf("requested %q", r.seen[0])
	}
}

func TestSkillsKeepTheActiveLevel(t *testing.T) {
	r := newRig(t)
	route := fmt.Sprintf("/characters/%d/skills", character)
	r.serve(route, `{"skills":[
 {"skill_id":3380,"active_skill_level":5,"trained_skill_level":5,"skillpoints_in_skill":1},
 {"skill_id":3388,"active_skill_level":2,"trained_skill_level":4,"skillpoints_in_skill":1},
 {"skill_id":1}],"total_sp":3}`)
	got, err := r.api.Skills(bg, ch(), tok())
	if err != nil {
		t.Fatal(err)
	}
	want := []application.SkillObs{{ID: 3380, Level: 5}, {ID: 3388, Level: 2}}
	if !reflect.DeepEqual(got.Rows, want) || got.SkippedInvalid != 1 {
		t.Fatalf("got %+v skipped %d", got.Rows, got.SkippedInvalid)
	}
	r.serve(route, `[]`)
	_, err = r.api.Skills(bg, ch(), tok())
	protocolError(t, err)
}

func TestStandingsBecomeThousandths(t *testing.T) {
	r := newRig(t)
	r.serve(fmt.Sprintf("/characters/%d/standings", character), `[
 {"from_id":500001,"from_type":"faction","standing":5.5},
 {"from_id":1000125,"from_type":"npc_corp","standing":-1.2345},
 {"from_id":1,"from_type":"agent","standing":10},
 {"from_id":2,"from_type":"agent","standing":-0.0},
 {"from_id":3,"from_type":"agent","standing":1.5e0},
 {"from_id":4,"from_type":"agent","standing":10.001},
 {"from_id":5,"from_type":"agent","standing":"5"},
 {"from_id":6,"from_type":"agent"}]`)
	got, err := r.api.Standings(bg, ch(), tok())
	if err != nil {
		t.Fatal(err)
	}
	want := []application.StandingObs{
		{FromID: 500_001, FromType: "faction", StandingMilli: 5500},
		{FromID: 1_000_125, FromType: "npc_corp", StandingMilli: -1235},
		{FromID: 1, FromType: "agent", StandingMilli: 10_000},
		{FromID: 2, FromType: "agent", StandingMilli: 0},
		{FromID: 3, FromType: "agent", StandingMilli: 1500},
	}
	// 10.001 is above 10, a quoted number is not a number, a missing standing is not a row.
	if !reflect.DeepEqual(got.Rows, want) || got.SkippedInvalid != 3 {
		t.Fatalf("got %+v skipped %d", got.Rows, got.SkippedInvalid)
	}
}

func TestCostIndicesBecomePartsPerBillionAndSkipBadRows(t *testing.T) {
	r := newRig(t)
	r.serve("/industry/systems", `[
 {"solar_system_id":30000142,"cost_indices":[{"activity":"reaction","cost_index":0.5},{"activity":"manufacturing","cost_index":0.0357}]},
 {"solar_system_id":30000144,"cost_indices":[{"activity":"copying","cost_index":0.01}]},
 {"solar_system_id":30000145,"cost_indices":[{"activity":"manufacturing","cost_index":-0.1}]},
 {"solar_system_id":30000146,"cost_indices":[{"activity":"manufacturing","cost_index":2.0}]},
 {"solar_system_id":30000147,"cost_indices":[{"activity":"manufacturing","cost_index":1.2e-05}]},
 {"solar_system_id":30000148,"cost_indices":[{"activity":"manufacturing","cost_index":1.0}]}]`)
	got, err := r.api.Systems(bg)
	if err != nil {
		t.Fatal(err)
	}
	want := []application.CostIndex{{SystemID: 30_000_142, ManufacturingPPB: 35_700_000}, {SystemID: 30_000_147, ManufacturingPPB: 12_000},
		{SystemID: 30_000_148, ManufacturingPPB: 1_000_000_000}}
	// A system with no manufacturing index is absent; an impossible index is skipped.
	if !reflect.DeepEqual(got.Rows, want) || got.SkippedInvalid != 2 {
		t.Fatalf("got %+v skipped %d", got.Rows, got.SkippedInvalid)
	}
	if len(r.auth) != 1 || r.auth[0] != "" {
		t.Fatalf("a public list was asked with credentials: %v", r.auth)
	}
}

func TestAnAdjustedPriceThatIsAbsentStaysUnknownNotZero(t *testing.T) {
	r := newRig(t)
	r.serve("/markets/prices", `[
 {"type_id":34,"adjusted_price":5.25,"average_price":5.0},
 {"type_id":35,"average_price":1.0},
 {"type_id":36,"adjusted_price":0.0},
 {"type_id":37,"adjusted_price":null},
 {"type_id":38,"adjusted_price":0.005},
 {"type_id":39,"adjusted_price":-1},
 {"adjusted_price":1}]`)
	got, err := r.api.Prices(bg)
	if err != nil {
		t.Fatal(err)
	}
	want := []application.Price{{Type: 34, Adjusted: u(525)}, {Type: 35}, {Type: 36, Adjusted: u(0)}, {Type: 37}, {Type: 38, Adjusted: u(1)}}
	if !reflect.DeepEqual(got.Rows, want) || got.SkippedInvalid != 2 {
		t.Fatalf("got %+v skipped %d", got.Rows, got.SkippedInvalid)
	}
}

func TestANonArrayBodyIsAProtocolErrorNotAnEmptyList(t *testing.T) {
	r := newRig(t)
	for _, route := range []string{"/industry/systems", "/markets/prices",
		fmt.Sprintf("/characters/%d/industry/jobs", character), fmt.Sprintf("/characters/%d/standings", character),
		fmt.Sprintf("/characters/%d/blueprints?page=1", character)} {
		r.serve(route, `{"error":"nope"}`)
	}
	_, err := r.api.Systems(bg)
	protocolError(t, err)
	_, err = r.api.Prices(bg)
	protocolError(t, err)
	_, err = r.api.Jobs(bg, ch(), tok())
	protocolError(t, err)
	_, err = r.api.Standings(bg, ch(), tok())
	protocolError(t, err)
	_, err = r.api.Blueprints(bg, ch(), tok())
	protocolError(t, err)
}

func TestARefusedTokenIsUnauthorizedAndNeverQuotedBack(t *testing.T) {
	r := newRig(t)
	r.routes[fmt.Sprintf("/characters/%d/industry/jobs", character)] = reply{status: 403, body: `{"error":"token tok-secret-123 refused"}`}
	_, err := r.api.Jobs(bg, ch(), tok())
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "tok-secret") {
		t.Fatalf("the token is in the error: %v", err)
	}
	var e *esi.Error
	if !errors.As(err, &e) || e.Kind != esi.KindUnauthorized {
		t.Fatalf("err = %v", err)
	}
}

func TestExponentsAndRoundingMatchTheRustReference(t *testing.T) {
	// ESI prints numbers in several ways; the same text must give the same result as the Rust
	// reference (crates/platform-eve/src/esi/industry.rs): half up, away from zero, at most 30
	// significant digits and an exponent of at most 60.
	r := newRig(t)
	r.serve("/markets/prices", `[
 {"type_id":1,"adjusted_price":1.2e2},
 {"type_id":2,"adjusted_price":1E+2},
 {"type_id":3,"adjusted_price":123456789012345.67},
 {"type_id":4,"adjusted_price":1e61},
 {"type_id":5,"adjusted_price":0.0049},
 {"type_id":6,"adjusted_price":0.005}]`)
	got, err := r.api.Prices(bg)
	if err != nil {
		t.Fatal(err)
	}
	want := []application.Price{{Type: 1, Adjusted: u(12_000)}, {Type: 2, Adjusted: u(10_000)},
		{Type: 3, Adjusted: u(12_345_678_901_234_567)}, {Type: 5, Adjusted: u(0)}, {Type: 6, Adjusted: u(1)}}
	if !reflect.DeepEqual(got.Rows, want) || got.SkippedInvalid != 1 {
		t.Fatalf("got %+v skipped %d", got.Rows, got.SkippedInvalid)
	}
}
