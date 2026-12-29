package app_test

// The Today module (G05 wave E) through the real process with every module it reads switched on:
// colonies, contracts, logistics, industry, planning and grants answer through the interfaces
// Today declared, and the aggregator, the snoozes and the routes are the real ones. Seeds come from
// the modules' own services or routes wherever that is cheap, and from rows a sync or a job would
// have written where it is not. A manual clock drives time. ESI, the SSO and Discord are controlled
// servers.

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

type todayWorld struct{ *planWorld }

func newTodayWorld(t *testing.T, overrides ...string) *todayWorld {
	return &todayWorld{newPlanWorld(t, overrides...)}
}

func newWallClockTodayWorld(t *testing.T, overrides ...string) *todayWorld {
	return &todayWorld{newWallClockPlanWorld(t, overrides...)}
}

type todayItem struct {
	Key    string  `json:"key"`
	Source string  `json:"source"`
	Band   string  `json:"band"`
	Due    *string `json:"due_unix_ms"`
	Title  string  `json:"title"`
	Link   string  `json:"link"`
}

type todayView struct {
	Items   []todayItem `json:"items"`
	Snoozed []todayItem `json:"snoozed"`
	Sources []struct {
		Module string `json:"module"`
		State  string `json:"state"`
	} `json:"sources"`
}

func (v todayView) keys() []string {
	out := []string{}
	for _, i := range v.Items {
		out = append(out, i.Key)
	}
	return out
}

func (v todayView) find(prefix string) (todayItem, bool) {
	for _, i := range v.Items {
		if strings.HasPrefix(i.Key, prefix) {
			return i, true
		}
	}
	return todayItem{}, false
}

func (v todayView) source(module string) string {
	for _, s := range v.Sources {
		if s.Module == module {
			return s.State
		}
	}
	return "absent"
}

func (w *todayWorld) today(t *testing.T, u user) todayView {
	t.Helper()
	resp := w.do(t, "GET", "/api/v1/today", nil, u.session)
	raw := body(t, resp)
	var v todayView
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &v) != nil {
		t.Fatalf("today: %d %s", resp.StatusCode, raw)
	}
	return v
}

func snoozePath(key string) string {
	return "/api/v1/today/snoozes/" + strings.NewReplacer(":", "%3A").Replace(key)
}

func (w *todayWorld) snoozeRows(t *testing.T, ws string) int {
	t.Helper()
	return w.count(t, `SELECT COUNT(*) FROM today_snoozes WHERE workspace_id = $1`, ws)
}

func hours(n int) clock.Millis { return clock.Millis(time.Duration(n) * time.Hour / time.Millisecond) }

// setExtractorExpiry is what the next colonies sync would store: the same extractor with another
// program end.
func (w *todayWorld) setExtractorExpiry(t *testing.T, u user, expiry clock.Millis) {
	t.Helper()
	w.sql(t, `UPDATE colonies_pins SET expiry_at = $2 WHERE workspace_id = $1 AND role = 'extractor'`, u.workspace, int64(expiry))
}

func TestAnExpiringExtractorShowsWithALinkAndLeavesAfterASyncShowsItRestarted(t *testing.T) {
	w := newTodayWorld(t)
	a := w.signIn(t, pilot(90000301, "Alpha"))
	w.colony(t, a, w.now()+hours(3))

	v := w.today(t, a)
	i, ok := v.find("colonies:extractor:")
	if !ok || i.Band != "needs_now" || i.Link != "/app/colonies" || i.Source != "colonies" || i.Due == nil {
		t.Fatalf("an extractor ending in three hours: %+v", v)
	}
	if got := v.source("colonies"); got != "ok" {
		t.Fatalf("colonies source: %s", got)
	}

	// The next sync shows the extractor restarted a week out: the evidence is gone, so the item is.
	w.setExtractorExpiry(t, a, w.now()+hours(24*7))
	if v := w.today(t, a); len(v.Items) != 0 {
		t.Fatalf("a restarted extractor still shows: %+v", v.Items)
	}
}

func TestAnotherWorkspaceSeesNothingAndCannotSnoozeTheKey(t *testing.T) {
	w := newTodayWorld(t)
	a := w.signIn(t, pilot(90000311, "Alpha"))
	b := w.signIn(t, pilot(90000312, "Bravo"))
	w.colony(t, a, w.now()+hours(3))
	key := w.today(t, a).Items[0].Key

	if v := w.today(t, b); len(v.Items) != 0 || len(v.Snoozed) != 0 {
		t.Fatalf("B sees A's items: %+v", v)
	}
	if status, raw := w.send(t, "PUT", snoozePath(key), "", b); status != 404 || !strings.Contains(raw, "not_found") {
		t.Fatalf("B snoozes A's key: %d %s", status, raw)
	}
	if n := w.snoozeRows(t, b.workspace); n != 0 {
		t.Fatalf("B's refused snooze left %d rows", n)
	}
	if status, _ := w.send(t, "DELETE", snoozePath(key), "", b); status != 404 {
		t.Fatalf("B unsnoozes A's key: %d", status)
	}
}

func TestASnoozeSurvivesRefreshUntilTheEvidenceChanges(t *testing.T) {
	w := newTodayWorld(t)
	a := w.signIn(t, pilot(90000321, "Alpha"))
	w.colony(t, a, w.now()+hours(3))
	key := w.today(t, a).Items[0].Key

	if status, raw := w.send(t, "PUT", snoozePath(key), "", a); status != 200 || strings.TrimSpace(raw) != "{}" {
		t.Fatalf("snooze: %d %s", status, raw)
	}
	for range 2 { // a refresh does not bring it back
		v := w.today(t, a)
		if len(v.Items) != 0 || len(v.Snoozed) != 1 || v.Snoozed[0].Key != key {
			t.Fatalf("a snoozed item: %+v", v)
		}
	}
	if n := w.snoozeRows(t, a.workspace); n != 1 {
		t.Fatalf("%d snooze rows", n)
	}

	// The program now ends sooner: the evidence differs, the item shows again, the old snooze goes.
	w.setExtractorExpiry(t, a, w.now()+hours(2))
	v := w.today(t, a)
	if len(v.Items) != 1 || len(v.Snoozed) != 0 {
		t.Fatalf("changed evidence: %+v", v)
	}
	if n := w.snoozeRows(t, a.workspace); n != 0 {
		t.Fatalf("a snooze of changed evidence stays: %d rows", n)
	}

	// Snoozing again, then unsnoozing, shows it; unsnoozing twice is not found.
	if status, _ := w.send(t, "PUT", snoozePath(v.Items[0].Key), "", a); status != 200 {
		t.Fatalf("snooze again: %d", status)
	}
	if status, _ := w.send(t, "DELETE", snoozePath(v.Items[0].Key), "", a); status != 200 {
		t.Fatalf("unsnooze: %d", status)
	}
	if status, _ := w.send(t, "DELETE", snoozePath(v.Items[0].Key), "", a); status != 404 {
		t.Fatalf("unsnooze twice: %d", status)
	}
	if len(w.today(t, a).Items) != 1 {
		t.Fatal("an unsnoozed item does not show")
	}
	// The route guards: no token, no session, a key that is not an item, a key past the limit.
	if resp := w.do(t, "PUT", snoozePath(v.Items[0].Key), nil, a.session); resp.StatusCode != 403 {
		t.Fatalf("snooze without origin and token: %d", resp.StatusCode)
	}
	if status, _ := w.send(t, "PUT", snoozePath("colonies:nope"), "", a); status != 404 {
		t.Fatalf("a key that is not an item: %d", status)
	}
	if status, _ := w.send(t, "PUT", snoozePath(strings.Repeat("k", 201)), "", a); status != 404 {
		t.Fatalf("a key past the limit: %d", status)
	}
	if resp := w.do(t, "GET", "/api/v1/today", nil); resp.StatusCode != 401 {
		t.Fatalf("anonymous today: %d", resp.StatusCode)
	}
}

// seedAllSources makes every one of the six sources list something for the user, through the real
// services and routes where that is cheap.
func (w *todayWorld) seedAllSources(t *testing.T, u user) (extractorDue clock.Millis) {
	t.Helper()
	ctx, act := context.Background(), w.act(t, u)
	now := w.now()

	// colonies: an extractor that ends in three hours.
	extractorDue = now + hours(3)
	w.colony(t, u, extractorDue)

	// contracts: a manual obligation whose deadline is in five hours.
	if status, raw := w.send(t, "POST", "/api/v1/obligations/manual",
		fmt.Sprintf(`{"kind":"item_exchange","title":"Ship the hulls","start_location_id":"%d","expires_at_unix_ms":"%d","items":[{"type_id":%d,"quantity":5,"give":true}]}`,
			planHome, int64(now+hours(5)), planBought), u); status != 200 && status != 201 {
		t.Fatalf("manual obligation: %d %s", status, raw)
	}

	// planning: a goal whose committed pickup is still ahead (no exception yet).
	g := w.goal(t, u, "Build", planProduct, 3, lineSpec(planPI, 100, domain.Wait), lineSpec(planBought, 50, domain.Buy))
	g = w.refresh(t, u, g.ID)
	pickup, shop := openOf(t, g, planapp.Pickup), openOf(t, g, planapp.Shopping)
	for _, s := range []planapp.SuggestionView{pickup, shop} {
		if _, err := w.r.Planning().Commit(ctx, act, s.ID); err != nil {
			t.Fatal(err)
		}
	}

	// logistics: a return line collected and not delivered, so the goods are in custody.
	tv := w.trip(t, u)
	tv = w.returnLine(t, u, tv, planBought, 50, shop.RequirementRef)
	l := tripLineOf(t, tv, planBought)
	if _, err := w.r.Logistics().Collect(ctx, act, l.ID, 0, 50, logapp.Web); err != nil {
		t.Fatal(err)
	}

	// industry: a plan installed with a job that ends in one hour.
	w.stockOf(t, u, planBought, 1000)
	bp, err := w.r.Industry().AddBlueprint(ctx, w.ws(t, u), industry.NewBlueprint{BlueprintType: 1000, ProductType: planProduct, ProductPerRun: 2,
		Kind: industry.Original, RecipeVersion: "v1", Materials: []industry.Material{{Type: planBought, Base: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := w.r.Industry().CreatePlan(ctx, w.ws(t, u), industry.NewPlan{BlueprintID: bp.ID, Name: "Hull run", Runs: 2,
		Source: inventory.ManualSource(), LocationID: planHome})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.r.Industry().Install(ctx, w.ws(t, u), plan.ID, plan.Version, now.Plus(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// grants: a permission EVE stopped accepting.
	w.esi.set(u.pilot.Character, assetsOfA())
	w.grantAssets(t, u)
	w.sql(t, `UPDATE grants_grants SET status = 'needs_reauth' WHERE workspace_id = $1`, u.workspace)

	// Ninety minutes pass: the job has ended, the extractor, the pickup and the deadline are ahead.
	w.clk.Advance(90 * time.Minute)
	return extractorDue
}

func TestEverySourceAnswersThroughTheRealAggregatorAndIsRankedByBandThenDue(t *testing.T) {
	w := newTodayWorld(t)
	a := w.signIn(t, pilot(90000331, "Alpha"))
	due := w.seedAllSources(t, a)

	v := w.today(t, a)
	for _, m := range []string{"colonies", "contracts", "logistics", "industry", "planning", "grants"} {
		if got := v.source(m); got != "ok" {
			t.Fatalf("source %s is %q: %+v", m, got, v.Sources)
		}
	}
	if len(v.Sources) != 6 {
		t.Fatalf("sources: %+v", v.Sources)
	}
	for _, want := range []struct{ prefix, band, link string }{
		{"colonies:extractor:", "needs_now", "/app/colonies"},
		{"contracts:deadline:", "needs_now", "/app/logistics/obligations"},
		{"logistics:custody:", "needs_now", "/app/logistics/trips"},
		{"industry:finished:", "needs_now", "/app/industry"},
		{"grants:reauth:", "needs_now", "/app/settings"},
	} {
		i, ok := v.find(want.prefix)
		if !ok || i.Band != want.band || i.Link != want.link {
			t.Errorf("%s: %+v in %v", want.prefix, i, v.keys())
		}
	}
	// Order inside a band: due ascending (the finished job an hour ago, the extractor in three
	// hours, the contract in five), then the items with no due time.
	var withDue []string
	seenNone := false
	for _, i := range v.Items {
		if i.Band != "needs_now" {
			continue
		}
		if i.Due == nil {
			seenNone = true
		} else if seenNone {
			t.Errorf("an item with a due time follows one without: %v", v.keys())
		} else {
			withDue = append(withDue, i.Key)
		}
	}
	if len(withDue) != 3 || !strings.HasPrefix(withDue[0], "industry:") || !strings.HasPrefix(withDue[1], "colonies:") || !strings.HasPrefix(withDue[2], "contracts:") {
		t.Errorf("needs_now by due time: %v (extractor due %d)", withDue, due)
	}
	band := map[string]int{"needs_now": 1, "blocked": 2, "worth_a_look": 3}
	for k := 1; k < len(v.Items); k++ {
		if band[v.Items[k-1].Band] > band[v.Items[k].Band] {
			t.Fatalf("bands out of order: %v", v.keys())
		}
	}
}

func TestAFailedSourceIsReportedAndTheOthersStillShow(t *testing.T) {
	w := newTodayWorld(t)
	a := w.signIn(t, pilot(90000341, "Alpha"))
	w.seedAllSources(t, a)
	deadline, ok := w.today(t, a).find("contracts:deadline:")
	if !ok {
		t.Fatal("no contract item")
	}
	if status, _ := w.send(t, "PUT", snoozePath(deadline.Key), "", a); status != 200 {
		t.Fatalf("snooze: %d", status)
	}

	// Contracts cannot be read: its table is gone for a moment. Planning reads colonies, not
	// contracts, so only contracts goes down.
	w.sql(t, `ALTER TABLE contracts_obligations RENAME TO contracts_obligations_away`)
	down := w.today(t, a)
	w.sql(t, `ALTER TABLE contracts_obligations_away RENAME TO contracts_obligations`)
	if down.source("contracts") != "unavailable" {
		t.Fatalf("contracts should be unavailable: %+v", down.Sources)
	}
	for _, m := range []string{"colonies", "logistics", "industry", "planning", "grants"} {
		if down.source(m) != "ok" {
			t.Errorf("source %s was dragged down: %+v", m, down.Sources)
		}
	}
	for _, prefix := range []string{"colonies:extractor:", "logistics:custody:", "industry:finished:", "grants:reauth:"} {
		if _, ok := down.find(prefix); !ok {
			t.Errorf("%s vanished with contracts: %v", prefix, down.keys())
		}
	}
	// A source that did not answer never ends a snooze: the row waited for the source to return.
	if n := w.snoozeRows(t, a.workspace); n != 1 {
		t.Fatalf("a snooze was pruned while its source was down: %d rows", n)
	}
	back := w.today(t, a)
	if back.source("contracts") != "ok" || len(back.Snoozed) != 1 || back.Snoozed[0].Key != deadline.Key {
		t.Fatalf("after the source returned: %+v", back)
	}
}

func TestReadingTodayRefreshesPlanningSoAMissedPickupShowsWithoutAnotherRead(t *testing.T) {
	w := newTodayWorld(t)
	a := w.signIn(t, pilot(90000351, "Alpha"))
	ctx, act := context.Background(), w.act(t, a)
	w.colony(t, a, w.now()+hours(3))
	g := w.goal(t, a, "Build", planProduct, 3, lineSpec(planPI, 100, domain.Wait))
	g = w.refresh(t, a, g.ID)
	if _, err := w.r.Planning().Commit(ctx, act, openOf(t, g, planapp.Pickup).ID); err != nil {
		t.Fatal(err)
	}
	if v := w.today(t, a); func() bool { _, has := v.find("planning:"); return has }() {
		t.Fatalf("a pickup still ahead is an item: %v", v.keys())
	}

	// The extractor ends and nothing is collected. Nobody opens the planning page.
	w.clk.Advance(4 * time.Hour)
	if n := w.count(t, `SELECT COUNT(*) FROM planning_suggestions WHERE workspace_id = $1 AND status = 'missed'`, a.workspace); n != 0 {
		t.Fatalf("the planner refreshed by itself: %d missed", n)
	}
	v := w.today(t, a)
	i, ok := v.find("planning:")
	if !ok || i.Band != "blocked" || i.Link != "/app/planning" || i.Title != "Build" || !strings.HasSuffix(i.Key, ":missed") {
		t.Fatalf("a missed pickup after a read of Today: %+v", v.keys())
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_suggestions WHERE workspace_id = $1 AND status = 'missed'`, a.workspace); n != 1 {
		t.Fatalf("reading Today did not write the refresh: %d missed", n)
	}
	if v.source("planning") != "ok" {
		t.Fatalf("planning source: %+v", v.Sources)
	}
}

func TestTodayShowsOnlyTheSourcesOfTheModulesThatAreOn(t *testing.T) {
	w := newInvWorld(t) // inventory and grants only
	a := w.signIn(t, pilot(90000361, "Alpha"))
	resp := w.do(t, "GET", "/api/v1/today", nil, a.session)
	raw := body(t, resp)
	var v todayView
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &v) != nil {
		t.Fatalf("today: %d %s", resp.StatusCode, raw)
	}
	if len(v.Sources) != 1 || v.Sources[0].Module != "grants" || v.Sources[0].State != "ok" || len(v.Items) != 0 {
		t.Fatalf("only grants is on: %s", raw)
	}
	if !strings.Contains(raw, `"items":[]`) || !strings.Contains(raw, `"snoozed":[]`) {
		t.Fatalf("empty lists must be arrays: %s", raw)
	}
	if _, m := w.me(t, a.session); !m.Modules["today"] {
		t.Fatalf("the shell is not told Today is on: %v", m.Modules)
	}
}

// Every envelope the Today flow writes still matches the frozen contract of its job type.
func TestEveryEnvelopeTheTodayFlowWritesMatchesItsContract(t *testing.T) {
	w := newWallClockTodayWorld(t)
	ctx := context.Background()
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	a := w.signIn(t, pilot(90000371, "Alpha"))
	w.colony(t, a, w.now()+hours(3))
	g := w.goal(t, a, "Build", planProduct, 3, lineSpec(planPI, 100, domain.Wait), lineSpec(planBought, 50, domain.Buy))
	w.refresh(t, a, g.ID)
	w.esi.set(90000371, assetsOfA())
	w.grantAssets(t, a)
	w.waitFor(t, "the snapshot", func() bool { return len(w.stock(t, a).Snapshots) == 1 })
	v := w.today(t, a)
	if status, _ := w.send(t, "PUT", snoozePath(v.Items[0].Key), "", a); status != 200 {
		t.Fatalf("snooze: %d", status)
	}
	w.today(t, a)
	w.waitFor(t, "the flow to settle", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE status = 'running'`) == 0 &&
			w.count(t, `SELECT COUNT(*) FROM outbox WHERE status = 'pending'`) == 0
	})
	rows, err := w.conn.Query(ctx, `SELECT event_type, envelope FROM outbox ORDER BY id`)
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
	if strings.Contains(w.log.String(), "today storage failure") {
		t.Errorf("Today failed in a healthy flow:\n%s", w.log.String())
	}
}

func TestDeletingAnAccountRemovesItsSnoozesAndLeavesTheOtherWorkspaceWhole(t *testing.T) {
	w := newWallClockTodayWorld(t)
	a := w.signIn(t, pilot(90000381, "Alpha"))
	b := w.signIn(t, pilot(90000382, "Bravo"))
	for _, u := range []user{a, b} {
		w.colony(t, u, w.now()+hours(3))
		if status, _ := w.send(t, "PUT", snoozePath(w.today(t, u).Items[0].Key), "", u); status != 200 {
			t.Fatalf("snooze: %d", status)
		}
	}
	w.discordLink(t, "3201", a.pilot)
	yes, _ := w.ask(t, "3201", "eve-delete-account")
	if text := w.press(t, "3201", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if n := w.snoozeRows(t, a.workspace); n != 0 {
		t.Fatalf("%d snoozes of the deleted workspace remain", n)
	}
	if n := w.snoozeRows(t, b.workspace); n != 1 {
		t.Fatalf("workspace B has %d snoozes, want 1", n)
	}
	if v := w.today(t, b); len(v.Snoozed) != 1 {
		t.Fatalf("B after A's deletion: %+v", v)
	}
}
