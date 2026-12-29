package web_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/adapters/web"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/httpserver"
)

const (
	workspace = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tripID    = "cccccccccccccccccccccccccccccccc"
	holdID    = "dddddddddddddddddddddddddddddddd"
	lineID    = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

// auth is a stand-in for the accounts session check: the header names the workspace, and mutating
// requests also need the "X-Test-Csrf: ok" header.
type auth struct{}

func (auth) Read(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	ws, err := id.ParseWorkspace(r.Header.Get("X-Test-Workspace"))
	if err != nil {
		http.Error(w, `{"error":"unauthenticated"}`, http.StatusUnauthorized)
		return actor.Actor{}, false
	}
	return authority.Mint(ws), true
}

func (a auth) Mutate(w http.ResponseWriter, r *http.Request) (actor.Actor, bool) {
	if r.Header.Get("X-Test-Csrf") != "ok" {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return actor.Actor{}, false
	}
	return a.Read(w, r)
}

// console records every call as text and answers with the sample trip, or with err once.
type console struct {
	calls []string
	wss   []string
	err   error
}

func (c *console) answer(a actor.Actor, call string) (application.TripView, error) {
	c.calls = append(c.calls, call)
	c.wss = append(c.wss, a.Workspace().String())
	if err := c.err; err != nil {
		c.err = nil
		return application.TripView{}, err
	}
	return sample(), nil
}

func (c *console) last() string {
	if len(c.calls) == 0 {
		return ""
	}
	return c.calls[len(c.calls)-1]
}

func (c *console) List(_ context.Context, a actor.Actor) ([]application.TripSummary, error) {
	if _, err := c.answer(a, "list"); err != nil {
		return nil, err
	}
	return []application.TripSummary{{ID: tripID, Name: "Jita run", Version: 4, Phase: domain.Allocated, UpdatedAt: 1_765_000_000_000, ToCollect: 70}}, nil
}
func (c *console) Get(_ context.Context, a actor.Actor, trip string) (application.TripView, error) {
	return c.answer(a, "get "+trip)
}
func (c *console) Create(_ context.Context, a actor.Actor, n application.NewTrip) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("create %s|%s|%s", n.Name, n.OriginLabel, n.DestinationLabel))
}
func ptrs(n domain.RouteNote) string {
	f := func(p *uint32) string {
		if p == nil {
			return "nil"
		}
		return fmt.Sprint(*p)
	}
	return f(n.GateJumps) + "/" + f(n.WormholeCrossings)
}
func (c *console) Edit(_ context.Context, a actor.Actor, trip string, v uint64, e application.TripEdit) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("edit %s %d %s|%s|%s out %s in %s", trip, v, e.Name, e.OriginLabel, e.DestinationLabel, ptrs(e.Outbound), ptrs(e.Inbound)))
}
func (c *console) AddHold(_ context.Context, a actor.Actor, trip string, v uint64, h application.HoldSpec) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("add_hold %s %d %s %d %v %v", trip, v, h.Name, h.CapacityMicroM3, h.Specialised, h.Accepted))
}
func (c *console) RemoveHold(_ context.Context, a actor.Actor, trip string, v uint64, hold string) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("remove_hold %s %d %s", trip, v, hold))
}
func (c *console) ReportExit(_ context.Context, a actor.Actor, trip string, v uint64, r application.ExitReport) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("report_exit %s %d %s %s", trip, v, r.Label, r.Kind))
}
func (c *console) AddLine(_ context.Context, a actor.Actor, trip string, v uint64, l application.NewLine) (application.TripView, error) {
	src := "none"
	if l.Source != nil {
		src = l.Source.Source.String() + "@" + fmt.Sprint(l.Source.LocationID)
	}
	limit := "nil"
	if l.ValueLimitHundredths != nil {
		limit = fmt.Sprint(*l.ValueLimitHundredths)
	}
	return c.answer(a, fmt.Sprintf("add_line %s %d %s %s %d %d %s %q %s", trip, v, l.Leg, l.HoldID, l.TypeID, l.Quantity, src, l.RequirementRef, limit))
}
func (c *console) RemoveLine(_ context.Context, a actor.Actor, trip string, v uint64, line string) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("remove_line %s %d %s", trip, v, line))
}
func (c *console) Allocate(_ context.Context, a actor.Actor, trip string, v uint64) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("allocate %s %d", trip, v))
}
func (c *console) Cancel(_ context.Context, a actor.Actor, trip string, v uint64) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("cancel %s %d", trip, v))
}
func (c *console) Suggestions(_ context.Context, a actor.Actor, trip string) ([]application.Suggestion, error) {
	if _, err := c.answer(a, "suggestions "+trip); err != nil {
		return nil, err
	}
	name, place, fits := "Tritanium", "Home", uint64(40)
	return []application.Suggestion{{Group: inventory.GroupKey{Source: inventory.ManualSource(), LocationID: 60_003_760, TypeID: 34},
		TypeName: &name, LocationLabel: &place, Available: 60, Fits: &fits}}, nil
}
func (c *console) Collect(_ context.Context, a actor.Actor, line string, e, t uint64, ch application.Channel) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("collect %s %d %d %s", line, e, t, ch))
}
func (c *console) Deliver(_ context.Context, a actor.Actor, line string, e, t uint64, ch application.Channel) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("deliver %s %d %d %s", line, e, t, ch))
}
func (c *console) Resolve(_ context.Context, a actor.Actor, line string, e, t uint64, lost bool, ch application.Channel) (application.TripView, error) {
	return c.answer(a, fmt.Sprintf("resolve %s %d %d %v %s", line, e, t, lost, ch))
}

func sample() application.TripView {
	nine, name, limit := uint32(9), "Tritanium", int64(1_500_000)
	g := inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(2_112_625_428)), LocationID: 60_003_760, TypeID: 34}
	return application.TripView{ID: tripID, Name: "Jita run", Version: 4, Phase: domain.PartiallyPickedUp, CustodyOpen: true,
		OriginLabel: "Jita", DestinationLabel: "Home", Outbound: domain.RouteNote{GateJumps: &nine},
		Exit:  &application.ExitView{Label: "J123456", Kind: application.ExitWormhole, ReportedAt: 1_765_000_000_000, State: domain.Stale},
		Holds: []application.HoldView{{ID: holdID, Name: "Bay", CapacityMicroM3: 5_000_000_000, Specialised: true, Accepted: []id.Type{25268}, UsedOutboundMicroM3: 500_000}},
		Lines: []application.LineView{
			{ID: lineID, Leg: domain.Outbound, TypeID: 34, TypeName: &name, Quantity: 50, HoldID: holdID, LoadedVolumeMicroM3: 500_000,
				Source: &g, RequirementRef: "manual", Allocated: true, Collected: 50, Delivered: 10},
			{ID: "11111111111111111111111111111111", Leg: domain.Return, TypeID: 34, Quantity: 20, HoldID: holdID, LoadedVolumeMicroM3: 200_000,
				RequirementRef: "build A", ValueLimitHundredths: &limit, Allocated: true},
		},
		History:         []application.CustodyEvent{{At: 1_765_000_001_000, Kind: application.EventCollected, TypeID: 34, Quantity: 50, TotalAfter: 50, Channel: application.Discord}},
		DispatchEnabled: true}
}

var _ = clock.Millis(0)

func newHandler(t *testing.T, c *console) http.Handler {
	t.Helper()
	h, err := httpserver.Build(httpserver.Ops{}, web.New(auth{}, c).Mounts()...)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, method, path, body string, signedIn, csrf bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if signedIn {
		r.Header.Set("X-Test-Workspace", workspace)
	}
	if csrf {
		r.Header.Set("X-Test-Csrf", "ok")
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func body(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, rec.Body.String())
	}
	return out
}

func TestCubicMetresParseExactlyOrNotAtAll(t *testing.T) {
	for in, want := range map[string]uint64{"1234.5": 1_234_500_000, "10": 10_000_000, "0.000001": 1, "0.5": 500_000, "1234.": 1_234_000_000} {
		if got, ok := web.ParseM3(in); !ok || got != want {
			t.Errorf("%q: %d %v want %d", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", ".5", "-1", "+1", "1e3", "1.0000001", "1,5", "abc", "1234567890123456", "1.5.5", "99999999999999", " 1"} {
		if got, ok := web.ParseM3(bad); ok {
			t.Errorf("%q parsed as %d", bad, got)
		}
	}
}

func TestTripsNeedASessionAndAChangeNeedsTheAntiForgeryToken(t *testing.T) {
	c := &console{}
	h := newHandler(t, c)
	if rec := do(h, "GET", "/api/v1/trips", "", false, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("read without a session: %d", rec.Code)
	}
	for _, rt := range []struct{ method, path, body string }{
		{"POST", "/api/v1/trips", `{"name":"a","origin":"b","destination":"c"}`},
		{"PUT", "/api/v1/trips/" + tripID, `{"version":1,"name":"a","origin":"b","destination":"c"}`},
		{"POST", "/api/v1/trips/" + tripID + "/allocate", `{"version":1}`},
		{"DELETE", "/api/v1/trips/" + tripID + "/lines/" + lineID + "?version=1", ""},
		{"POST", "/api/v1/trip-lines/" + lineID + "/collect", `{"expected":0,"target":1}`},
	} {
		if rec := do(h, rt.method, rt.path, rt.body, true, false); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s without the token: %d", rt.method, rt.path, rec.Code)
		}
		if rec := do(h, rt.method, rt.path, rt.body, false, true); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session: %d", rt.method, rt.path, rec.Code)
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("a refused request reached the console: %v", c.calls)
	}
}

func TestTheTripJSONCarriesEveryUnitAndHidesNothingAsZero(t *testing.T) {
	c := &console{}
	rec := do(newHandler(t, c), "GET", "/api/v1/trips/"+tripID, "", true, false)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	if c.wss[0] != workspace {
		t.Fatalf("the workspace must come from the session: %v", c.wss)
	}
	got := body(t, rec)
	for k, want := range map[string]any{"id": tripID, "version": float64(4), "phase": "partially_picked_up", "custody_open": true,
		"origin": "Jita", "destination": "Home", "dispatch_enabled": true} {
		if got[k] != want {
			t.Errorf("%s = %v, want %v", k, got[k], want)
		}
	}
	if o := got["outbound"].(map[string]any); o["gate_jumps"] != float64(9) || o["wormhole_crossings"] != nil {
		t.Errorf("outbound = %v", o)
	}
	exit := got["exit"].(map[string]any)
	if exit["state"] != "stale" || exit["kind"] != "wormhole" || exit["reported_at_unix_ms"] != "1765000000000" {
		t.Errorf("exit = %v", exit)
	}
	hold := got["holds"].([]any)[0].(map[string]any)
	if hold["capacity_micro_m3"] != "5000000000" || hold["used_outbound_micro_m3"] != "500000" || hold["used_return_micro_m3"] != "0" {
		t.Errorf("hold = %v", hold)
	}
	if acc := hold["accepted"].([]any); len(acc) != 1 || acc[0] != float64(25268) {
		t.Errorf("accepted = %v", hold["accepted"])
	}
	out := got["lines"].([]any)[0].(map[string]any)
	src := out["source"].(map[string]any)
	if out["leg"] != "outbound" || out["in_custody"] != float64(40) || out["loaded_volume_micro_m3"] != "500000" ||
		out["type_name"] != "Tritanium" || src["kind"] != "character" || src["character_id"] != "2112625428" || src["location_id"] != "60003760" {
		t.Errorf("outbound line = %v", out)
	}
	back := got["lines"].([]any)[1].(map[string]any)
	if back["source"] != nil || back["type_name"] != nil || back["value_limit_hundredths"] != "1500000" || back["in_custody"] != float64(0) {
		t.Errorf("return line = %v", back)
	}
	ev := got["history"].([]any)[0].(map[string]any)
	if ev["at_unix_ms"] != "1765000001000" || ev["kind"] != "collected" || ev["channel"] != "discord" || ev["total_after"] != float64(50) {
		t.Errorf("event = %v", ev)
	}
}

func TestAnUnspecialisedHoldShowsNullAndEmptyListsAreNeverNull(t *testing.T) {
	c := &console{}
	h := newHandler(t, c)
	rec := do(h, "GET", "/api/v1/trips", "", true, false)
	list := body(t, rec)["trips"].([]any)[0].(map[string]any)
	if list["updated_at_unix_ms"] != "1765000000000" || list["to_collect"] != float64(70) || list["in_custody"] != float64(0) || list["phase"] != "allocated" {
		t.Fatalf("list item = %v", list)
	}
}

func TestEveryChangePassesTheParsedValuesToTheConsole(t *testing.T) {
	for _, tc := range []struct{ method, path, body, want string }{
		{"POST", "/api/v1/trips", `{"name":"Run","origin":"Jita","destination":"Home"}`, "create Run|Jita|Home"},
		{"PUT", "/api/v1/trips/" + tripID, `{"version":3,"name":"Run","origin":"Jita","destination":"Home","outbound":{"gate_jumps":9},"inbound":{"wormhole_crossings":2}}`,
			"edit " + tripID + " 3 Run|Jita|Home out 9/nil in nil/2"},
		{"PUT", "/api/v1/trips/" + tripID, `{"version":3,"name":"Run","origin":"Jita","destination":"Home"}`,
			"edit " + tripID + " 3 Run|Jita|Home out nil/nil in nil/nil"},
		{"POST", "/api/v1/trips/" + tripID + "/holds", `{"version":3,"name":"Bay","capacity_m3":"5000.5","accepted":[34,35]}`,
			"add_hold " + tripID + " 3 Bay 5000500000 true [34 35]"},
		{"POST", "/api/v1/trips/" + tripID + "/holds", `{"version":3,"name":"Bay","capacity_m3":"1"}`,
			"add_hold " + tripID + " 3 Bay 1000000 false []"},
		{"POST", "/api/v1/trips/" + tripID + "/holds", `{"version":3,"name":"Bay","capacity_m3":"1","accepted":[]}`,
			"add_hold " + tripID + " 3 Bay 1000000 true []"},
		{"DELETE", "/api/v1/trips/" + tripID + "/holds/" + holdID + "?version=5", "", "remove_hold " + tripID + " 5 " + holdID},
		{"PUT", "/api/v1/trips/" + tripID + "/exit", `{"version":3,"label":"J123456","kind":"wormhole"}`, "report_exit " + tripID + " 3 J123456 wormhole"},
		{"POST", "/api/v1/trips/" + tripID + "/lines",
			`{"version":3,"leg":"outbound","hold_id":"` + holdID + `","type_id":34,"quantity":50,"source":{"kind":"character","character_id":"2112625428","location_id":"60003760"},"requirement_ref":"build A","value_limit_hundredths":"1500000"}`,
			"add_line " + tripID + " 3 outbound " + holdID + " 34 50 character:2112625428@60003760 \"build A\" 1500000"},
		{"POST", "/api/v1/trips/" + tripID + "/lines",
			`{"version":3,"leg":"outbound","hold_id":"` + holdID + `","type_id":34,"quantity":5,"source":{"kind":"manual","location_id":"7"}}`,
			"add_line " + tripID + " 3 outbound " + holdID + " 34 5 manual@7 \"\" nil"},
		{"POST", "/api/v1/trips/" + tripID + "/lines", `{"version":3,"leg":"return","hold_id":"` + holdID + `","type_id":34,"quantity":5}`,
			"add_line " + tripID + " 3 return " + holdID + " 34 5 none \"\" nil"},
		{"DELETE", "/api/v1/trips/" + tripID + "/lines/" + lineID + "?version=6", "", "remove_line " + tripID + " 6 " + lineID},
		{"POST", "/api/v1/trips/" + tripID + "/allocate", `{"version":7}`, "allocate " + tripID + " 7"},
		{"POST", "/api/v1/trips/" + tripID + "/cancel", `{"version":8}`, "cancel " + tripID + " 8"},
		{"POST", "/api/v1/trip-lines/" + lineID + "/collect", `{"expected":0,"target":50}`, "collect " + lineID + " 0 50 web"},
		{"POST", "/api/v1/trip-lines/" + lineID + "/deliver", `{"expected":10,"target":30}`, "deliver " + lineID + " 10 30 web"},
		{"POST", "/api/v1/trip-lines/" + lineID + "/resolve", `{"expected":0,"target":4,"lost":true}`, "resolve " + lineID + " 0 4 true web"},
		{"POST", "/api/v1/trip-lines/" + lineID + "/resolve", `{"expected":0,"target":4}`, "resolve " + lineID + " 0 4 false web"},
	} {
		c := &console{}
		rec := do(newHandler(t, c), tc.method, tc.path, tc.body, true, true)
		if rec.Code != http.StatusOK {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body)
			continue
		}
		if c.last() != tc.want {
			t.Errorf("%s %s\n got %s\nwant %s", tc.method, tc.path, c.last(), tc.want)
		}
		if body(t, rec)["id"] != tripID {
			t.Errorf("%s %s answered %s", tc.method, tc.path, rec.Body)
		}
	}
}

func TestMalformedRequestsAndIdsNeverReachTheConsole(t *testing.T) {
	c := &console{}
	h := newHandler(t, c)
	hold := `"hold_id":"` + holdID + `"`
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/api/v1/trips/NOT-AN-ID", "", 404},
		{"GET", "/api/v1/trips/" + strings.ToUpper(tripID), "", 404},
		{"GET", "/api/v1/trips/" + tripID + "/suggestions/x", "", 404},
		{"DELETE", "/api/v1/trips/" + tripID + "/holds/bad?version=1", "", 404},
		{"DELETE", "/api/v1/trips/" + tripID + "/holds/" + holdID, "", 400},
		{"DELETE", "/api/v1/trips/" + tripID + "/lines/" + lineID + "?version=-1", "", 400},
		{"POST", "/api/v1/trip-lines/bad/collect", `{"expected":0,"target":1}`, 404},
		{"POST", "/api/v1/trips", `not json`, 400},
		{"POST", "/api/v1/trips", `{"name":"a","origin":"b"}`, 400},
		{"POST", "/api/v1/trips", `{"name":"a","origin":"b","destination":"c","extra":1}`, 400},
		{"POST", "/api/v1/trips", `{"name":"a","origin":"b","destination":"c"} {}`, 400},
		{"PUT", "/api/v1/trips/" + tripID, `{"name":"a","origin":"b","destination":"c"}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/holds", `{"version":1,"name":"a","capacity_m3":"1e3"}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/holds", `{"version":1,"name":"a","capacity_m3":"1","accepted":[-1]}`, 400},
		{"PUT", "/api/v1/trips/" + tripID + "/exit", `{"version":1,"label":"x","kind":"stargate"}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/lines", `{"version":1,"leg":"sideways",` + hold + `,"type_id":34,"quantity":1}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/lines", `{"version":1,"leg":"return",` + hold + `,"type_id":34,"quantity":-1}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/lines", `{"version":1,"leg":"outbound",` + hold + `,"type_id":34,"quantity":1,"source":{"kind":"manual","character_id":"5","location_id":"1"}}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/lines", `{"version":1,"leg":"outbound",` + hold + `,"type_id":34,"quantity":1,"source":{"kind":"character","location_id":"1"}}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/lines", `{"version":1,"leg":"outbound",` + hold + `,"type_id":34,"quantity":1,"source":{"kind":"manual","location_id":"x"}}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/lines", `{"version":1,"leg":"return",` + hold + `,"type_id":34,"quantity":1,"value_limit_hundredths":"1.5"}`, 400},
		{"POST", "/api/v1/trips/" + tripID + "/lines", `{"version":1,"leg":"return","hold_id":"nope","type_id":34,"quantity":1}`, 404},
		{"POST", "/api/v1/trips/" + tripID + "/allocate", `{}`, 400},
		{"POST", "/api/v1/trip-lines/" + lineID + "/deliver", `{"expected":0}`, 400},
		{"POST", "/api/v1/trip-lines/" + lineID + "/deliver", `{"expected":0,"target":-3}`, 400},
	} {
		rec := do(h, tc.method, tc.path, tc.body, true, true)
		if rec.Code != tc.status {
			t.Errorf("%s %s %s: %d %s, want %d", tc.method, tc.path, tc.body, rec.Code, rec.Body, tc.status)
		}
	}
	if len(c.calls) != 0 {
		t.Fatalf("malformed requests reached the console: %v", c.calls)
	}
}

func TestSuggestionsAreAPlainRead(t *testing.T) {
	c := &console{}
	rec := do(newHandler(t, c), "GET", "/api/v1/trips/"+tripID+"/suggestions", "", true, false)
	if rec.Code != http.StatusOK || c.last() != "suggestions "+tripID {
		t.Fatalf("%d %s %q", rec.Code, rec.Body, c.last())
	}
	s := body(t, rec)["suggestions"].([]any)[0].(map[string]any)
	for k, want := range map[string]any{"source": "manual", "character_id": nil, "location_id": "60003760", "type_id": float64(34),
		"type_name": "Tritanium", "location_label": "Home", "available": float64(60), "fits": float64(40)} {
		if s[k] != want {
			t.Errorf("%s = %v, want %v", k, s[k], want)
		}
	}
}

func TestFailuresMapToStableCodesWithoutInternals(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		want   map[string]any
	}{
		{application.ErrNotFound, 404, map[string]any{"error": "not_found"}},
		{application.ErrConflict, 409, map[string]any{"error": "conflict"}},
		{application.ErrPaused, 409, map[string]any{"error": "paused"}},
		{application.ErrUnavailable, 503, map[string]any{"error": "unavailable"}},
		{application.Unavailable(errors.New("dial tcp 10.0.0.7: refused")), 503, map[string]any{"error": "unavailable"}},
		{errors.New("pq: relation logistics_trips does not exist"), 503, map[string]any{"error": "unavailable"}},
		{application.Invalid("Enter a quantity of at least 1."), 400, map[string]any{"error": "rejected", "message": "Enter a quantity of at least 1."}},
		{application.Blocked("This trip is cancelled."), 422, map[string]any{"error": "blocked", "message": "This trip is cancelled."}},
		{&application.DoesNotFit{Fits: 40}, 422, map[string]any{"error": "does_not_fit", "fits": float64(40)}},
		{&application.Insufficient{Available: 3}, 422, map[string]any{"error": "insufficient", "available": float64(3)}},
	} {
		c := &console{err: tc.err}
		rec := do(newHandler(t, c), "POST", "/api/v1/trips/"+tripID+"/allocate", `{"version":1}`, true, true)
		got := body(t, rec)
		if rec.Code != tc.status || fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%v: %d %v, want %d %v", tc.err, rec.Code, got, tc.status, tc.want)
		}
		if strings.Contains(rec.Body.String(), "10.0.0.7") || strings.Contains(rec.Body.String(), "logistics_trips") {
			t.Errorf("%v leaked an internal: %s", tc.err, rec.Body)
		}
	}
}

func TestWithTheModuleOffTheRoutesDoNotExist(t *testing.T) {
	h, err := httpserver.Build(httpserver.Ops{})
	if err != nil {
		t.Fatal(err)
	}
	if rec := do(h, "GET", "/api/v1/trips", "", true, false); rec.Code != http.StatusNotFound {
		t.Fatalf("%d", rec.Code)
	}
}
