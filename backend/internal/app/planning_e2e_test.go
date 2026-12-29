package app_test

// The planning module (G05 wave D) through the real process with the real inventory, industry,
// colonies and logistics modules switched on beside it. Goals are planned against real stock and a
// real colony forecast, shopping rides on a real return trip line, an industry plan consumes the
// goods, and the whole account is deleted. Planning reaches the other modules only through the
// interfaces it declared; this file is where those interfaces meet the real services. A manual
// clock drives time. ESI, the SSO and Discord are controlled servers.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/jobcontract"
	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	logapp "github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	logdomain "github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
	planapp "github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
	"github.com/kaije5/eve-discord/backend/internal/testkit/cases"
)

const (
	planPI      = 2268 // the planetary input the colony extracts
	planBought  = 34   // the input the pilot buys (Tritanium)
	planProduct = 1230
	planPlanet  = 40000001
	planHome    = jitaStation
)

var planningTables = []string{"planning_goals", "planning_lines", "planning_suggestions", "planning_receipts", "planning_exports"}

type planWorld struct {
	invWorld
	clk *clock.Manual
}

func (w *planWorld) now() clock.Millis {
	if w.clk != nil {
		return w.clk.Now()
	}
	return clock.System{}.Now()
}

// newPlanWorld starts the app with every module planning reads on, and planning itself unless
// overridden. The manual clock starts at start0.
func newPlanWorld(t *testing.T, overrides ...string) *planWorld {
	return startPlanWorld(t, true, overrides...)
}

// newWallClockPlanWorld is the same with the system clock, for the tests that sign Discord
// interactions with the wall time.
func newWallClockPlanWorld(t *testing.T, overrides ...string) *planWorld {
	return startPlanWorld(t, false, overrides...)
}

func startPlanWorld(t *testing.T, manual bool, overrides ...string) *planWorld {
	t.Helper()
	e := setup(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	dist := filepath.Join(t.TempDir(), "dist")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("<title>shell</title>"), 0o644); err != nil {
		t.Fatal(err)
	}
	var clk *clock.Manual
	var base clock.Clock = clock.System{}
	if manual {
		clk = clock.NewManual(start0)
		base = clk
	}
	sso := ssotest.New(t, base)
	dc := newFakeDiscord(t)
	esi := newAssetsESI(t)
	kv := []string{"WEB__ENABLED", "true", "WEB__ASSETS_DIR", dist, "GRANTS__ENABLED", "true", "INVENTORY__ENABLED", "true",
		"COLONIES__ENABLED", "true", "INDUSTRY__ENABLED", "true", "CONTRACTS__ENABLED", "true", "LOGISTICS__ENABLED", "true",
		"PLANNING__ENABLED", "true",
		"WEB__SESSION_TTL_SECS", "604800", // the manual clock runs hours ahead
		"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50",
		"DISCORD__PUBLIC_KEY", hex.EncodeToString(pub), "EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret}
	cfg := e.config(t, append(kv, overrides...)...)
	ctx, cancel := context.WithCancel(context.Background())
	opts := app.Options{SSOBaseURL: sso.URL, DiscordBaseURL: dc.srv.URL, ESIBaseURL: esi.srv.URL}
	if manual {
		opts.Clock = clk
	}
	r, err := app.StartWith(ctx, cfg, e.logger(), opts)
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { cancel(); _ = r.Wait() })
	w := &planWorld{invWorld: invWorld{world: world{r: r, sso: sso, dc: dc, priv: priv, log: e.log}, esi: esi, conn: pgtest.Connect(t, e.db)}, clk: clk}
	w.sql(t, `INSERT INTO market_data_types (type_id, name, name_lower, marketable, volume_micro_m3, category_id) VALUES
		($1, 'Tritanium', 'tritanium', 1, 10000, 4), ($2, 'Pyrite Ore', 'pyrite ore', 1, 10000, 4), ($3, 'Product', 'product', 1, 10000, 6)`,
		planBought, planPI, planProduct)
	w.sql(t, `INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES ($1, 'Jita IV - Moon 4', 'jita iv - moon 4', 10000002)`, planHome)
	return w
}

func (w *planWorld) ws(t *testing.T, u user) id.Workspace {
	t.Helper()
	ws, err := id.ParseWorkspace(u.workspace)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func (w *planWorld) act(t *testing.T, u user) actor.Actor { return actors.For(t, u.workspace) }

// colony seeds what the colonies sync would have stored: an extractor of the planetary input that
// runs until expiry, a storage holding 300 units and the route between them.
func (w *planWorld) colony(t *testing.T, u user, expiry clock.Millis) {
	t.Helper()
	now, ch := int64(w.now()), int64(u.pilot.Character)
	w.sql(t, `INSERT INTO colonies_observations (workspace_id, character_id, observed_at) VALUES ($1, $2, $3)`, u.workspace, ch, now)
	w.sql(t, `INSERT INTO colonies_layouts (workspace_id, character_id, planet_id, planet_type, solar_system_id, upgrade_level, last_update, observed_at)
		VALUES ($1, $2, $3, 'barren', 30000001, 4, $4, $4)`, u.workspace, ch, planPlanet, now)
	w.sql(t, `INSERT INTO colonies_pins (workspace_id, character_id, planet_id, pin_id, type_id, role, product_type_id, cycle_secs, qty_per_cycle, heads, install_at, expiry_at, contents_observed)
		VALUES ($1, $2, $3, 1, 2848, 'extractor', $4, 1800, 100, 4, $5, $6, 1)`, u.workspace, ch, planPlanet, planPI, now-int64(time.Hour/time.Millisecond), int64(expiry))
	w.sql(t, `INSERT INTO colonies_pins (workspace_id, character_id, planet_id, pin_id, type_id, role, contents_observed) VALUES ($1, $2, $3, 2, 2473, 'other', 1)`,
		u.workspace, ch, planPlanet)
	w.sql(t, `INSERT INTO colonies_pin_contents (workspace_id, character_id, planet_id, pin_id, type_id, amount) VALUES ($1, $2, $3, 2, $4, 300)`,
		u.workspace, ch, planPlanet, planPI)
	w.sql(t, `INSERT INTO colonies_routes (workspace_id, character_id, planet_id, route_id, source_pin, destination_pin, content_type, quantity)
		VALUES ($1, $2, $3, 10, 1, 2, $4, 100)`, u.workspace, ch, planPlanet, planPI)
}

func (w *planWorld) stockOf(t *testing.T, u user, typ uint32, qty uint64) {
	t.Helper()
	body := fmt.Sprintf(`{"location_id":"%d","type_id":%d,"quantity":%d}`, planHome, typ, qty)
	if status, raw := w.send(t, "POST", "/api/v1/stock/manual", body, u); status != 200 {
		t.Fatalf("manual stock: %d %s", status, raw)
	}
}

func (w *planWorld) goal(t *testing.T, u user, name string, product id.Type, units uint64, lines ...planapp.LineSpec) planapp.GoalView {
	t.Helper()
	g, err := w.r.Planning().CreateGoal(context.Background(), w.act(t, u), planapp.NewGoal{
		Name: name, ProductTypeID: product, Units: units, Source: inventory.ManualSource(), LocationID: planHome, Lines: lines})
	if err != nil {
		t.Fatalf("create goal %q: %v", name, err)
	}
	return g
}

func (w *planWorld) refresh(t *testing.T, u user, goal string) planapp.GoalView {
	t.Helper()
	g, err := w.r.Planning().Refresh(context.Background(), w.act(t, u), goal)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return g
}

func (w *planWorld) rows(t *testing.T, ws string) int {
	t.Helper()
	n := 0
	for _, tbl := range planningTables {
		n += w.count(t, "SELECT COUNT(*) FROM "+tbl+" WHERE workspace_id = $1", ws)
	}
	return n
}

func lineSpec(t uint32, q uint64, p domain.Policy) planapp.LineSpec {
	return planapp.LineSpec{TypeID: id.Type(t), Quantity: q, Policy: p}
}

func positionOf(t *testing.T, g planapp.GoalView, typ uint32) planapp.LinePosition {
	t.Helper()
	for _, l := range g.Lines {
		if l.TypeID == id.Type(typ) {
			return l
		}
	}
	t.Fatalf("no line of type %d in %+v", typ, g.Lines)
	return planapp.LinePosition{}
}

func openOf(t *testing.T, g planapp.GoalView, kind planapp.SuggestionKind) planapp.SuggestionView {
	t.Helper()
	var found []planapp.SuggestionView
	for _, s := range g.Suggestions {
		if s.Kind == kind && s.Status == planapp.Open {
			found = append(found, s)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one open %s suggestion, have %+v", kind, g.Suggestions)
	}
	return found[0]
}

func hasException(g planapp.GoalView, kind planapp.ExceptionKind) bool {
	for _, e := range g.Exceptions {
		if e.Kind == kind {
			return true
		}
	}
	return false
}

// trip makes a trip with one roomy hold.
func (w *planWorld) trip(t *testing.T, u user) logapp.TripView {
	t.Helper()
	svc, a, ctx := w.r.Logistics(), w.act(t, u), context.Background()
	tv, err := svc.Create(ctx, a, logapp.NewTrip{Name: "Return", OriginLabel: "Jita", DestinationLabel: "Home"})
	if err != nil {
		t.Fatal(err)
	}
	tv, err = svc.AddHold(ctx, a, tv.ID, tv.Version, logapp.HoldSpec{Name: "Cargo", CapacityMicroM3: 100_000_000_000})
	if err != nil {
		t.Fatal(err)
	}
	return tv
}

func (w *planWorld) returnLine(t *testing.T, u user, tv logapp.TripView, typ uint32, qty uint64, ref string) logapp.TripView {
	t.Helper()
	out, err := w.r.Logistics().AddLine(context.Background(), w.act(t, u), tv.ID, tv.Version, logapp.NewLine{
		Leg: logdomain.Return, HoldID: tv.Holds[0].ID, TypeID: id.Type(typ), Quantity: qty, RequirementRef: ref})
	if err != nil {
		t.Fatalf("add return line: %v", err)
	}
	return out
}

func tripLineOf(t *testing.T, tv logapp.TripView, typ uint32) logapp.LineView {
	t.Helper()
	for _, l := range tv.Lines {
		if l.TypeID == id.Type(typ) {
			return l
		}
	}
	t.Fatalf("no trip line of type %d", typ)
	return logapp.LineView{}
}

// P08: one product needs a planetary input from a colony and a bought input. The plan has one
// pickup and one shopping requirement; a missed pickup is flagged and replanned only on request;
// the return trip is received once however often the planner looks; the install consumes the
// inputs once; only delivered surplus can be exported.
func TestThePlannerAcceptanceScenarioAcrossTheRealModules(t *testing.T) {
	w := newPlanWorld(t)
	ctx := context.Background()
	a := w.signIn(t, pilot(90000201, "Alpha"))
	act, ws := w.act(t, a), w.ws(t, a)
	svc := w.r.Planning()
	w.colony(t, a, w.now()+clock.Millis(3*time.Hour/time.Millisecond))

	g := w.goal(t, a, "Build", planProduct, 3, lineSpec(planPI, 100, domain.Wait), lineSpec(planBought, 50, domain.Buy))
	g = w.refresh(t, a, g.ID)
	pickup, shop := openOf(t, g, planapp.Pickup), openOf(t, g, planapp.Shopping)
	if pickup.TypeID != planPI || pickup.Quantity != 100 || shop.TypeID != planBought || shop.Quantity != 50 || len(g.Suggestions) != 2 {
		t.Fatalf("suggestions: %+v", g.Suggestions)
	}
	if p := positionOf(t, g, planPI); p.NeededNow != 0 || p.ExpectedLocally != 100 {
		t.Fatalf("the colony line: %+v", p)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM inventory_reservations WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("the planner reserved %d holds", n)
	}
	for _, s := range []planapp.SuggestionView{pickup, shop} {
		if _, err := svc.Commit(ctx, act, s.ID); err != nil {
			t.Fatal(err)
		}
	}

	// The shopping requirement rides on a return trip line.
	tv := w.trip(t, a)
	tv = w.returnLine(t, a, tv, planBought, 50, shop.RequirementRef)

	// The pickup is missed: the extractor expires and nothing is collected.
	w.clk.Advance(4 * time.Hour)
	g = w.refresh(t, a, g.ID)
	if !hasException(g, planapp.MissedPickup) || !positionOf(t, g, planPI).Blocked {
		t.Fatalf("a missed pickup is not flagged: %+v", g.Exceptions)
	}
	for i := 0; i < 3; i++ {
		if again := w.refresh(t, a, g.ID); !equalSuggestions(again.Suggestions, g.Suggestions) {
			t.Fatalf("a replay changed the suggestions:\n%+v\n%+v", again.Suggestions, g.Suggestions)
		}
	}

	// A stale version cannot replan; the pilot's explicit replan buys the line.
	if _, err := svc.Replan(ctx, act, g.ID, g.Version-1, positionOf(t, g, planPI).LineNo, domain.Buy); !errors.Is(err, planapp.ErrConflict) {
		t.Fatalf("a replan under a stale version: %v", err)
	}
	g, err := svc.Replan(ctx, act, g.ID, g.Version, positionOf(t, g, planPI).LineNo, domain.Buy)
	if err != nil {
		t.Fatal(err)
	}
	g = w.refresh(t, a, g.ID)
	var rebuy planapp.SuggestionView
	for _, s := range g.Suggestions {
		if s.TypeID == planPI && s.Kind == planapp.Shopping {
			rebuy = s
		}
	}
	if rebuy.Status != planapp.Open || rebuy.Quantity != 100 || rebuy.LineRevision != 2 {
		t.Fatalf("the replanned line: %+v", rebuy)
	}
	if _, err := svc.Commit(ctx, act, rebuy.ID); err != nil {
		t.Fatal(err)
	}
	tv = w.returnLine(t, a, tv, planPI, 100, rebuy.RequirementRef)

	// Reconcile the return trip: part delivered, replayed, then complete.
	bought, pi := tripLineOf(t, tv, planBought), tripLineOf(t, tv, planPI)
	for _, l := range []logapp.LineView{bought, pi} {
		if _, err := w.r.Logistics().Collect(ctx, act, l.ID, 0, l.Quantity, logapp.Web); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.r.Logistics().Deliver(ctx, act, bought.ID, 0, 30, logapp.Web); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		g = w.refresh(t, a, g.ID)
		if p := positionOf(t, g, planBought); p.Received != 30 || p.StillToBuy != 20 {
			t.Fatalf("after 30 delivered (look %d): %+v", i, p)
		}
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_receipts WHERE workspace_id = $1 AND source_kind = 'trip'`, a.workspace); n != 1 {
		t.Fatalf("%d trip receipts for one line, want 1", n)
	}
	for _, step := range []struct {
		line           string
		expected, goal uint64
	}{{bought.ID, 30, 50}, {pi.ID, 0, 100}} {
		if _, err := w.r.Logistics().Deliver(ctx, act, step.line, step.expected, step.goal, logapp.Web); err != nil {
			t.Fatal(err)
		}
	}
	g = w.refresh(t, a, g.ID)
	if p := positionOf(t, g, planBought); p.Received != 50 || p.StillToBuy != 0 {
		t.Fatalf("bought line: %+v", p)
	}
	if p := positionOf(t, g, planPI); p.Received != 100 || p.StillToBuy != 0 {
		t.Fatalf("PI line: %+v", p)
	}
	if got, err := w.r.Logistics().Get(ctx, act, tv.ID); err != nil || got.Phase != "reconciled" {
		t.Fatalf("trip: %+v %v", got.Phase, err)
	}

	// The goods are now stock the pilot recorded; an industry plan holds them.
	w.stockOf(t, a, planPI, 100)
	w.stockOf(t, a, planBought, 50)
	bp, err := w.r.Industry().AddBlueprint(ctx, ws, industry.NewBlueprint{BlueprintType: planProduct + 1, ProductType: planProduct, ProductPerRun: 2,
		Kind: industry.Original, RecipeVersion: "test",
		Materials: []industry.Material{{Type: planPI, Base: 50}, {Type: planBought, Base: 25}}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := w.r.Industry().CreatePlan(ctx, ws, industry.NewPlan{BlueprintID: bp.ID, Name: "Job", Runs: 2, Source: inventory.ManualSource(), LocationID: planHome})
	if err != nil {
		t.Fatal(err)
	}
	if g, err = svc.LinkPlan(ctx, act, g.ID, g.Version, plan.ID); err != nil {
		t.Fatal(err)
	}
	g = w.refresh(t, a, g.ID)
	if g.InputsConsumed {
		t.Fatal("inputs consumed before the install")
	}
	if p := positionOf(t, g, planPI); p.NeededNow != 100 || p.StillToBuy != 0 {
		t.Fatalf("PI with the plan holding it: %+v", p)
	}

	// Install: the inputs are consumed once, however often the planner looks.
	if _, err := w.r.Industry().Install(ctx, ws, plan.ID, plan.Version, w.now()+clock.Millis(12*time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		g = w.refresh(t, a, g.ID)
		if !g.InputsConsumed {
			t.Fatal("the install did not consume the inputs")
		}
		for _, l := range g.Lines {
			if l.NeededNow+l.ExpectedLocally+l.StillToBuy != 0 {
				t.Fatalf("a consumed goal still needs %+v", l)
			}
		}
	}
	// Finished but undelivered output is not surplus.
	w.clk.Advance(13 * time.Hour)
	g = w.refresh(t, a, g.ID)
	if g.DeliveredOutput != nil || g.SurplusExportable != 0 {
		t.Fatalf("undelivered output counted: %+v", g)
	}
	var exceeds *planapp.Exceeds
	if _, err := svc.ExportSurplus(ctx, act, g.ID, 1, "x1"); !errors.As(err, &exceeds) || exceeds.Available != 0 {
		t.Fatalf("export of undelivered output: %v", err)
	}
	// Delivered: 4 made for a goal of 3, so exactly one unit can be exported, once.
	if _, err := w.r.Industry().Deliver(ctx, ws, plan.ID, 4); err != nil {
		t.Fatal(err)
	}
	g = w.refresh(t, a, g.ID)
	if g.DeliveredOutput == nil || *g.DeliveredOutput != 4 || g.SurplusExportable != 1 {
		t.Fatalf("after delivery: %+v", g)
	}
	if g, err = svc.ExportSurplus(ctx, act, g.ID, 1, "x1"); err != nil || g.Exported != 1 || g.SurplusExportable != 0 {
		t.Fatalf("export: %+v %v", g, err)
	}
	if _, err := svc.ExportSurplus(ctx, act, g.ID, 1, "x2"); !errors.As(err, &exceeds) || exceeds.Available != 0 {
		t.Fatalf("a second export: %v", err)
	}
	// Nothing the planner did ever cancelled the trip.
	if got, _ := w.r.Logistics().Get(ctx, act, tv.ID); got.Phase == "cancelled" {
		t.Fatal("the planner cancelled a trip")
	}
}

func equalSuggestions(a, b []planapp.SuggestionView) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// Goals compete for one pool of stock and one forecast, in creation order, and an observed pickup
// counts once for the first goal that claims it.
func TestCompetingGoalsSplitTheStockExactlyAndAnObservedPickupIsCreditedOnce(t *testing.T) {
	w := newPlanWorld(t)
	ctx := context.Background()
	a := w.signIn(t, pilot(90000211, "Alpha"))
	act := w.act(t, a)
	svc := w.r.Planning()
	// Two whole 30-minute cycles of 100 remain after the first minute: 200 units are forecast for
	// two goals that want 150 each.
	w.colony(t, a, w.now()+clock.Millis(80*time.Minute/time.Millisecond))

	// 70 units of stock and two goals that want 50 each: the older goal takes its 50, the other
	// gets the remaining 20 and must buy 30.
	w.stockOf(t, a, planBought, 70)
	first := w.goal(t, a, "First", planProduct, 1, lineSpec(planBought, 50, domain.Buy), lineSpec(planPI, 150, domain.Wait))
	w.clk.Advance(time.Minute)
	second := w.goal(t, a, "Second", planProduct+1, 1, lineSpec(planBought, 50, domain.Buy), lineSpec(planPI, 150, domain.Wait))
	first, second = w.refresh(t, a, first.ID), w.refresh(t, a, second.ID)
	if p := positionOf(t, first, planBought); p.NeededNow != 50 || p.StillToBuy != 0 {
		t.Fatalf("the older goal: %+v", p)
	}
	if p := positionOf(t, second, planBought); p.NeededNow != 20 || p.StillToBuy != 30 {
		t.Fatalf("the younger goal: %+v", p)
	}
	// One forecast of 200 is not enough for two goals of 150: the older one waits for its 150, the
	// younger gets the remaining 50 and buys 100.
	if p := positionOf(t, first, planPI); p.ExpectedLocally != 150 || p.StillToBuy != 0 {
		t.Fatalf("the older goal's forecast: %+v", p)
	}
	if p := positionOf(t, second, planPI); p.ExpectedLocally != 50 || p.StillToBuy != 100 {
		t.Fatalf("the younger goal's forecast: %+v", p)
	}
	for _, g := range []planapp.GoalView{first, second} {
		for _, l := range g.Lines {
			if l.NeededNow+l.ExpectedLocally+l.StillToBuy != l.Quantity {
				t.Fatalf("the three amounts do not partition the need: %+v", l)
			}
		}
	}

	// The pilot commits the pickup of the first goal, collects and confirms it on the colony.
	if _, err := svc.Commit(ctx, act, openOf(t, first, planapp.Pickup).ID); err != nil {
		t.Fatal(err)
	}
	w.clk.Advance(time.Minute)
	ch := id.NewCharacter(a.pilot.Character)
	p, err := w.r.Colonies().ProposePickup(ctx, act, ch, planPlanet, planPI, 150)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.r.Colonies().ConfirmPickup(ctx, act, p.ID, 150, "k1"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		first, second = w.refresh(t, a, first.ID), w.refresh(t, a, second.ID)
		if got := positionOf(t, first, planPI).Received; got != 150 {
			t.Fatalf("the first goal received %d (look %d), want 150", got, i)
		}
		if got := positionOf(t, second, planPI).Received; got != 0 {
			t.Fatalf("the same pickup was credited to the second goal too: %d", got)
		}
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_receipts WHERE workspace_id = $1 AND source_kind = 'pickup'`, a.workspace); n != 1 {
		t.Fatalf("%d pickup receipts for one confirmed pickup, want 1", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_receipts WHERE goal_id = $1`, first.ID); n != 1 {
		t.Fatalf("the receipt is not the first goal's: %d", n)
	}
}

// A goal that needs what another goal makes would wait for itself: both the creation and the
// edit that would close the circle are refused, and nothing is stored.
func TestACycleBetweenGoalsIsRefusedOnCreateAndOnEdit(t *testing.T) {
	w := newPlanWorld(t)
	ctx := context.Background()
	a := w.signIn(t, pilot(90000221, "Alpha"))
	act := w.act(t, a)
	svc := w.r.Planning()

	w.goal(t, a, "Makes 1230", planProduct, 1, lineSpec(planBought, 10, domain.Buy))
	_, err := svc.CreateGoal(ctx, act, planapp.NewGoal{Name: "Closes the circle", ProductTypeID: planBought, Units: 1, Source: inventory.ManualSource(),
		LocationID: planHome, Lines: []planapp.LineSpec{lineSpec(planProduct, 5, domain.Buy)}})
	var invalid planapp.Invalid
	if !errors.As(err, &invalid) {
		t.Fatalf("a goal closing a circle: %v", err)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_goals WHERE workspace_id = $1`, a.workspace); n != 1 {
		t.Fatalf("%d goals after a refused one, want 1", n)
	}
	// An edit that adds the circle is refused too, and keeps the goal as it was.
	y := w.goal(t, a, "Plain", planBought, 1, lineSpec(planPI, 1, domain.Buy))
	_, err = svc.EditGoal(ctx, act, y.ID, y.Version, planapp.GoalEdit{Name: "Plain", Units: 1, Lines: []planapp.LineSpec{lineSpec(planProduct, 5, domain.Buy)}})
	if !errors.As(err, &invalid) {
		t.Fatalf("an edit closing a circle: %v", err)
	}
	if got := w.refresh(t, a, y.ID); len(got.Lines) != 1 || got.Lines[0].TypeID != planPI || got.Version != y.Version {
		t.Fatalf("the refused edit changed the goal: %+v", got)
	}
}

// Replaying and editing never cancels a committed trip, and the committed suggestion stays what
// the pilot accepted.
func TestReplayingAndEditingNeverCancelsACommittedTrip(t *testing.T) {
	w := newPlanWorld(t)
	ctx := context.Background()
	a := w.signIn(t, pilot(90000231, "Alpha"))
	act := w.act(t, a)
	svc := w.r.Planning()

	g := w.goal(t, a, "Build", planProduct, 3, lineSpec(planBought, 50, domain.Buy))
	g = w.refresh(t, a, g.ID)
	shop := openOf(t, g, planapp.Shopping)
	if _, err := svc.Commit(ctx, act, shop.ID); err != nil {
		t.Fatal(err)
	}
	tv := w.trip(t, a)
	tv = w.returnLine(t, a, tv, planBought, 50, shop.RequirementRef)
	for i := 0; i < 3; i++ {
		g = w.refresh(t, a, g.ID)
	}
	edited, err := svc.EditGoal(ctx, act, g.ID, g.Version, planapp.GoalEdit{Name: "Build", Units: 3, Lines: []planapp.LineSpec{lineSpec(planBought, 80, domain.Buy)}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		edited = w.refresh(t, a, g.ID)
	}
	var committed planapp.SuggestionView
	for _, s := range edited.Suggestions {
		if s.ID == shop.ID {
			committed = s
		}
	}
	if committed.Status != planapp.Committed || committed.Quantity != 50 {
		t.Fatalf("the committed suggestion changed: %+v", committed)
	}
	if !hasException(edited, planapp.CommittedOutdated) {
		t.Fatalf("an outdated commitment is not flagged: %+v", edited.Exceptions)
	}
	after, err := w.r.Logistics().Get(ctx, act, tv.ID)
	if err != nil || after.Phase == "cancelled" || after.Version != tv.Version || tripLineOf(t, after, planBought).Quantity != 50 {
		t.Fatalf("the trip was touched: %+v %v", after, err)
	}
}

// The browser route shows the goals in the documented shape, and a replan over HTTP is guarded by
// the goal version.
func TestThePlanningRoutesShowGoalsAndGuardTheReplan(t *testing.T) {
	w := newPlanWorld(t)
	a := w.signIn(t, pilot(90000241, "Alpha"))
	b := w.signIn(t, pilot(90000242, "Bravo"))
	w.colony(t, a, w.now()+clock.Millis(3*time.Hour/time.Millisecond))
	g := w.goal(t, a, "Build", planProduct, 3, lineSpec(planPI, 100, domain.Wait))
	w.refresh(t, a, g.ID)

	type body struct {
		SuggestionsEnabled bool `json:"suggestions_enabled"`
		Goals              []struct {
			ID    string `json:"id"`
			Units string `json:"units"`
			Lines []struct {
				LineNo          uint32 `json:"line_no"`
				ExpectedLocally string `json:"expected_locally"`
			} `json:"lines"`
		} `json:"goals"`
	}
	status, raw := w.send(t, "GET", "/api/v1/planning", "", a)
	var got body
	if status != 200 || json.Unmarshal([]byte(raw), &got) != nil || !got.SuggestionsEnabled || len(got.Goals) != 1 ||
		got.Goals[0].Units != "3" || got.Goals[0].Lines[0].ExpectedLocally != "100" {
		t.Fatalf("overview: %d %s", status, raw)
	}
	// Another workspace sees none of it, and cannot replan it.
	if status, raw := w.send(t, "GET", "/api/v1/planning", "", b); status != 200 || strings.Contains(raw, g.ID) {
		t.Fatalf("B's overview: %d %s", status, raw)
	}
	path := "/api/v1/planning/goals/" + g.ID + "/lines/1/replan"
	if status, raw := w.send(t, "POST", path, `{"version":1,"policy":"buy"}`, b); status != 404 {
		t.Fatalf("B replans A's goal: %d %s", status, raw)
	}
	if status, raw := w.send(t, "POST", path, `{"version":9999,"policy":"buy"}`, a); status != 409 || !strings.Contains(raw, "conflict") {
		t.Fatalf("a stale replan: %d %s", status, raw)
	}
	if status, _ := w.send(t, "POST", path, `{"version":1,"policy":"sell"}`, a); status != 400 {
		t.Fatalf("a bad policy: %d", status)
	}
	if resp := w.do(t, "GET", "/api/v1/planning", nil); resp.StatusCode != 401 {
		t.Fatalf("anonymous overview: %d", resp.StatusCode)
	}
	if _, m := w.me(t, a.session); !m.Modules["planning"] {
		t.Fatalf("the shell is not told planning is on: %v", m.Modules)
	}
}

// With suggestions off the planner writes none, and positions are still computed.
func TestWithSuggestionsOffNothingIsSuggestedAndPositionsAreStillComputed(t *testing.T) {
	w := newPlanWorld(t, "PLANNING__SUGGESTIONS_ENABLED", "false")
	ctx := context.Background()
	a := w.signIn(t, pilot(90000251, "Alpha"))
	act := w.act(t, a)
	g := w.goal(t, a, "Build", planProduct, 3, lineSpec(planBought, 50, domain.Buy))
	g = w.refresh(t, a, g.ID)
	for _, s := range g.Suggestions {
		if s.Status == planapp.Open {
			t.Fatalf("an open suggestion with suggestions off: %+v", s)
		}
	}
	if p := positionOf(t, g, planBought); p.StillToBuy != 50 {
		t.Fatalf("positions are not computed: %+v", p)
	}
	if o, err := w.r.Planning().Overview(ctx, act); err != nil || o.SuggestionsEnabled {
		t.Fatalf("overview: %+v %v", o, err)
	}
}

// Deleting an account removes all of its planning rows in the five tables and leaves the other
// workspace whole.
func TestDeletingAnAccountRemovesItsPlanningAndLeavesTheOtherWorkspaceWhole(t *testing.T) {
	w := newWallClockPlanWorld(t)
	a := w.signIn(t, pilot(90000261, "Alpha"))
	b := w.signIn(t, pilot(90000262, "Bravo"))
	for _, u := range []user{a, b} {
		w.colony(t, u, w.now()+clock.Millis(3*time.Hour/time.Millisecond))
		g := w.goal(t, u, "Build", planProduct, 3, lineSpec(planPI, 100, domain.Wait), lineSpec(planBought, 50, domain.Buy))
		g = w.refresh(t, u, g.ID)
		if _, err := w.r.Planning().Commit(context.Background(), w.act(t, u), openOf(t, g, planapp.Shopping).ID); err != nil {
			t.Fatal(err)
		}
		// A receipt and an export as the earlier steps would leave them.
		w.sql(t, `INSERT INTO planning_receipts (workspace_id, goal_id, line_no, source_kind, source_id, quantity, created_at) VALUES ($1, $2, 2, 'trip', $3, 5, 1)`,
			u.workspace, g.ID, "line-"+u.workspace[:8])
		w.sql(t, `INSERT INTO planning_exports (goal_id, workspace_id, idempotency_key, quantity, created_at) VALUES ($1, $2, 'k', 1, 1)`, g.ID, u.workspace)
	}
	for _, tbl := range planningTables {
		if n := w.count(t, "SELECT COUNT(*) FROM "+tbl); n < 2 {
			t.Fatalf("setup: %s has %d rows, the deletion would prove nothing", tbl, n)
		}
	}
	beforeB := w.rows(t, b.workspace)

	w.discordLink(t, "3101", a.pilot)
	yes, _ := w.ask(t, "3101", "eve-delete-account")
	if text := w.press(t, "3101", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if n := w.rows(t, a.workspace); n != 0 {
		t.Fatalf("%d planning rows of the deleted workspace remain", n)
	}
	for _, tbl := range planningTables {
		if n := w.count(t, "SELECT COUNT(*) FROM "+tbl+" t WHERE NOT EXISTS (SELECT 1 FROM accounts_workspaces a WHERE a.workspace_id = t.workspace_id)"); n != 0 {
			t.Fatalf("%d orphan rows in %s", n, tbl)
		}
	}
	if got := w.rows(t, b.workspace); got != beforeB {
		t.Fatalf("workspace B has %d planning rows, had %d", got, beforeB)
	}
	if status, raw := w.send(t, "GET", "/api/v1/planning", "", b); status != 200 || !strings.Contains(raw, `"Build"`) {
		t.Fatalf("B's goals after A's deletion: %d %s", status, raw)
	}
}

// Every envelope the real flow writes still matches the frozen contract of its job type, with
// planning running beside the other modules.
func TestEveryEnvelopeThePlanningFlowWritesMatchesItsContract(t *testing.T) {
	w := newWallClockPlanWorld(t)
	ctx := context.Background()
	reg, err := jobcontract.Load(filepath.Join(cases.Root(t), "messages"))
	if err != nil {
		t.Fatal(err)
	}
	a := w.signIn(t, pilot(90000271, "Alpha"))
	w.esi.set(90000271, assetsOfA())
	w.grantAssets(t, a)
	w.waitFor(t, "the snapshot", func() bool { return len(w.stock(t, a).Snapshots) == 1 })
	act := w.act(t, a)
	w.colony(t, a, w.now()+clock.Millis(3*time.Hour/time.Millisecond))
	g := w.goal(t, a, "Build", planProduct, 3, lineSpec(planPI, 100, domain.Wait), lineSpec(planBought, 50, domain.Buy))
	g = w.refresh(t, a, g.ID)
	shop := openOf(t, g, planapp.Shopping)
	if _, err := w.r.Planning().Commit(ctx, act, shop.ID); err != nil {
		t.Fatal(err)
	}
	tv := w.trip(t, a)
	tv = w.returnLine(t, a, tv, planBought, 50, shop.RequirementRef)
	l := tripLineOf(t, tv, planBought)
	if _, err := w.r.Logistics().Collect(ctx, act, l.ID, 0, 50, logapp.Web); err != nil {
		t.Fatal(err)
	}
	if _, err := w.r.Logistics().Deliver(ctx, act, l.ID, 0, 50, logapp.Web); err != nil {
		t.Fatal(err)
	}
	w.refresh(t, a, g.ID)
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
	if strings.Contains(w.log.String(), "planning route failed") || strings.Contains(w.log.String(), "planning could not read another module") {
		t.Errorf("planning failed in a healthy flow:\n%s", w.log.String())
	}
}

// With the module off there is no route, the shell is not told it is on, and deleting an account
// still clears planning rows an earlier run left.
func TestWithPlanningSwitchedOffThereIsNoRouteAndDeletionStillClearsRows(t *testing.T) {
	w := newInvWorld(t)
	a := w.signIn(t, pilot(90000281, "Alpha"))
	b := w.signIn(t, pilot(90000282, "Bravo"))
	if resp := w.do(t, "GET", "/api/v1/planning", nil, a.session); resp.StatusCode != 404 {
		t.Fatalf("planning with the module off: %d", resp.StatusCode)
	}
	if _, m := w.me(t, a.session); m.Modules["planning"] {
		t.Fatalf("the shell is told planning is on: %v", m.Modules)
	}
	if w.r.Planning() != nil {
		t.Fatal("the module is wired although it is off")
	}
	goals := map[string]string{a.workspace: "0123456789abcdef0123456789abcdef", b.workspace: "fedcba9876543210fedcba9876543210"}
	for _, u := range []user{a, b} {
		w.sql(t, `INSERT INTO planning_goals (goal_id, workspace_id, name, product_type_id, units, source_kind, location_id, state, next_line_no, version, created_at, updated_at)
			VALUES ($1, $2, 'Old', 1, 1, 'manual', 1, 'active', 2, 1, 1, 1)`, goals[u.workspace], u.workspace)
	}
	w.discordLink(t, "3102", a.pilot)
	yes, _ := w.ask(t, "3102", "eve-delete-account")
	if text := w.press(t, "3102", yes); !strings.Contains(text, "deleted") {
		t.Fatalf("delete: %q", text)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_goals WHERE workspace_id = $1`, a.workspace); n != 0 {
		t.Fatalf("%d goals of the deleted workspace remain with the module off", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM planning_goals WHERE workspace_id = $1`, b.workspace); n != 1 {
		t.Fatalf("workspace B has %d goals, want 1", n)
	}
}
