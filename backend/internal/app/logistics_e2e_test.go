package app_test

// The logistics module through the real process, with the real inventory and contracts modules
// switched on beside it: trips are planned and allocated in the browser, goods are collected and
// delivered in the browser and in Discord, and the whole account is deleted. Reservations go
// through the real inventory service, never a fake.

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const pyeriteType = 35

var logisticsTables = []string{"logistics_trips", "logistics_holds", "logistics_hold_types", "logistics_lines", "logistics_events", "logistics_pending_releases"}

// newTripWorld is the app with trips, inventory (with reservations) and contracts on, and one
// extra type so volumes differ.
func newTripWorld(t *testing.T, overrides ...string) invWorld {
	t.Helper()
	w := newInvWorld(t, append([]string{"LOGISTICS__ENABLED", "true", "CONTRACTS__ENABLED", "true"}, overrides...)...)
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES
		($1, 'Pyerite', 'pyerite', 1, 20000, 4)`, pyeriteType)
	return w
}

type tripLine struct {
	ID        string `json:"id"`
	Leg       string `json:"leg"`
	TypeID    uint32 `json:"type_id"`
	Quantity  uint64 `json:"quantity"`
	Allocated bool   `json:"allocated"`
	Collected uint64 `json:"collected"`
	Delivered uint64 `json:"delivered"`
	Returned  uint64 `json:"returned"`
	Lost      uint64 `json:"lost"`
	InCustody uint64 `json:"in_custody"`
}

type tripView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     uint64 `json:"version"`
	Phase       string `json:"phase"`
	CustodyOpen bool   `json:"custody_open"`
	Holds       []struct {
		ID                string `json:"id"`
		UsedOutboundMicro string `json:"used_outbound_micro_m3"`
		UsedReturnMicro   string `json:"used_return_micro_m3"`
	} `json:"holds"`
	Lines   []tripLine `json:"lines"`
	History []struct {
		Kind    string `json:"kind"`
		Channel string `json:"channel"`
	} `json:"history"`
}

func (v tripView) line(leg string) tripLine {
	for _, l := range v.Lines {
		if l.Leg == leg {
			return l
		}
	}
	return tripLine{}
}

// trip runs one trip request as a signed-in browser and decodes the view of a success.
func (w invWorld) trip(t *testing.T, u user, method, path, reqBody string, wantStatus int) tripView {
	t.Helper()
	status, raw := w.send(t, method, path, reqBody, u)
	if status != wantStatus {
		t.Fatalf("%s %s: %d %s, want %d", method, path, status, raw, wantStatus)
	}
	var v tripView
	if wantStatus == 200 {
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return v
}

func (w invWorld) manualStock(t *testing.T, u user, qty uint64) {
	t.Helper()
	body := fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":%d}`, jitaStation, tritaniumType, qty)
	if status, raw := w.send(t, "POST", "/api/v1/stock/manual", body, u); status != 200 {
		t.Fatalf("manual stock: %d %s", status, raw)
	}
}

const manualSource = `{"kind":"manual","location_id":"60003760"}`

func line(trip tripView, hold, leg string, typ uint32, qty uint64, source, ref string) string {
	s := ""
	if source != "" {
		s = `,"source":` + source
	}
	r := ""
	if ref != "" {
		r = `,"requirement_ref":"` + ref + `"`
	}
	return fmt.Sprintf(`{"version":%d,"leg":%q,"hold_id":%q,"type_id":%d,"quantity":%d%s%s}`, trip.Version, leg, hold, typ, qty, s, r)
}

func (w invWorld) reserved(t *testing.T, ws string) int {
	return w.count(t, `SELECT COALESCE(SUM(quantity), 0) FROM inventory_reservations WHERE workspace_id = $1 AND state = 'active'`, ws)
}

func (w invWorld) tripRows(t *testing.T, ws string) int {
	t.Helper()
	n := 0
	for _, tbl := range logisticsTables {
		switch tbl {
		case "logistics_hold_types":
			n += w.count(t, `SELECT COUNT(*) FROM logistics_hold_types ht JOIN logistics_holds h USING (hold_id) WHERE h.workspace_id = $1`, ws)
		default:
			n += w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", ws)
		}
	}
	return n
}

// A hold of ten cubic metres, an outbound line of Tritanium from manual stock and a return line
// that planning would own: the whole journey, both legs, in the browser, with idempotent repeats.
func TestATripGoesFromDraftToReconciledThroughRealReservationsAndBothLegs(t *testing.T) {
	w := newTripWorld(t)
	a := w.signIn(t, pilot(90000101, "Alpha"))
	w.manualStock(t, a, 1000)

	v := w.trip(t, a, "POST", "/api/v1/trips", `{"name":"Jita run","origin":"Jita","destination":"Home"}`, 200)
	if v.Phase != "draft" || v.Version == 0 || len(v.ID) != 32 {
		t.Fatalf("new trip: %+v", v)
	}
	path := "/api/v1/trips/" + v.ID
	v = w.trip(t, a, "POST", path+"/holds", fmt.Sprintf(`{"version":%d,"name":"Hauler","capacity_m3":"10"}`, v.Version), 200)
	hold := v.Holds[0].ID

	// Capacity is per leg: 600 units are 6 m3, and 500 more would be 11.
	v = w.trip(t, a, "POST", path+"/lines", line(v, hold, "outbound", tritaniumType, 600, manualSource, ""), 200)
	if status, raw := w.send(t, "POST", path+"/lines", line(v, hold, "outbound", tritaniumType, 500, manualSource, ""), a); status != 422 || !strings.Contains(raw, "does_not_fit") {
		t.Fatalf("over capacity: %d %s", status, raw)
	}
	v = w.trip(t, a, "POST", path+"/lines", line(v, hold, "return", tritaniumType, 100, "", "plan:abc:1"), 200)
	if got := v.Holds[0]; got.UsedOutboundMicro != "6000000" || got.UsedReturnMicro != "1000000" {
		t.Fatalf("hold usage per leg: %+v", got)
	}

	// Allocation reserves the outbound line in the real inventory.
	v = w.trip(t, a, "POST", path+"/allocate", fmt.Sprintf(`{"version":%d}`, v.Version), 200)
	if v.Phase != "allocated" || !v.line("outbound").Allocated {
		t.Fatalf("after allocate: %+v", v)
	}
	if n := w.reserved(t, a.workspace); n != 600 {
		t.Fatalf("%d units reserved in inventory, want 600", n)
	}
	if l, ok := w.stock(t, a).line("manual", tritaniumType); !ok || l.Reserved != 600 || l.Available != 400 {
		t.Fatalf("stock after allocation: %+v %v", l, ok)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1 AND owner_ref LIKE $2`, a.workspace, "trip:"+v.ID+":line:%"); n != 1 {
		t.Fatalf("reservation is not owned by the trip line: %d", n)
	}
	// Allocating again changes nothing.
	again := w.trip(t, a, "POST", path+"/allocate", fmt.Sprintf(`{"version":%d}`, v.Version), 200)
	if n := w.reserved(t, a.workspace); n != 600 || again.Phase != "allocated" {
		t.Fatalf("second allocate: reserved %d, phase %s", n, again.Phase)
	}

	out, ret := v.line("outbound"), v.line("return")
	// Pick up at the origin: the reservation turns into custody and the stock leaves inventory.
	v = w.trip(t, a, "POST", "/api/v1/trip-lines/"+out.ID+"/collect", `{"expected":0,"target":600}`, 200)
	if got := v.line("outbound"); got.Collected != 600 || got.InCustody != 600 || !v.CustodyOpen || v.Phase != "partially_picked_up" {
		t.Fatalf("after collecting: %+v phase %s", got, v.Phase)
	}
	if n := w.reserved(t, a.workspace); n != 0 {
		t.Fatalf("%d units still reserved after the pickup consumed them", n)
	}
	// The consumed hold keeps counting against the group until the stock is counted again.
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1 AND state = 'consumed' AND quantity = 600`, a.workspace); n != 1 {
		t.Fatalf("%d consumed reservations, want 1", n)
	}
	if l, ok := w.stock(t, a).line("manual", tritaniumType); !ok || l.Reserved != 600 || l.Available != 400 {
		t.Fatalf("stock after pickup: %+v %v", l, ok)
	}
	v = w.trip(t, a, "POST", "/api/v1/trip-lines/"+ret.ID+"/collect", `{"expected":0,"target":100}`, 200)
	if v.Phase != "in_transit" {
		t.Fatalf("both legs collected: phase %s", v.Phase)
	}

	// Partial delivery, repeated as a no-op, and a stale step refused.
	v = w.trip(t, a, "POST", "/api/v1/trip-lines/"+out.ID+"/deliver", `{"expected":0,"target":250}`, 200)
	if got := v.line("outbound"); got.Delivered != 250 || got.InCustody != 350 || v.Phase != "partially_delivered" {
		t.Fatalf("partial delivery: %+v phase %s", got, v.Phase)
	}
	v = w.trip(t, a, "POST", "/api/v1/trip-lines/"+out.ID+"/deliver", `{"expected":0,"target":250}`, 200)
	if got := v.line("outbound"); got.Delivered != 250 {
		t.Fatalf("repeated delivery: %+v", got)
	}
	if status, _ := w.send(t, "POST", "/api/v1/trip-lines/"+out.ID+"/deliver", `{"expected":0,"target":300}`, a); status != 409 {
		t.Fatalf("stale delivery: %d, want 409", status)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM logistics_events WHERE trip_id = $1 AND kind = 'delivered'`, v.ID); n != 1 {
		t.Fatalf("%d delivered events after an idempotent repeat, want 1", n)
	}

	// Planning's read-only reference: what was delivered of the return line so far.
	act := actors.For(t, a.workspace)
	delivered, err := w.r.Logistics().Delivered(context.Background(), act, "plan:abc")
	if err != nil || len(delivered) != 1 || delivered[0].Delivered != 0 || delivered[0].Planned != 100 {
		t.Fatalf("planning reference before delivery: %+v %v", delivered, err)
	}

	// The rest: outbound is delivered, the return line comes back, nothing is in custody.
	w.trip(t, a, "POST", "/api/v1/trip-lines/"+out.ID+"/deliver", `{"expected":250,"target":600}`, 200)
	v = w.trip(t, a, "POST", "/api/v1/trip-lines/"+ret.ID+"/deliver", `{"expected":0,"target":100}`, 200)
	if v.Phase != "reconciled" || v.CustodyOpen {
		t.Fatalf("end of the journey: phase %s custody %v", v.Phase, v.CustodyOpen)
	}
	if delivered, err = w.r.Logistics().Delivered(context.Background(), act, "plan:abc"); err != nil || len(delivered) != 1 || delivered[0].Delivered != 100 {
		t.Fatalf("planning reference after delivery: %+v %v", delivered, err)
	}
	if got := w.trip(t, a, "GET", path, "", 200); got.Phase != "reconciled" || len(got.History) == 0 {
		t.Fatalf("read back: %+v", got)
	}
}

// Cancelling gives uncollected reservations back and leaves collected goods in custody.
func TestCancellingATripReleasesWhatWasNotCollectedAndKeepsWhatIsInCustody(t *testing.T) {
	w := newTripWorld(t)
	a := w.signIn(t, pilot(90000111, "Alpha"))
	w.manualStock(t, a, 1000)
	v := w.trip(t, a, "POST", "/api/v1/trips", `{"name":"Run","origin":"A","destination":"B"}`, 200)
	path := "/api/v1/trips/" + v.ID
	v = w.trip(t, a, "POST", path+"/holds", fmt.Sprintf(`{"version":%d,"name":"Hold","capacity_m3":"50"}`, v.Version), 200)
	hold := v.Holds[0].ID
	v = w.trip(t, a, "POST", path+"/lines", line(v, hold, "outbound", tritaniumType, 300, manualSource, ""), 200)
	v = w.trip(t, a, "POST", path+"/lines", line(v, hold, "outbound", tritaniumType, 200, manualSource, ""), 200)
	v = w.trip(t, a, "POST", path+"/allocate", fmt.Sprintf(`{"version":%d}`, v.Version), 200)
	if n := w.reserved(t, a.workspace); n != 500 {
		t.Fatalf("reserved %d, want 500", n)
	}
	first := v.Lines[0]
	w.trip(t, a, "POST", "/api/v1/trip-lines/"+first.ID+"/collect", fmt.Sprintf(`{"expected":0,"target":%d}`, first.Quantity), 200)
	v = w.trip(t, a, "GET", path, "", 200)
	v = w.trip(t, a, "POST", path+"/cancel", fmt.Sprintf(`{"version":%d}`, v.Version), 200)
	if v.Phase != "cancelled" || !v.CustodyOpen {
		t.Fatalf("cancelled with goods out: phase %s custody %v", v.Phase, v.CustodyOpen)
	}
	if n := w.reserved(t, a.workspace); n != 0 {
		t.Fatalf("%d units still reserved after cancel", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM logistics_pending_releases WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d releases stay queued after a successful cancel", n)
	}
	// What was collected can still be delivered.
	w.trip(t, a, "POST", "/api/v1/trip-lines/"+first.ID+"/deliver", fmt.Sprintf(`{"expected":0,"target":%d}`, first.Quantity), 200)
}

// A release the last process did not finish is queued in the same transaction that changed the
// line, and the next start completes it with the real inventory.
func TestAReleaseALostProcessLeftPendingIsFinishedAtTheNextRecovery(t *testing.T) {
	w := newTripWorld(t)
	a := w.signIn(t, pilot(90000121, "Alpha"))
	w.manualStock(t, a, 100)
	v := w.trip(t, a, "POST", "/api/v1/trips", `{"name":"Run","origin":"A","destination":"B"}`, 200)
	path := "/api/v1/trips/" + v.ID
	v = w.trip(t, a, "POST", path+"/holds", fmt.Sprintf(`{"version":%d,"name":"Hold","capacity_m3":"5"}`, v.Version), 200)
	v = w.trip(t, a, "POST", path+"/lines", line(v, v.Holds[0].ID, "outbound", tritaniumType, 100, manualSource, ""), 200)
	v = w.trip(t, a, "POST", path+"/allocate", fmt.Sprintf(`{"version":%d}`, v.Version), 200)
	if n := w.reserved(t, a.workspace); n != 100 {
		t.Fatalf("reserved %d", n)
	}

	// The crash: the line no longer points at its reservation, the release is queued, and the
	// inventory still holds the units.
	var reservation string
	if err := w.conn.QueryRow(context.Background(), `SELECT reservation_id FROM logistics_lines WHERE trip_id = $1`, v.ID).Scan(&reservation); err != nil || reservation == "" {
		t.Fatalf("reservation of the line: %q %v", reservation, err)
	}
	w.sql(t, `UPDATE logistics_lines SET reservation_id = NULL WHERE trip_id = $1`, v.ID)
	w.sql(t, `INSERT INTO logistics_pending_releases (workspace_id, reservation_id) VALUES ($1, $2)`, a.workspace, reservation)

	if err := w.r.Logistics().RecoverPendingReleases(context.Background()); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	if n := w.reserved(t, a.workspace); n != 0 {
		t.Fatalf("%d units still reserved after recovery", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM logistics_pending_releases`); n != 0 {
		t.Fatalf("%d pending releases left", n)
	}
	// Running it again finds nothing and is not an error.
	if err := w.r.Logistics().RecoverPendingReleases(context.Background()); err != nil {
		t.Fatalf("second recovery: %v", err)
	}
}

var tripButton = regexp.MustCompile(`trip:[cd]:[0-9a-f]{32}:\d+:\d+`)

// /eve-trips lists what is outstanding; its buttons confirm steps through the same use cases and
// answer a repeated or foreign press without changing anything.
func TestTheTripsCommandCollectsAndDeliversThroughButtonsAndRefusesAForeignUser(t *testing.T) {
	w := newTripWorld(t)
	a := w.signIn(t, pilot(90000131, "Alpha"))
	b := w.signIn(t, pilot(90000132, "Bravo"))
	w.manualStock(t, a, 500)
	w.discordLink(t, "3001", a.pilot)
	w.discordLink(t, "3002", b.pilot)

	if text := w.command(t, "3001", "eve-trips"); strings.Contains(text, "Jita run") {
		t.Fatalf("no trip yet: %q", text)
	}
	v := w.trip(t, a, "POST", "/api/v1/trips", `{"name":"Jita run","origin":"Jita","destination":"Home"}`, 200)
	path := "/api/v1/trips/" + v.ID
	v = w.trip(t, a, "POST", path+"/holds", fmt.Sprintf(`{"version":%d,"name":"Hold","capacity_m3":"10"}`, v.Version), 200)
	v = w.trip(t, a, "POST", path+"/lines", line(v, v.Holds[0].ID, "outbound", tritaniumType, 400, manualSource, ""), 200)
	v = w.trip(t, a, "POST", path+"/allocate", fmt.Sprintf(`{"version":%d}`, v.Version), 200)

	_, reply, text := w.interact(t, `{"type":2,"data":{"name":"eve-trips"},"user":{"id":"3001"}}`)
	if !strings.Contains(text, "Jita run") {
		t.Fatalf("/eve-trips does not show the trip: %q", text)
	}
	raw, _ := json.Marshal(reply)
	collect := tripButton.FindString(string(raw))
	if !strings.HasPrefix(collect, "trip:c:") {
		t.Fatalf("no collect button in %s", raw)
	}

	// Another user's press of the same id finds no line.
	if text := w.press(t, "3002", collect); strings.Contains(text, "Collected") {
		t.Fatalf("a foreign user confirmed a pickup: %q", text)
	}
	if got := w.trip(t, a, "GET", path, "", 200); got.line("outbound").Collected != 0 {
		t.Fatalf("a foreign press moved goods: %+v", got.line("outbound"))
	}

	w.press(t, "3001", collect)
	if got := w.trip(t, a, "GET", path, "", 200); got.line("outbound").Collected != 400 {
		t.Fatalf("the pickup button did not collect: %+v", got.line("outbound"))
	}
	// The same press again, and the same step on the web, change nothing.
	w.press(t, "3001", collect)
	w.trip(t, a, "POST", "/api/v1/trip-lines/"+v.line("outbound").ID+"/collect", `{"expected":0,"target":400}`, 200)
	if n := w.count(t, `SELECT COUNT(*) FROM logistics_events WHERE trip_id = $1 AND kind = 'collected'`, v.ID); n != 1 {
		t.Fatalf("%d collected events, want 1", n)
	}

	_, reply, _ = w.interact(t, `{"type":2,"data":{"name":"eve-trips"},"user":{"id":"3001"}}`)
	raw, _ = json.Marshal(reply)
	deliver := tripButton.FindString(string(raw))
	if !strings.HasPrefix(deliver, "trip:d:") {
		t.Fatalf("no deliver button after the pickup in %s", raw)
	}
	w.press(t, "3001", deliver)
	if got := w.trip(t, a, "GET", path, "", 200); got.Phase != "reconciled" || got.line("outbound").Delivered != 400 {
		t.Fatalf("after the delivery button: phase %s %+v", got.Phase, got.line("outbound"))
	}
	if n := w.count(t, `SELECT COUNT(*) FROM logistics_events WHERE trip_id = $1 AND channel = 'discord'`, v.ID); n != 2 {
		t.Fatalf("%d events recorded for the discord channel, want 2", n)
	}
}

// Two workspaces never see each other's trips, lines or goods.
func TestTwoWorkspacesNeverSeeEachOthersTrips(t *testing.T) {
	w := newTripWorld(t)
	a := w.signIn(t, pilot(90000141, "Alpha"))
	b := w.signIn(t, pilot(90000142, "Bravo"))
	w.manualStock(t, a, 100)
	v := w.trip(t, a, "POST", "/api/v1/trips", `{"name":"Mine","origin":"A","destination":"B"}`, 200)
	v = w.trip(t, a, "POST", "/api/v1/trips/"+v.ID+"/holds", fmt.Sprintf(`{"version":%d,"name":"Hold","capacity_m3":"5"}`, v.Version), 200)
	v = w.trip(t, a, "POST", "/api/v1/trips/"+v.ID+"/lines", line(v, v.Holds[0].ID, "outbound", tritaniumType, 10, manualSource, ""), 200)

	if status, _ := w.send(t, "GET", "/api/v1/trips/"+v.ID, "", b); status != 404 {
		t.Fatalf("B reads A's trip: %d", status)
	}
	if status, _ := w.send(t, "POST", "/api/v1/trips/"+v.ID+"/allocate", fmt.Sprintf(`{"version":%d}`, v.Version), b); status != 404 {
		t.Fatalf("B allocates A's trip: %d", status)
	}
	if status, _ := w.send(t, "POST", "/api/v1/trip-lines/"+v.Lines[0].ID+"/collect", `{"expected":0,"target":10}`, b); status != 404 {
		t.Fatalf("B collects A's line: %d", status)
	}
	if status, raw := w.send(t, "GET", "/api/v1/trips", "", b); status != 200 || strings.Contains(raw, "Mine") {
		t.Fatalf("B's list: %d %s", status, raw)
	}
	// Trips need a session.
	if resp := w.do(t, "GET", "/api/v1/trips", nil); resp.StatusCode != 401 {
		t.Fatalf("anonymous list: %d", resp.StatusCode)
	}
}

// Deleting an account removes all of its logistics rows and leaves the other workspace whole.
func TestDeletingAnAccountRemovesItsTripsAndLeavesTheOtherWorkspaceWhole(t *testing.T) {
	w := newTripWorld(t)
	a := w.signIn(t, pilot(90000151, "Alpha"))
	b := w.signIn(t, pilot(90000152, "Bravo"))
	for _, u := range []user{a, b} {
		w.manualStock(t, u, 300)
		v := w.trip(t, u, "POST", "/api/v1/trips", `{"name":"Run","origin":"A","destination":"B"}`, 200)
		path := "/api/v1/trips/" + v.ID
		v = w.trip(t, u, "POST", path+"/holds", fmt.Sprintf(`{"version":%d,"name":"Hold","capacity_m3":"9","accepted":[%d]}`, v.Version, tritaniumType), 200)
		hold := v.Holds[0].ID
		v = w.trip(t, u, "POST", path+"/lines", line(v, hold, "outbound", tritaniumType, 200, manualSource, ""), 200)
		v = w.trip(t, u, "POST", path+"/lines", line(v, hold, "return", tritaniumType, 50, "", "plan:x:1"), 200)
		v = w.trip(t, u, "POST", path+"/allocate", fmt.Sprintf(`{"version":%d}`, v.Version), 200)
		w.trip(t, u, "POST", "/api/v1/trip-lines/"+v.line("outbound").ID+"/collect", `{"expected":0,"target":200}`, 200)
	}
	// A queued release counts too.
	w.sql(t, `INSERT INTO logistics_pending_releases (workspace_id, reservation_id) VALUES ($1, 'orphan')`, a.workspace)
	w.sql(t, `INSERT INTO logistics_pending_releases (workspace_id, reservation_id) VALUES ($1, 'orphan')`, b.workspace)
	for _, tbl := range logisticsTables {
		var n int
		w.conn.QueryRow(context.Background(), "SELECT COUNT(*) FROM "+tbl).Scan(&n)
		if n == 0 {
			t.Fatalf("setup: %s is empty, the deletion would prove nothing", tbl)
		}
	}
	beforeB := w.tripRows(t, b.workspace)
	reservedB := w.reserved(t, b.workspace)

	w.discordLink(t, "3011", a.pilot)
	yes, _ := w.ask(t, "3011", "eve-delete-account")
	if text := w.press(t, "3011", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}

	if n := w.tripRows(t, a.workspace); n != 0 {
		t.Fatalf("%d logistics rows of the deleted workspace remain", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM logistics_holds h WHERE NOT EXISTS (SELECT 1 FROM logistics_trips t WHERE t.trip_id = h.trip_id)`); n != 0 {
		t.Fatalf("%d orphan holds", n)
	}
	if got := w.tripRows(t, b.workspace); got != beforeB {
		t.Fatalf("workspace B has %d logistics rows, had %d", got, beforeB)
	}
	if got := w.reserved(t, b.workspace); got != reservedB {
		t.Fatalf("workspace B has %d reserved, had %d", got, reservedB)
	}
	if status, raw := w.send(t, "GET", "/api/v1/trips", "", b); status != 200 || !strings.Contains(raw, `"Run"`) {
		t.Fatalf("B's trips after A's deletion: %d %s", status, raw)
	}
}

// Every envelope the real flow writes still matches the frozen contract of its job type, with
// trips running beside the other modules.
func TestEveryEnvelopeTheTripFlowWritesMatchesItsContract(t *testing.T) {
	w := newTripWorld(t)
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	a := w.signIn(t, pilot(90000161, "Alpha"))
	w.esi.set(90000161, assetsOfA())
	w.grantAssets(t, a)
	w.waitFor(t, "the snapshot", func() bool { return len(w.stock(t, a).Snapshots) == 1 })
	w.manualStock(t, a, 100)
	v := w.trip(t, a, "POST", "/api/v1/trips", `{"name":"Run","origin":"A","destination":"B"}`, 200)
	path := "/api/v1/trips/" + v.ID
	v = w.trip(t, a, "POST", path+"/holds", fmt.Sprintf(`{"version":%d,"name":"Hold","capacity_m3":"5"}`, v.Version), 200)
	v = w.trip(t, a, "POST", path+"/lines", line(v, v.Holds[0].ID, "outbound", tritaniumType, 50, manualSource, ""), 200)
	v = w.trip(t, a, "POST", path+"/allocate", fmt.Sprintf(`{"version":%d}`, v.Version), 200)
	w.trip(t, a, "POST", "/api/v1/trip-lines/"+v.line("outbound").ID+"/collect", `{"expected":0,"target":50}`, 200)
	w.waitFor(t, "the flow to settle", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status = 'running'`) == 0 &&
			w.count(t, `SELECT COUNT(*) FROM outbox WHERE status = 'pending'`) == 0
	})
	rows, err := w.conn.Query(context.Background(), `SELECT event_type, envelope FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var typ, env string
		if err := rows.Scan(&typ, &env); err != nil {
			t.Fatal(err)
		}
		seen++
		if err := reg.Validate([]byte(env)); err != nil {
			t.Errorf("%s envelope breaks its contract: %v\n%s", typ, err, env)
		}
	}
	if seen == 0 {
		t.Error("the flow wrote no envelope, so no contract was checked")
	}
	if got := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status IN ('failed', 'dead_lettered')`); got != 0 {
		t.Errorf("%d job executions failed in a healthy flow", got)
	}
	if strings.Contains(w.log.String(), "trips route failed") {
		t.Errorf("a trip route failed in a healthy flow:\n%s", w.log.String())
	}
}

// With the module off there are no trip routes and no command, yet deleting an account still
// clears trip rows an earlier run left.
func TestWithLogisticsSwitchedOffThereAreNoTripRoutesNoCommandAndDeletionStillClearsRows(t *testing.T) {
	w := newInvWorld(t)
	a := w.signIn(t, pilot(90000171, "Alpha"))
	b := w.signIn(t, pilot(90000172, "Bravo"))
	if resp := w.do(t, "GET", "/api/v1/trips", nil, a.session); resp.StatusCode != 404 {
		t.Fatalf("trips with the module off: %d", resp.StatusCode)
	}
	if _, m := w.me(t, a.session); m.Modules["logistics"] {
		t.Fatalf("the shell is told logistics is on: %v", m.Modules)
	}
	puts := w.dc.sent("PUT", "/commands")
	if len(puts) != 1 || strings.Contains(puts[0].Raw, `"name":"eve-trips"`) {
		t.Fatalf("registration with the module off: %d puts", len(puts))
	}
	if text := w.command(t, "3021", "eve-trips"); strings.Contains(strings.ToLower(text), "outstanding") {
		t.Fatalf("a command answered with the module off: %q", text)
	}

	for _, u := range []user{a, b} {
		w.sql(t, `INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label, version, created_at, updated_at)
			VALUES (md5($1 || 'trip'), $1, 'Old', 'A', 'B', 1, 1, 1)`, u.workspace)
	}
	w.discordLink(t, "3022", a.pilot)
	yes, _ := w.ask(t, "3022", "eve-delete-account")
	if text := w.press(t, "3022", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if n := w.tripRows(t, a.workspace); n != 0 {
		t.Fatalf("%d trip rows of the deleted workspace remain with the module off", n)
	}
	if n := w.tripRows(t, b.workspace); n != 1 {
		t.Fatalf("workspace B has %d trip rows, want 1", n)
	}
	if w.r.Logistics() != nil {
		t.Fatal("the module is wired although it is off")
	}
}

// Dispatching can be paused: reading stays open, every change is refused as paused, and nothing is
// reserved.
func TestWithDispatchPausedChangesAreRefusedReadingStaysOpenAndNothingIsReserved(t *testing.T) {
	w := newTripWorld(t, "LOGISTICS__DISPATCH_ENABLED", "false")
	a := w.signIn(t, pilot(90000181, "Alpha"))
	w.manualStock(t, a, 100)
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/api/v1/trips", `{"name":"Run","origin":"A","destination":"B"}`},
		{"POST", "/api/v1/trips/" + strings.Repeat("0", 32) + "/allocate", `{"version":1}`},
	} {
		if status, raw := w.send(t, c.method, c.path, c.body, a); status != 409 || !strings.Contains(raw, "paused") {
			t.Fatalf("%s %s while paused: %d %s", c.method, c.path, status, raw)
		}
	}
	if status, raw := w.send(t, "GET", "/api/v1/trips", "", a); status != 200 {
		t.Fatalf("reading while paused: %d %s", status, raw)
	}
	if n := w.reserved(t, a.workspace); n != 0 || w.tripRows(t, a.workspace) != 0 {
		t.Fatalf("%d units reserved, %d trip rows while paused", n, w.tripRows(t, a.workspace))
	}
}

func TestTheBuildProvidesLogistics(t *testing.T) {
	w := newTripWorld(t)
	if w.r.Logistics() == nil {
		t.Fatal("the app has no logistics service")
	}
	a := w.signIn(t, pilot(90000191, "Alpha"))
	if _, m := w.me(t, a.session); !m.Modules["logistics"] {
		t.Fatalf("the shell is not told logistics is on: %v", m.Modules)
	}
	puts := w.dc.sent("PUT", "/commands")
	if len(puts) != 1 || !strings.Contains(puts[0].Raw, `"name":"eve-trips"`) {
		t.Fatalf("/eve-trips is not registered: %v", puts)
	}
	if strings.Contains(w.log.String(), "bot-canary-token") {
		t.Fatal("the bot token reached the log")
	}
}
