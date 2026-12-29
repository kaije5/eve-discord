package pgstore_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/planning/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
	"github.com/kaije5/eve-discord/backend/internal/testkit/actors"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const (
	wsA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wsB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	character = 2_112_625_428
	home      = 60_000_004
	product   = id.Type(1_230)
	// pi is the planetary input a colony makes; bought is the input the pilot buys.
	pi     = id.Type(2_000)
	bought = id.Type(34)
	day    = 86_400_000
)

var start = clock.Millis(1_000 * day)

func source() inventory.Source { return inventory.CharacterSource(id.NewCharacter(character)) }

func group(t id.Type) inventory.GroupKey {
	return inventory.GroupKey{Source: source(), LocationID: home, TypeID: t}
}

// ---- fakes of the ports planning reads

type inv struct {
	mu   sync.Mutex
	free map[inventory.GroupKey]uint64
}

func (i *inv) set(t id.Type, n uint64) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.free[group(t)] = n
}

func (i *inv) Available(_ context.Context, _ actor.Actor, g inventory.GroupKey) (inventory.Availability, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	n := i.free[g]
	return inventory.Availability{Eligible: n, Available: n}, nil
}

type col struct {
	mu        sync.Mutex
	forecasts []colonies.ExpectedLine
	pickups   []colonies.CollectedMovement
	down      error
}

func (c *col) forecast(t id.Type, amount uint64, until *clock.Millis) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forecasts = append(c.forecasts, colonies.ExpectedLine{Type: t, Kind: colonies.Production, Quantity: colonies.Assumed(amount), Until: until})
}

func (c *col) clearForecast() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forecasts = nil
}

func (c *col) pickup(pid string, t id.Type, qty uint64, at clock.Millis) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pickups = append(c.pickups, colonies.CollectedMovement{PickupID: pid, Type: t, Quantity: qty, ConfirmedAt: at})
}

func (c *col) Expected(context.Context, id.Workspace) ([]colonies.ExpectedLine, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]colonies.ExpectedLine(nil), c.forecasts...), c.down
}

func (c *col) Collected(context.Context, id.Workspace) ([]colonies.CollectedMovement, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]colonies.CollectedMovement(nil), c.pickups...), nil
}

type plans struct {
	mu sync.Mutex
	by map[string]industry.PlanView
}

func (p *plans) set(planID string, status industry.JobStatus, inputs map[id.Type]uint64, delivered *uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := industry.PlanView{ID: planID, ProductType: product, Status: status, DeliveredOutput: delivered}
	for t, q := range inputs {
		v.Inputs = append(v.Inputs, industry.PlanInputView{Type: t, Quantity: q, ReservationHeld: true})
	}
	p.by[planID] = v
}

func (p *plans) Overview(context.Context, id.Workspace) (industry.Overview, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out industry.Overview
	for _, v := range p.by {
		out.Plans = append(out.Plans, v)
	}
	return out, nil
}

type trips struct {
	mu    sync.Mutex
	lines map[string]application.DeliveredLine
}

func (t *trips) set(line, ref string, typ id.Type, planned, delivered uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines[line] = application.DeliveredLine{LineID: line, RequirementRef: ref, TypeID: typ, Planned: planned, Delivered: delivered}
}

func (t *trips) Delivered(_ context.Context, _ actor.Actor, prefix string) ([]application.DeliveredLine, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []application.DeliveredLine
	for _, l := range t.lines {
		if strings.HasPrefix(l.RequirementRef, prefix) {
			out = append(out, l)
		}
	}
	return out, nil
}

// ---- the rig

type rig struct {
	t     *testing.T
	db    pgtest.Database
	conn  *pgx.Conn
	pool  *pg.Pool
	store *pgstore.Store
	clk   *clock.Manual
	inv   *inv
	col   *col
	plans *plans
	trips *trips
	svc   *application.Service
	a, b  actor.Actor
	seq   int
}

func openPool(t *testing.T, db pgtest.Database) *pg.Pool {
	t.Helper()
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 24, AcquireTimeout: 10 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 10 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func setup(t *testing.T) *rig {
	t.Helper()
	db := pgtest.Migrated(t)
	r := &rig{t: t, db: db, conn: pgtest.Connect(t, db), clk: clock.NewManual(start),
		inv: &inv{free: map[inventory.GroupKey]uint64{}}, col: &col{}, plans: &plans{by: map[string]industry.PlanView{}},
		trips: &trips{lines: map[string]application.DeliveredLine{}}, a: actors.For(t, wsA), b: actors.For(t, wsB)}
	r.pool = openPool(t, db)
	r.store = pgstore.New(r.pool)
	for _, w := range []string{wsA, wsB} {
		r.exec(`INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, w)
	}
	r.svc = r.service(true)
	return r
}

func (r *rig) serviceWith(forecasts application.Forecasts, suggestions bool) *application.Service {
	r.t.Helper()
	r.seq++
	svc, err := application.New(application.Deps{Store: r.store, Stock: r.inv, Forecasts: forecasts, Pickups: r.col, Plans: r.plans,
		Trips: r.trips, Clock: r.clk, IDs: id.NewSequence("planning-test-" + string(rune('a'+r.seq))),
		Settings: application.Settings{SuggestionsEnabled: suggestions}})
	if err != nil {
		r.t.Fatal(err)
	}
	return svc
}

func (r *rig) service(suggestions bool) *application.Service {
	return r.serviceWith(r.col, suggestions)
}

func (r *rig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.conn.Exec(context.Background(), sql, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) count(sql string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.conn.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// goal is one product that needs a PI input (waits for the colony) and a purchased input.
func goal() application.NewGoal {
	return application.NewGoal{Name: "Test build", ProductTypeID: product, Units: 2, Source: source(), LocationID: home,
		Lines: []application.LineSpec{{TypeID: pi, Quantity: 100, Policy: domain.Wait}, {TypeID: bought, Quantity: 50, Policy: domain.Buy}}}
}

func at(ms int64) *clock.Millis { m := clock.Millis(ms); return &m }

// started is a rig with a 100-unit forecast that ends in two days and one refreshed goal.
func started(t *testing.T) (*rig, application.GoalView) {
	t.Helper()
	r := setup(t)
	r.col.forecast(pi, 100, at(int64(start)+2*day))
	ctx := context.Background()
	g := must(r.svc.CreateGoal(ctx, r.a, goal()))
	return r, must(r.svc.Refresh(ctx, r.a, g.ID))
}

func ofKind(g application.GoalView, k application.SuggestionKind, s application.SuggestionStatus) []application.SuggestionView {
	var out []application.SuggestionView
	for _, v := range g.Suggestions {
		if v.Kind == k && v.Status == s {
			out = append(out, v)
		}
	}
	return out
}

func open(t *testing.T, g application.GoalView, k application.SuggestionKind) application.SuggestionView {
	t.Helper()
	found := ofKind(g, k, application.Open)
	if len(found) != 1 {
		t.Fatalf("want one open %s suggestion, got %+v", k, g.Suggestions)
	}
	return found[0]
}

func line(t *testing.T, g application.GoalView, typ id.Type) application.LinePosition {
	t.Helper()
	for _, l := range g.Lines {
		if l.TypeID == typ {
			return l
		}
	}
	t.Fatalf("no line of type %d in %+v", typ, g.Lines)
	return application.LinePosition{}
}

func suggestion(g application.GoalView, sid string) application.SuggestionView {
	for _, v := range g.Suggestions {
		if v.ID == sid {
			return v
		}
	}
	return application.SuggestionView{}
}

func is(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}
