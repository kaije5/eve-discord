package pgstore_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/inventory"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/logistics/domain"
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

	tritanium = id.Type(34)
	pyerite   = id.Type(35)
	mystery   = id.Type(99) // no volume in the static data

	char      = 2_112_625_428
	otherChar = 2_112_625_999
	jita      = 60_003_760
)

var start = clock.Millis(1_000 * 86_400_000)

// stock is the consumer's own double of inventory: a ledger that honours idempotency keys, counts
// active holds against what is free and consumes stock on pickup.
type stock struct {
	mu          sync.Mutex
	onHand      map[inventory.GroupKey]uint64
	byKey       map[string]id.Reservation
	res         map[id.Reservation]*held
	n           int
	failRelease func(id.Reservation) error
	failReserve func(inventory.ReserveRequest) error
	consumes    int
}

type held struct {
	req   inventory.ReserveRequest
	state inventory.State
}

func newStock() *stock {
	return &stock{onHand: map[inventory.GroupKey]uint64{}, byKey: map[string]id.Reservation{}, res: map[id.Reservation]*held{}}
}

func (s *stock) free(g inventory.GroupKey) uint64 {
	used := uint64(0)
	for _, h := range s.res {
		if h.state == inventory.Active && h.req.Group == g {
			used += h.req.Quantity
		}
	}
	if s.onHand[g] < used {
		return 0
	}
	return s.onHand[g] - used
}

func (s *stock) set(g inventory.GroupKey, n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onHand[g] = n
}

func (s *stock) Reserve(_ context.Context, _ actor.Actor, r inventory.ReserveRequest) (inventory.Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failReserve != nil {
		if err := s.failReserve(r); err != nil {
			return inventory.Reservation{}, err
		}
	}
	if rid, ok := s.byKey[r.IdempotencyKey]; ok {
		h := s.res[rid]
		if h.req != r {
			return inventory.Reservation{}, inventory.ErrConflict
		}
		return inventory.Reservation{ID: rid, Group: r.Group, Quantity: r.Quantity, State: h.state}, nil
	}
	if free := s.free(r.Group); free < r.Quantity {
		return inventory.Reservation{}, &inventory.InsufficientError{Available: free}
	}
	s.n++
	rid, err := id.ParseReservation(fmt.Sprintf("%032x", s.n))
	if err != nil {
		return inventory.Reservation{}, err
	}
	s.byKey[r.IdempotencyKey] = rid
	s.res[rid] = &held{req: r, state: inventory.Active}
	return inventory.Reservation{ID: rid, Group: r.Group, Quantity: r.Quantity, State: inventory.Active}, nil
}

func (s *stock) Release(_ context.Context, _ actor.Actor, rid id.Reservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failRelease != nil {
		if err := s.failRelease(rid); err != nil {
			return err
		}
	}
	h, ok := s.res[rid]
	switch {
	case !ok:
		return inventory.ErrNotFound
	case h.state == inventory.Consumed:
		return inventory.ErrWrongState
	}
	h.state = inventory.Released
	return nil
}

func (s *stock) Consume(_ context.Context, _ actor.Actor, rid id.Reservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.res[rid]
	switch {
	case !ok:
		return inventory.ErrNotFound
	case h.state == inventory.Released:
		return inventory.ErrWrongState
	case h.state == inventory.Consumed:
		return nil
	}
	h.state = inventory.Consumed
	s.consumes++
	s.onHand[h.req.Group] -= h.req.Quantity
	return nil
}

func (s *stock) Available(_ context.Context, _ actor.Actor, g inventory.GroupKey) (inventory.Availability, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.onHand[g]; !ok {
		return inventory.Availability{}, inventory.ErrNotFound
	}
	return inventory.Availability{Eligible: s.onHand[g], Available: s.free(g)}, nil
}

func (s *stock) count(state inventory.State) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, h := range s.res {
		if h.state == state {
			n++
		}
	}
	return n
}

func (s *stock) state(rid string) inventory.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, _ := id.ParseReservation(rid)
	if h, ok := s.res[r]; ok {
		return h.state
	}
	return 0
}

type volumes map[id.Type]uint64

func (v volumes) Volume(_ context.Context, t id.Type) (uint64, bool, error) {
	n, ok := v[t]
	return n, ok, nil
}

type names map[id.Type]string

func (n names) ItemName(_ context.Context, t id.Type) (string, bool, error) {
	s, ok := n[t]
	return s, ok, nil
}

type rig struct {
	t     *testing.T
	db    pgtest.Database
	conn  *pgx.Conn
	pool  *pg.Pool
	store *pgstore.Store
	clk   *clock.Manual
	inv   *stock
	svc   *application.Service
	a, b  actor.Actor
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
	r := &rig{t: t, db: db, conn: pgtest.Connect(t, db), clk: clock.NewManual(start), inv: newStock(),
		a: actors.For(t, wsA), b: actors.For(t, wsB)}
	r.pool = openPool(t, db)
	r.store = pgstore.New(r.pool)
	for _, w := range []string{wsA, wsB} {
		r.exec(`INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, w)
	}
	r.svc = r.service(true)
	return r
}

func (r *rig) service(dispatch bool) *application.Service {
	r.t.Helper()
	svc, err := application.New(application.Deps{
		Store: r.store, Stock: r.inv,
		Volumes: volumes{tritanium: 10_000, pyerite: 20_000},
		Catalog: names{tritanium: "Tritanium"},
		Clock:   r.clk, IDs: id.NewSequence("logistics-test"),
		ActorFor: func(w id.Workspace) actor.Actor { return actors.For(r.t, w.String()) },
		Settings: application.Settings{DispatchEnabled: dispatch, ExitStaleAfter: 2 * time.Hour},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return svc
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

func group(t id.Type, c uint64) inventory.GroupKey {
	return inventory.GroupKey{Source: inventory.CharacterSource(id.NewCharacter(c)), LocationID: jita, TypeID: t}
}

// must returns v or fails the test through a panic, which the test runner reports with a stack.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// trip makes a draft trip with one 1 m3 hold (100 Tritanium at 0.01 m3).
func (r *rig) trip() application.TripView {
	r.t.Helper()
	ctx := context.Background()
	v := must(r.svc.Create(ctx, r.a, application.NewTrip{Name: "Run", OriginLabel: "Jita", DestinationLabel: "Home"}))
	return must(r.svc.AddHold(ctx, r.a, v.ID, v.Version, application.HoldSpec{Name: "Hold", CapacityMicroM3: 1_000_000}))
}

func (r *rig) addLine(v application.TripView, l application.NewLine) application.TripView {
	r.t.Helper()
	l.HoldID = v.Holds[0].ID
	return must(r.svc.AddLine(context.Background(), r.a, v.ID, v.Version, l))
}

func outbound(t id.Type, c, qty uint64) application.NewLine {
	g := group(t, c)
	return application.NewLine{Leg: domain.Outbound, TypeID: t, Quantity: qty, Source: &g}
}

func inbound(t id.Type, qty uint64, ref string) application.NewLine {
	return application.NewLine{Leg: domain.Return, TypeID: t, Quantity: qty, RequirementRef: ref}
}

type stockLines []application.StockLine

func (s stockLines) Lines(context.Context, actor.Actor) ([]application.StockLine, error) {
	return s, nil
}

// serviceWithLines is a service whose stock overview is fixed, for suggestions.
func (r *rig) serviceWithLines(lines []application.StockLine) *application.Service {
	r.t.Helper()
	svc, err := application.New(application.Deps{
		Store: r.store, Stock: r.inv, StockLines: stockLines(lines),
		Volumes: volumes{tritanium: 10_000, pyerite: 20_000}, Catalog: names{tritanium: "Tritanium"},
		Clock: r.clk, IDs: id.NewSequence("logistics-test-2"),
		ActorFor: func(w id.Workspace) actor.Actor { return actors.For(r.t, w.String()) },
		Settings: application.Settings{DispatchEnabled: true, ExitStaleAfter: 2 * time.Hour},
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return svc
}

func workspace(raw string) id.Workspace {
	w, err := id.ParseWorkspace(raw)
	if err != nil {
		panic(err)
	}
	return w
}
