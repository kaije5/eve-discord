package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/actor"
	"github.com/kaije5/eve-discord/backend/internal/kernel/authority"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/colonies"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/notify"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/colonies/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const (
	wsA       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wsB       = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	char      = 2_112_625_428
	planet    = 40_000_001
	ore       = id.Type(2268)
	t0        = clock.Millis(1_800_000_000_000)
	hour      = time.Hour
	staleness = 6 * time.Hour
)

func workspace(raw string) id.Workspace {
	w, err := id.ParseWorkspace(raw)
	if err != nil {
		panic(err)
	}
	return w
}

type hexIDs struct{ n atomic.Int64 }

// Hex returns a unique 32-hex-character identifier.
func (h *hexIDs) Hex() string { return fmt.Sprintf("%032x", h.n.Add(1)) }

type rig struct {
	t     *testing.T
	store *pgstore.Store
	conn  *pgx.Conn
	clk   *clock.Manual
	svc   *application.Service
	ids   *hexIDs
	book  *domain.Book
}

func setup(t *testing.T) *rig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 24, AcquireTimeout: 10 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 10 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := &rig{t: t, conn: pgtest.Connect(t, db), clk: clock.NewManual(t0), ids: &hexIDs{}}
	r.store = pgstore.New(pool, r.ids)
	// Recipe 77: 10 of type 101 and 20 of type 102 make 5 of type 200 in 1800 seconds.
	book, err := domain.NewBook("test", []domain.NewRecipe{{ID: 77, Recipe: domain.Recipe{CycleSecs: 1800,
		Inputs: []domain.Stack{{Type: 101, Amount: 10}, {Type: 102, Amount: 20}}, Output: domain.Stack{Type: 200, Amount: 5}}}})
	if err != nil {
		t.Fatal(err)
	}
	r.book = book
	r.svc = application.NewService(r.store, book, r.clk, r.ids, application.Options{Enabled: true, StaleAfter: staleness})
	for _, w := range []string{wsA, wsB} {
		r.exec(`INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, w)
	}
	return r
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

func (r *rig) actor(w string) actor.Actor { return authority.Mint(workspace(w)) }

func at(d time.Duration) clock.Millis { return t0.Plus(d) }
func ptr[T any](v T) *T               { return &v }

// colony is one colony: an extractor (pin 1) expiring at expiry and routed to a storage pin (2)
// whose contents are observed, and a factory (3) with no recipe set.
func colony(character uint64, planetID uint64, expiry *clock.Millis) domain.Layout {
	return domain.Layout{
		Character: id.NewCharacter(character), PlanetID: planetID, PlanetType: "barren", SolarSystemID: 30_000_001,
		UpgradeLevel: 4, LastUpdate: at(-hour),
		Pins: []domain.Pin{
			{PinID: 1, Type: 2848, Role: domain.RoleExtractor, Extractor: domain.Extractor{Product: ptr(ore), CycleSecs: 1800,
				QtyPerCycle: 100, Heads: 4, Install: ptr(at(-hour)), Expiry: expiry}},
			{PinID: 2, Type: 2473, Contents: domain.Contents{Observed: true, Stacks: []domain.Stack{{Type: ore, Amount: 300}}}},
			{PinID: 3, Type: 2470, Role: domain.RoleFactory, Contents: domain.Contents{Observed: true}},
		},
		Routes: []domain.Route{{RouteID: 10, Source: 1, Destination: 2, ContentType: ore, Quantity: 100}},
	}
}

func (r *rig) commit(w string, c uint64, now clock.Millis, layouts ...domain.Layout) {
	r.t.Helper()
	if err := r.store.CommitLayouts(context.Background(), workspace(w), id.NewCharacter(c), layouts, now, now); err != nil {
		r.t.Fatal(err)
	}
}

func reminders(r *rig, w, state string) int {
	return r.count(`SELECT COUNT(*) FROM colonies_reminders WHERE workspace_id = $1 AND state = $2`, w, state)
}

// ---- store

func TestLayoutRoundTripKeepsUnobservedApartFromEmptyContents(t *testing.T) {
	r := setup(t)
	l := colony(char, planet, ptr(at(30*hour)))
	r.commit(wsA, char, t0, l)
	got, err := r.store.Layouts(context.Background(), workspace(wsA))
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %v", got, err)
	}
	if got[0].ObservedAt != t0 {
		t.Fatalf("observed at %d", got[0].ObservedAt)
	}
	pins := got[0].Layout.Pins
	if pins[0].Contents.Observed {
		t.Fatal("the extractor's contents were never observed")
	}
	if !pins[2].Contents.Observed || len(pins[2].Contents.Stacks) != 0 {
		t.Fatalf("observed empty stays observed: %+v", pins[2].Contents)
	}
	if len(pins[1].Contents.Stacks) != 1 || pins[1].Contents.Stacks[0].Amount != 300 {
		t.Fatalf("stacks %+v", pins[1].Contents)
	}
	if e := pins[0].Extractor; e.Expiry == nil || *e.Expiry != at(30*hour) || e.QtyPerCycle != 100 || e.Heads != 4 || *e.Product != ore {
		t.Fatalf("extractor %+v", e)
	}
	if len(got[0].Layout.Routes) != 1 || got[0].Layout.Routes[0].Quantity != 100 {
		t.Fatalf("routes %+v", got[0].Layout.Routes)
	}
}

func TestCommitIsAtomicAFailedLayoutLeavesTheOldOnesInPlace(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	bad := colony(char, planet+1, nil)
	bad.Routes = append(bad.Routes, bad.Routes[0]) // duplicate route id
	err := r.store.CommitLayouts(context.Background(), workspace(wsA), id.NewCharacter(char), []domain.Layout{colony(char, planet+2, nil), bad}, at(time.Minute), at(time.Minute))
	if err == nil {
		t.Fatal("a duplicate route cannot commit")
	}
	got, _ := r.store.Layouts(context.Background(), workspace(wsA))
	if len(got) != 1 || got[0].Layout.PlanetID != planet || got[0].ObservedAt != t0 {
		t.Fatalf("the old layout must be untouched: %+v", got)
	}
}

func TestCommitToAMissingWorkspaceIsNotFound(t *testing.T) {
	r := setup(t)
	err := r.store.CommitLayouts(context.Background(), workspace(strings.Repeat("c", 32)), id.NewCharacter(char), nil, t0, t0)
	if !errors.Is(err, colonies.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestAnEmptyReadClearsTheColoniesAndClosesTheirReminders(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	if reminders(r, wsA, "pending") != 2 {
		t.Fatal("two leads")
	}
	r.commit(wsA, char, at(time.Minute))
	got, _ := r.store.Layouts(context.Background(), workspace(wsA))
	if len(got) != 0 || reminders(r, wsA, "pending") != 0 || reminders(r, wsA, "closed") != 2 {
		t.Fatalf("layouts %d pending %d closed %d", len(got), reminders(r, wsA, "pending"), reminders(r, wsA, "closed"))
	}
	if r.count(`SELECT COUNT(*) FROM colonies_observations WHERE workspace_id = $1`, wsA) != 1 {
		t.Fatal("the empty read is still an observation")
	}
}

func TestReplayCreatesNoSecondReminder(t *testing.T) {
	r := setup(t)
	l := colony(char, planet, ptr(at(30*hour)))
	r.commit(wsA, char, t0, l)
	r.commit(wsA, char, at(time.Minute), l)
	if n := r.count(`SELECT COUNT(*) FROM colonies_reminders WHERE workspace_id = $1`, wsA); n != 2 {
		t.Fatalf("%d reminders", n)
	}
}

func TestRestartClosesTheOldRemindersAndCreatesNewOnes(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	r.commit(wsA, char, at(time.Minute), colony(char, planet, ptr(at(80*hour))))
	if reminders(r, wsA, "pending") != 2 || reminders(r, wsA, "closed") != 2 {
		t.Fatalf("pending %d closed %d", reminders(r, wsA, "pending"), reminders(r, wsA, "closed"))
	}
	if r.count(`SELECT COUNT(*) FROM colonies_reminders WHERE state = 'pending' AND expiry_at = $1`, int64(at(80*hour))) != 2 {
		t.Fatal("pending reminders belong to the new expiry")
	}
}

func TestAnAlreadyExpiredExtractorGetsNoReminder(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(-time.Minute))), colony(char, planet+1, nil))
	if n := r.count(`SELECT COUNT(*) FROM colonies_reminders`); n != 0 {
		t.Fatalf("%d reminders", n)
	}
}

func TestWorkspacesNeverSeeEachOthersColonies(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	got, err := r.store.Layouts(context.Background(), workspace(wsB))
	if err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := r.svc.ProposePickup(context.Background(), r.actor(wsB), id.NewCharacter(char), planet, ore, 10); !errors.Is(err, colonies.ErrNotFound) {
		t.Fatalf("another workspace cannot propose: %v", err)
	}
}

func TestConcurrentWritersNeverShowMixedObservations(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var bad atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= 25; i++ {
			l := colony(char, planet, ptr(at(time.Duration(30+i)*hour)))
			l.Pins[1].Contents.Stacks[0].Amount = uint64(1000 + i)
			if err := r.store.CommitLayouts(context.Background(), workspace(wsA), id.NewCharacter(char), []domain.Layout{l}, at(time.Duration(i)*time.Minute), at(time.Duration(i)*time.Minute)); err != nil {
				bad.Add(1000)
			}
		}
		close(stop)
	}()
	for done := false; !done; {
		select {
		case <-stop:
			done = true
		default:
		}
		got, err := r.store.Layouts(context.Background(), workspace(wsA))
		if err != nil || len(got) != 1 {
			bad.Add(1)
			continue
		}
		// The expiry and the storage amount are written together: a read sees one commit.
		hours := int64(*got[0].Layout.Pins[0].Extractor.Expiry-t0) / int64(time.Hour/time.Millisecond)
		if got[0].Layout.Pins[1].Contents.Stacks[0].Amount != 1000+uint64(hours-30) && hours != 30 {
			bad.Add(1)
		}
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d inconsistent reads or failed commits", bad.Load())
	}
}

// ---- service

func TestForecastIsAssumedStorageIsObserved(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	o, err := r.svc.Overview(context.Background(), r.actor(wsA))
	if err != nil || len(o.Colonies) != 1 {
		t.Fatalf("%v %v", o, err)
	}
	var extraction *colonies.ExpectedLine
	for i, e := range o.Colonies[0].Expected {
		if e.Kind == colonies.Extraction {
			extraction = &o.Colonies[0].Expected[i]
		}
	}
	// 30 h left at 30 minutes a cycle is 60 whole cycles of 100.
	if extraction == nil || extraction.Quantity.Basis != colonies.BasisAssumed || *extraction.Quantity.Amount != 6000 || extraction.ObservedAt != t0 {
		t.Fatalf("extraction forecast %+v", extraction)
	}
	if !o.Colonies[0].Pins[1].Contents.Observed {
		t.Fatal("storage contents are what ESI said")
	}
}

func TestUncertainStorageIsFlaggedNotZero(t *testing.T) {
	r := setup(t)
	l := colony(char, planet, ptr(at(30*hour)))
	l.Pins[1].Contents = domain.Contents{} // storage never observed
	r.commit(wsA, char, t0, l)
	o, _ := r.svc.Overview(context.Background(), r.actor(wsA))
	found := false
	for _, f := range o.Colonies[0].Flags {
		found = found || f.Kind == colonies.StorageUncertain
	}
	if !found {
		t.Fatalf("flags %+v", o.Colonies[0].Flags)
	}
}

func TestProposalsAreBoundedAndLabeled(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx, a, c := context.Background(), r.actor(wsA), id.NewCharacter(char)
	// 300 observed in storage, 6000 expected.
	p, err := r.svc.ProposePickup(ctx, a, c, planet, ore, 250)
	if err != nil || p.Proposed.Basis != colonies.BasisObserved || *p.Proposed.Amount != 250 || p.State != application.Proposed {
		t.Fatalf("observed part: %+v %v", p, err)
	}
	p, err = r.svc.ProposePickup(ctx, a, c, planet, ore, 2000)
	if err != nil || p.Proposed.Basis != colonies.BasisAssumed {
		t.Fatalf("above the observed part is assumed: %+v %v", p, err)
	}
	for _, q := range []uint64{0, 6301} {
		if _, err := r.svc.ProposePickup(ctx, a, c, planet, ore, q); !errors.Is(err, colonies.ErrInvalid) {
			t.Fatalf("quantity %d: %v", q, err)
		}
	}
	if _, err := r.svc.ProposePickup(ctx, a, c, planet, id.Type(34), 1); !errors.Is(err, colonies.ErrInvalid) {
		t.Fatalf("a type the colony does not hold: %v", err)
	}
	if _, err := r.svc.ProposePickup(ctx, a, c, planet+9, ore, 1); !errors.Is(err, colonies.ErrNotFound) {
		t.Fatalf("an unknown planet: %v", err)
	}
}

func TestAProposalIsNotAMovementUntilConfirmed(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx, a := context.Background(), r.actor(wsA)
	p, err := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 250)
	if err != nil {
		t.Fatal(err)
	}
	moved, _ := r.svc.Collected(ctx, workspace(wsA))
	if len(moved) != 0 {
		t.Fatalf("a proposal moved %+v", moved)
	}
	r.clk.Advance(time.Minute)
	c, err := r.svc.ConfirmPickup(ctx, a, p.ID, 240, "key-1")
	if err != nil || c.State != application.Confirmed || *c.Collected != 240 || *c.ConfirmedAt != at(time.Minute) {
		t.Fatalf("%+v %v", c, err)
	}
	moved, _ = r.svc.Collected(ctx, workspace(wsA))
	if len(moved) != 1 || moved[0].Quantity != 240 || moved[0].PickupID != p.ID || moved[0].Type != ore {
		t.Fatalf("receipt %+v", moved)
	}
}

func TestConfirmingTwiceWithTheSameKeyReturnsTheSameReceipt(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx, a := context.Background(), r.actor(wsA)
	p, _ := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 250)
	first, err := r.svc.ConfirmPickup(ctx, a, p.ID, 240, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Hour)
	again, err := r.svc.ConfirmPickup(ctx, a, p.ID, 240, "key-1")
	if err != nil || *again.ConfirmedAt != *first.ConfirmedAt || *again.Collected != 240 {
		t.Fatalf("a repeat is the same receipt: %+v %v", again, err)
	}
	if _, err := r.svc.ConfirmPickup(ctx, a, p.ID, 100, "key-1"); !errors.Is(err, colonies.ErrConflict) {
		t.Fatalf("same key, other amount: %v", err)
	}
	if _, err := r.svc.ConfirmPickup(ctx, a, p.ID, 240, "key-2"); !errors.Is(err, colonies.ErrWrongState) {
		t.Fatalf("other key on a confirmed pickup: %v", err)
	}
	moved, _ := r.svc.Collected(ctx, workspace(wsA))
	if len(moved) != 1 || moved[0].Quantity != 240 {
		t.Fatalf("one movement: %+v", moved)
	}
}

func TestOneKeyCannotConfirmTwoPickups(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx, a := context.Background(), r.actor(wsA)
	p1, _ := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 10)
	p2, _ := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 20)
	if _, err := r.svc.ConfirmPickup(ctx, a, p1.ID, 10, "same"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.ConfirmPickup(ctx, a, p2.ID, 20, "same"); !errors.Is(err, colonies.ErrConflict) {
		t.Fatalf("got %v", err)
	}
	moved, _ := r.svc.Collected(ctx, workspace(wsA))
	if len(moved) != 1 {
		t.Fatalf("%+v", moved)
	}
}

func TestConcurrentConfirmationsMoveOnePickupOnce(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx, a := context.Background(), r.actor(wsA)
	p, _ := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 250)
	var wg sync.WaitGroup
	results := make([]error, 12)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = r.svc.ConfirmPickup(ctx, a, p.ID, 240, fmt.Sprintf("key-%d", i%2))
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range results {
		if err == nil {
			ok++
		} else if !errors.Is(err, colonies.ErrWrongState) {
			t.Fatalf("unexpected %v", err)
		}
	}
	// Same-key repeats succeed with the receipt; the other key is refused.
	moved, _ := r.svc.Collected(ctx, workspace(wsA))
	if len(moved) != 1 || ok < 1 {
		t.Fatalf("movements %d ok %d", len(moved), ok)
	}
}

func TestAnotherWorkspaceCannotConfirmMyPickup(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx := context.Background()
	p, _ := r.svc.ProposePickup(ctx, r.actor(wsA), id.NewCharacter(char), planet, ore, 10)
	if _, err := r.svc.ConfirmPickup(ctx, r.actor(wsB), p.ID, 10, "k"); !errors.Is(err, colonies.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestConfirmationInputIsValidated(t *testing.T) {
	r := setup(t)
	ctx, a := context.Background(), r.actor(wsA)
	for _, c := range []struct {
		key string
		n   uint64
	}{{"", 1}, {strings.Repeat("k", 129), 1}, {"k", 1_000_000_000_001}} {
		if _, err := r.svc.ConfirmPickup(ctx, a, "x", c.n, c.key); !errors.Is(err, colonies.ErrInvalid) {
			t.Fatalf("%+v: %v", c, err)
		}
	}
	if _, err := r.svc.ConfirmPickup(ctx, a, strings.Repeat("0", 32), 1, "k"); !errors.Is(err, colonies.ErrNotFound) {
		t.Fatalf("unknown pickup: %v", err)
	}
}

func TestSwitchedOffRefusesButConfirmedPickupsStayReadable(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx, a := context.Background(), r.actor(wsA)
	p, _ := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 10)
	if _, err := r.svc.ConfirmPickup(ctx, a, p.ID, 10, "k"); err != nil {
		t.Fatal(err)
	}
	off := application.NewService(r.store, r.book, r.clk, r.ids, application.Options{Enabled: false, StaleAfter: staleness})
	if _, err := off.Overview(ctx, a); !errors.Is(err, colonies.ErrDisabled) {
		t.Fatalf("overview: %v", err)
	}
	if _, err := off.Expected(ctx, workspace(wsA)); !errors.Is(err, colonies.ErrDisabled) {
		t.Fatalf("expected: %v", err)
	}
	if _, err := off.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 1); !errors.Is(err, colonies.ErrDisabled) {
		t.Fatalf("propose: %v", err)
	}
	moved, err := off.Collected(ctx, workspace(wsA))
	if err != nil || len(moved) != 1 {
		t.Fatalf("the record stays readable: %v %v", moved, err)
	}
}

func TestProposalRacingACharacterRemovalLeavesNoOrphan(t *testing.T) {
	for round := 0; round < 10; round++ {
		r := setup(t)
		r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
		e := application.NewEraser(r.store)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = r.svc.ProposePickup(context.Background(), r.actor(wsA), id.NewCharacter(char), planet, ore, 10)
		}()
		go func() {
			defer wg.Done()
			if err := e.CharacterRemoved(context.Background(), workspace(wsA), id.NewCharacter(char)); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		if n := r.count(`SELECT COUNT(*) FROM colonies_pickups WHERE workspace_id = $1 AND character_id = $2`, wsA, int64(char)); n != 0 {
			t.Fatalf("round %d: %d pickups survive the removal", round, n)
		}
	}
}

func TestPickupsAreListedOldestFirst(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx, a := context.Background(), r.actor(wsA)
	var ids []string
	for i := 1; i <= 3; i++ {
		r.clk.Advance(time.Second)
		p, err := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, uint64(i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, p.ID)
	}
	o, _ := r.svc.Overview(ctx, a)
	for i, p := range o.Pickups {
		if p.ID != ids[i] {
			t.Fatalf("order %v", o.Pickups)
		}
	}
}

// ---- reminders over the real queue

type fixedDirectory struct{ user *id.DiscordUser }

func (d fixedDirectory) DiscordUser(context.Context, id.Workspace) (*id.DiscordUser, error) {
	return d.user, nil
}

type allowAll struct{}

func (allowAll) Permission(context.Context, id.DiscordUser) (application.Permission, error) {
	return application.Allowed, nil
}
func (allowAll) Block(context.Context, id.DiscordUser, application.BlockReason, clock.Millis) error {
	return nil
}

type recorder struct {
	mu   sync.Mutex
	sent []notify.DirectMessage
	err  error
}

func (s *recorder) SendDirect(_ context.Context, _ id.DiscordUser, m notify.DirectMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, m)
	return s.err
}

func (r *rig) runner(sink application.Sink, enabled bool) *application.ReminderRunner {
	u := id.NewDiscordUser(4242)
	return application.NewReminderRunner(r.store, r.clk, sink, allowAll{}, fixedDirectory{&u}, enabled)
}

func TestReminderIsSentOnceInTheLeadWindowAndNeverAfterARestart(t *testing.T) {
	r := setup(t)
	sink := &recorder{}
	run := r.runner(sink, true)
	ctx := context.Background()
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))

	rep, err := run.RunOnce(ctx)
	if err != nil || rep != (application.ReminderReport{}) {
		t.Fatalf("30 h out nothing is due: %+v %v", rep, err)
	}
	r.clk.Advance(7 * hour) // 23 h left: the 24 h lead has begun
	rep, err = run.RunOnce(ctx)
	if err != nil || rep.Sent != 1 || len(sink.sent) != 1 || !strings.Contains(sink.sent[0].Body, "less than 24 hours left") {
		t.Fatalf("24 h reminder: %+v %v %v", rep, err, sink.sent)
	}
	rep, _ = run.RunOnce(ctx)
	if rep.Sent != 0 || len(sink.sent) != 1 {
		t.Fatal("never sent twice")
	}
	// The pilot restarts the extractor in game: the next sync shows a new expiry.
	r.commit(wsA, char, r.clk.Now(), colony(char, planet, ptr(at(90*hour))))
	r.clk.Advance(21*hour + 30*time.Minute) // 1 h 30 min before the OLD expiry
	rep, _ = run.RunOnce(ctx)
	if rep.Sent != 0 || len(sink.sent) != 1 {
		t.Fatalf("the old extractor's 2 h reminder must never go out: %+v", rep)
	}
	if reminders(r, wsA, "closed") < 1 {
		t.Fatal("the old reminders are closed")
	}
}

func TestReminderForAnExtractorThatExpiredIsClosedUnsent(t *testing.T) {
	r := setup(t)
	sink := &recorder{}
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(3*hour))))
	r.clk.Advance(4 * hour)
	rep, err := r.runner(sink, true).RunOnce(context.Background())
	if err != nil || rep.Sent != 0 || rep.Skipped < 1 || len(sink.sent) != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	if reminders(r, wsA, "pending") != 0 {
		t.Fatal("nothing stays pending")
	}
}

func TestDisabledRemindersChangeNothing(t *testing.T) {
	r := setup(t)
	sink := &recorder{}
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(time.Hour))))
	rep, err := r.runner(sink, false).RunOnce(context.Background())
	if err != nil || rep != (application.ReminderReport{}) || len(sink.sent) != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	if r.count(`SELECT COUNT(*) FROM colonies_reminders WHERE claimed_until IS NOT NULL OR state <> 'pending'`) != 0 {
		t.Fatal("nothing claimed or closed")
	}
}

func TestStoppingRemindersAndStartingThemAgainKeepsConfirmedPickups(t *testing.T) {
	r := setup(t)
	ctx, a := context.Background(), r.actor(wsA)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(time.Hour))))
	p, err := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.ConfirmPickup(ctx, a, p.ID, 9, "k1"); err != nil {
		t.Fatal(err)
	}
	// Reminders are off, time passes beyond the expiry, they are switched on again.
	if _, err := r.runner(&recorder{}, false).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(3 * hour)
	if _, err := r.runner(&recorder{}, true).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT COUNT(*) FROM colonies_pickups WHERE workspace_id = $1 AND state = 'confirmed' AND collected = 9`, wsA); n != 1 {
		t.Fatalf("confirmed pickups after the reminders stopped and restarted = %d, want 1", n)
	}
}

func TestTransientFailureKeepsTheReminderForALaterRun(t *testing.T) {
	r := setup(t)
	sink := &recorder{err: notify.Transient("5xx")}
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(time.Hour))))
	run := r.runner(sink, true)
	rep, err := run.RunOnce(context.Background())
	// One hour out, both leads' windows have begun: the 24 h reminder is covered by the 2 h one
	// and closes unsent; the 2 h one waits for a later run.
	if err != nil || rep.Deferred != 1 || rep.Skipped != 1 || reminders(r, wsA, "pending") != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	sink.err = nil
	rep, _ = run.RunOnce(context.Background())
	if rep.Sent != 1 || sink.sent[0].Nonce != sink.sent[1].Nonce {
		t.Fatalf("the retry carries the same nonce: %+v %v", rep, sink.sent)
	}
}

func TestAClaimBlocksAnotherRunUntilItsLeaseEnds(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(time.Hour))))
	ctx := context.Background()
	first, err := r.store.Claim(ctx, t0, t0.Plus(5*time.Minute), 200)
	if err != nil || len(first) != 2 { // both leads' windows have begun
		t.Fatalf("%v %v", first, err)
	}
	second, _ := r.store.Claim(ctx, t0, t0.Plus(5*time.Minute), 200)
	if len(second) != 0 {
		t.Fatal("a held claim is not taken again")
	}
	later, _ := r.store.Claim(ctx, t0.Plus(6*time.Minute), t0.Plus(11*time.Minute), 200)
	if len(later) != 2 {
		t.Fatal("an expired lease is taken over")
	}
}

// ---- erasure

func seedPickup(r *rig, w string, c int64) {
	r.exec(`INSERT INTO colonies_pickups (pickup_id, workspace_id, character_id, planet_id, type_id,
proposed_amount, proposed_basis, state, proposed_at) VALUES ($1, $2, $3, $4, 2268, 5, 'assumed', 'proposed', 0)`,
		r.ids.Hex(), w, c, int64(planet))
}

func seed(r *rig, w string, c uint64) {
	r.commit(w, c, t0, colony(c, planet, ptr(at(30*hour))))
	seedPickup(r, w, int64(c))
}

var colonyTables = []string{"colonies_layouts", "colonies_pins", "colonies_pin_contents", "colonies_routes", "colonies_reminders", "colonies_pickups", "colonies_observations"}

func (r *rig) rows(table, w string) int {
	return r.count(`SELECT COUNT(*) FROM `+table+` WHERE workspace_id = $1`, w)
}

func TestErasingOneWorkspaceRemovesEveryRowOfThatWorkspaceOnly(t *testing.T) {
	r := setup(t)
	seed(r, wsA, 1)
	seed(r, wsB, 1)
	e := application.NewEraser(r.store)
	n, err := e.EraseWorkspace(context.Background(), workspace(wsA))
	if err != nil || n == 0 {
		t.Fatalf("%d %v", n, err)
	}
	for _, tbl := range colonyTables {
		if r.rows(tbl, wsA) != 0 {
			t.Errorf("%s still holds rows of the erased workspace", tbl)
		}
		if r.rows(tbl, wsB) == 0 {
			t.Errorf("%s lost rows of the other workspace", tbl)
		}
	}
	if n, err := e.EraseWorkspace(context.Background(), workspace(wsA)); err != nil || n != 0 {
		t.Fatalf("the second erase is a no-op: %d %v", n, err)
	}
	if e.Module() != "colonies" {
		t.Fatal(e.Module())
	}
}

func TestDeletingTheWorkspaceRowCascadesWithoutAnEraser(t *testing.T) {
	r := setup(t)
	seed(r, wsA, 1)
	r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	for _, tbl := range colonyTables {
		if r.rows(tbl, wsA) != 0 {
			t.Errorf("%s keeps rows after the workspace is gone", tbl)
		}
	}
}

func TestRemovingACharacterRemovesOnlyItsRowsPickupsIncluded(t *testing.T) {
	r := setup(t)
	seed(r, wsA, 1)
	seed(r, wsA, 2)
	if err := application.NewEraser(r.store).CharacterRemoved(context.Background(), workspace(wsA), id.NewCharacter(1)); err != nil {
		t.Fatal(err)
	}
	if r.count(`SELECT COUNT(*) FROM colonies_pickups WHERE workspace_id = $1 AND character_id = 1`, wsA) != 0 ||
		r.count(`SELECT COUNT(*) FROM colonies_pickups WHERE workspace_id = $1 AND character_id = 2`, wsA) != 1 {
		t.Fatal("pickups of the removed character only")
	}
	if r.rows("colonies_layouts", wsA) != 1 {
		t.Fatal("the other character's colony stays")
	}
}

func TestRevokingAGrantPurgesColoniesButKeepsConfirmedPickups(t *testing.T) {
	r := setup(t)
	r.commit(wsA, char, t0, colony(char, planet, ptr(at(30*hour))))
	ctx, a := context.Background(), r.actor(wsA)
	p, _ := r.svc.ProposePickup(ctx, a, id.NewCharacter(char), planet, ore, 10)
	if _, err := r.svc.ConfirmPickup(ctx, a, p.ID, 10, "k"); err != nil {
		t.Fatal(err)
	}
	e := application.NewEraser(r.store)
	// A purge for another feature touches nothing.
	if err := e.Purge(ctx, workspace(wsA), id.NewCharacter(char), []string{"assets"}); err != nil || r.rows("colonies_layouts", wsA) != 1 {
		t.Fatalf("other feature: %v", err)
	}
	if err := e.Purge(ctx, workspace(wsA), id.NewCharacter(char), []string{"colonies"}); err != nil {
		t.Fatal(err)
	}
	if r.rows("colonies_layouts", wsA) != 0 || r.rows("colonies_reminders", wsA) != 0 || r.rows("colonies_observations", wsA) != 0 {
		t.Fatal("imported data is gone")
	}
	moved, _ := r.svc.Collected(ctx, workspace(wsA))
	if len(moved) != 1 {
		t.Fatal("a confirmed pickup is the pilot's record and stays")
	}
}
