package pgstore_test

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/industry"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/industry/application"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const (
	wsA       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wsB       = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	character = 2_112_625_428
	home      = 60_000_004
	tritanium = id.Type(34)
	pyerite   = id.Type(35)
	product   = id.Type(1_230)
	start     = clock.Millis(1_800_000_000_000)
)

func workspace(raw string) id.Workspace {
	w, err := id.ParseWorkspace(raw)
	if err != nil {
		panic(err)
	}
	return w
}

type hexIDs struct{ n atomic.Int64 }

func (h *hexIDs) Hex() string { return fmt.Sprintf("%032x", h.n.Add(1)) }

func ptr[T any](v T) *T { return &v }

func charSource() inventory.Source { return inventory.CharacterSource(id.NewCharacter(character)) }

func group(t id.Type) inventory.GroupKey {
	return inventory.GroupKey{Source: charSource(), LocationID: home, TypeID: t}
}

// fakeStock is an in-memory stand-in for inventory's reservations: stock per group, atomic per
// call. The end-to-end test uses the real inventory module instead.
type fakeStock struct {
	mu                sync.Mutex
	stock             map[inventory.GroupKey]uint64
	byKey             map[string]*held
	byID              map[string]*held
	n                 int
	failSettle        bool
	loseRaceFor       id.Type
	commitThenFailFor id.Type
}

type held struct {
	digest string
	res    inventory.Reservation
}

func newFakeStock(entries map[id.Type]uint64) *fakeStock {
	f := &fakeStock{stock: map[inventory.GroupKey]uint64{}, byKey: map[string]*held{}, byID: map[string]*held{}}
	for t, q := range entries {
		f.stock[group(t)] = q
	}
	return f
}

func (f *fakeStock) heldQty(g inventory.GroupKey) uint64 {
	var n uint64
	for _, h := range f.byKey {
		if h.res.Group == g && h.res.State != inventory.Released {
			n += h.res.Quantity
		}
	}
	return n
}

// active is the quantity still held (not consumed, not released) for a type.
func (f *fakeStock) active(t id.Type) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n uint64
	for _, h := range f.byKey {
		if h.res.Group.TypeID == t && h.res.State == inventory.Active {
			n += h.res.Quantity
		}
	}
	return n
}

type stateRow struct {
	Type  id.Type
	Qty   uint64
	State inventory.State
}

func (f *fakeStock) states() []stateRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []stateRow
	for _, h := range f.byKey {
		out = append(out, stateRow{h.res.Group.TypeID, h.res.Quantity, h.res.State})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		if out[i].Qty != out[j].Qty {
			return out[i].Qty < out[j].Qty
		}
		// Map iteration order is random: equal type and quantity need a stable tiebreak.
		return out[i].State < out[j].State
	})
	return out
}

func (f *fakeStock) set(fn func()) { f.mu.Lock(); fn(); f.mu.Unlock() }

func (f *fakeStock) Available(_ context.Context, _ id.Workspace, g inventory.GroupKey) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	eligible, held := f.stock[g], f.heldQty(g)
	if held > eligible {
		return 0, nil
	}
	return eligible - held, nil
}

func (f *fakeStock) Reserve(_ context.Context, ws id.Workspace, req inventory.ReserveRequest) (id.Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := ws.String() + ":" + req.IdempotencyKey
	digest := fmt.Sprintf("%v%d", req.Group, req.Quantity)
	if h, ok := f.byKey[key]; ok {
		if h.digest == digest {
			return h.res.ID, nil
		}
		return id.Reservation{}, inventory.ErrConflict
	}
	if req.Quantity == 0 || req.Quantity > inventory.MaxQuantity {
		return id.Reservation{}, inventory.ErrInvalid
	}
	if f.loseRaceFor != 0 && f.loseRaceFor == req.Group.TypeID {
		return id.Reservation{}, &inventory.InsufficientError{Available: 0}
	}
	eligible, heldNow := f.stock[req.Group], f.heldQty(req.Group)
	var avail uint64
	if eligible > heldNow {
		avail = eligible - heldNow
	}
	if avail < req.Quantity {
		return id.Reservation{}, &inventory.InsufficientError{Available: avail}
	}
	f.n++
	rid, _ := id.ParseReservation(fmt.Sprintf("%032x", f.n+1_000_000))
	h := &held{digest: digest, res: inventory.Reservation{ID: rid, Group: req.Group, Quantity: req.Quantity, State: inventory.Active}}
	f.byKey[key], f.byID[rid.String()] = h, h
	if f.commitThenFailFor != 0 && f.commitThenFailFor == req.Group.TypeID {
		return id.Reservation{}, inventory.ErrUnavailable
	}
	return rid, nil
}

func (f *fakeStock) finish(rid id.Reservation, target inventory.State) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSettle {
		return inventory.ErrUnavailable
	}
	h, ok := f.byID[rid.String()]
	if !ok {
		return inventory.ErrNotFound
	}
	switch {
	case h.res.State == inventory.Active:
		h.res.State = target
		return nil
	case h.res.State == target:
		return nil
	}
	return inventory.ErrWrongState
}

func (f *fakeStock) Release(_ context.Context, _ id.Workspace, r id.Reservation) error {
	return f.finish(r, inventory.Released)
}
func (f *fakeStock) Consume(_ context.Context, _ id.Workspace, r id.Reservation) error {
	return f.finish(r, inventory.Consumed)
}

type rig struct {
	t     *testing.T
	pool  *pg.Pool
	conn  *pgx.Conn
	store *pgstore.Store
	stock *fakeStock
	clk   *clock.Manual
	svc   *application.Service
}

func openPool(t *testing.T, url string) *pg.Pool {
	t.Helper()
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(url), MaxConns: 24, AcquireTimeout: 10 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 10 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func newRig(t *testing.T, stock map[id.Type]uint64, plansEnabled bool) *rig {
	t.Helper()
	db := pgtest.Migrated(t)
	r := &rig{t: t, pool: openPool(t, db.URL), conn: pgtest.Connect(t, db), clk: clock.NewManual(start), stock: newFakeStock(stock)}
	r.store = pgstore.New(r.pool)
	r.svc = r.service(plansEnabled)
	for _, w := range []string{wsA, wsB} {
		r.exec(`INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, w)
	}
	return r
}

// service is another service over the same database and stock, with its own freeze setting.
func (r *rig) service(plansEnabled bool) *application.Service {
	return application.New(r.store, r.stock, r.clk, &hexIDs{}, application.Settings{PlansEnabled: plansEnabled}, nil)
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

func (r *rig) plus(secs int) clock.Millis { return r.clk.Now().Plus(time.Duration(secs) * time.Second) }

// original is an original (ME 0): 100 Tritanium and 10 Pyerite per run, one product per run.
func original() industry.NewBlueprint {
	owner := id.NewCharacter(character)
	return industry.NewBlueprint{
		BlueprintType: product + 1, ProductType: product, ProductPerRun: 1, Kind: industry.Original,
		Owner: &owner, RecipeVersion: "test-recipe-1",
		Materials: []industry.Material{{Type: tritanium, Base: 100}, {Type: pyerite, Base: 10}},
	}
}

func copyWith(runs uint64) industry.NewBlueprint {
	b := original()
	b.Kind, b.RunsRemaining = industry.Copy, &runs
	return b
}

func planFor(blueprintID string, runs uint64) industry.NewPlan {
	return industry.NewPlan{BlueprintID: blueprintID, Name: "Test build", Runs: runs, Source: charSource(), LocationID: home}
}
