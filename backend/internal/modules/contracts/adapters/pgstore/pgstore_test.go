package pgstore_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/contracts/domain"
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
	otherChar = 2_112_625_999
	jita      = 60_003_760
	amarr     = 60_008_494
	day       = int64(86_400_000)
	// now is far from zero so deadlines and ages are visible.
	now = clock.Millis(1_000 * 86_400_000)
)

func workspace(raw string) id.Workspace {
	w, err := id.ParseWorkspace(raw)
	if err != nil {
		panic(err)
	}
	return w
}

func isk(h int64) money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return p
}

func ptr[T any](v T) *T { return &v }

func at(offset int64) clock.Millis { return now + clock.Millis(offset) }

type hexIDs struct{ n atomic.Int64 }

// Hex returns a unique 32-hex-character identifier.
func (h *hexIDs) Hex() string { return fmt.Sprintf("%032x", h.n.Add(1)) }

type rig struct {
	t     *testing.T
	db    pgtest.Database
	store *pgstore.Store
	conn  *pgx.Conn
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
	r := &rig{t: t, db: db, conn: pgtest.Connect(t, db)}
	r.store = pgstore.New(openPool(t, db), &hexIDs{})
	for _, w := range []string{wsA, wsB} {
		r.exec(`INSERT INTO accounts_workspaces (workspace_id, kind, created_at) VALUES ($1, 'personal', 0)`, w)
	}
	return r
}

// another is a second store on its own connection pool, for tests that need two sessions.
func (r *rig) another() *pgstore.Store { return pgstore.New(openPool(r.t, r.db), &hexIDs{}) }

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

func (r *rig) list() []application.Obligation {
	r.t.Helper()
	got, err := r.store.List(context.Background(), workspace(wsA))
	if err != nil {
		r.t.Fatal(err)
	}
	return got
}

func (r *rig) commit(c application.SyncCommit) application.CommitReport {
	r.t.Helper()
	rep, err := r.store.CommitSync(context.Background(), c)
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

// waitForLockWaiter waits until some session is blocked on a lock, so a test knows its second
// writer has reached the lock without guessing a delay. It uses a connection of its own: the
// rig's connection may be inside a transaction the test holds open.
func (r *rig) waitForLockWaiter() {
	r.t.Helper()
	waiter := pgtest.Connect(r.t, r.db)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := waiter.QueryRow(context.Background(), `SELECT COUNT(*) FROM pg_stat_activity
WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			r.t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	r.t.Fatal("no session ever waited for a lock")
}

func item(t uint32, qty uint64, side domain.Side) application.NewItem {
	return application.NewItem{Type: id.Type(t), Quantity: qty, Side: side, Kind: domain.Stack}
}

// exchange is an open item exchange issued by the character, offering 100 Tritanium for 5 000 ISK.
func exchange(contract uint64) application.Imported {
	return application.Imported{ContractID: contract, Kind: domain.ItemExchange, Role: domain.Issuer, Status: domain.Outstanding,
		Title: "tritanium", StartLocationID: ptr(uint64(jita)), EndLocationID: ptr(uint64(jita)), IskIn: isk(500_000),
		IssuedAt: at(-day), ExpiresAt: at(13 * day), ItemsState: domain.ItemsKnown,
		Items: []application.NewItem{item(34, 100, domain.Give)}}
}

// courier is an open courier offered to the character: 12 500 m3 from Jita to Amarr.
func courier(contract uint64) application.Imported {
	return application.Imported{ContractID: contract, Kind: domain.Courier, Role: domain.Assignee, Status: domain.Outstanding,
		Title: "freight", StartLocationID: ptr(uint64(jita)), EndLocationID: ptr(uint64(amarr)), IskIn: isk(25_000_000),
		Collateral: isk(100_000_000), VolumeMicroM3: ptr(uint64(12_500_000_000)), IssuedAt: at(-day), ExpiresAt: at(2 * day),
		DaysToComplete: ptr(uint32(3)), ItemsState: domain.ItemsSealed}
}

func commitOf(when clock.Millis, contracts ...application.Imported) application.SyncCommit {
	return application.SyncCommit{Workspace: workspace(wsA), Character: id.NewCharacter(char), Now: when,
		ObservedAt: ptr(when - 1000), Contracts: contracts}
}

func manualCourier() application.NewManual {
	return application.NewManual{Kind: domain.Courier, Title: "hand-off", StartLocationID: ptr(uint64(jita)),
		EndLocationID: ptr(uint64(amarr)), IskIn: isk(1_000_000), Collateral: isk(50_000_000),
		VolumeMicroM3: ptr(uint64(5_000_000_000)), ExpiresAt: ptr(at(5 * day))}
}

func TestAnImportCreatesTheObligationWithItsItems(t *testing.T) {
	r := setup(t)
	rep := r.commit(commitOf(now, exchange(7)))
	if rep.Inserted != 1 || rep.Updated != 0 || rep.Unchanged != 0 {
		t.Fatalf("report %+v", rep)
	}
	got := r.list()
	if len(got) != 1 {
		t.Fatalf("%d obligations", len(got))
	}
	o := got[0]
	if o.Origin != domain.FromESI || o.ContractID == nil || *o.ContractID != 7 || o.Version != 1 {
		t.Fatalf("%+v", o)
	}
	if o.Character == nil || o.Character.Get() != char {
		t.Fatalf("character %v", o.Character)
	}
	if o.IskIn != isk(500_000) || o.IskOut != isk(0) || o.ItemsState != domain.ItemsKnown || len(o.Items) != 1 {
		t.Fatalf("%+v", o)
	}
	if o.DeadlineAt == nil || *o.DeadlineAt != at(13*day) || o.LastSeen == nil || *o.LastSeen != now {
		t.Fatalf("deadline %v last seen %v", o.DeadlineAt, o.LastSeen)
	}
}

func TestImportingTheSameListTwiceChangesNothing(t *testing.T) {
	r := setup(t)
	in := []application.Imported{exchange(7), courier(8)}
	r.commit(commitOf(now, in...))
	first := r.list()
	rep := r.commit(commitOf(at(3_600_000), in...))
	if rep.Inserted != 0 || rep.Updated != 0 || rep.Unchanged != 2 {
		t.Fatalf("report %+v", rep)
	}
	second := r.list()
	for i := range first {
		if first[i].ID != second[i].ID || first[i].Version != second[i].Version {
			t.Fatalf("row %d changed: %+v then %+v", i, first[i], second[i])
		}
	}
	if second[0].LastSeen == nil || *second[0].LastSeen != at(3_600_000) {
		t.Fatalf("only the sighting time moves: %v", second[0].LastSeen)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_items`); n != 1 {
		t.Fatalf("%d items", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_reminders`); n != 0 {
		t.Fatalf("%d reminders", n)
	}
}

func TestASealedCourierStoresItsVolumeAndNeverAnyItems(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, courier(8)))
	o := r.list()[0]
	if o.ItemsState != domain.ItemsSealed || o.VolumeMicroM3 == nil || *o.VolumeMicroM3 != 12_500_000_000 ||
		o.Collateral != isk(100_000_000) || len(o.Items) != 0 {
		t.Fatalf("%+v", o)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_items`); n != 0 {
		t.Fatalf("%d items", n)
	}
}

func accepted(contract uint64) application.Imported {
	c := courier(contract)
	c.Status, c.Role = domain.InProgress, domain.Acceptor
	c.AcceptedAt, c.AcceptorID = ptr(at(1_000)), char
	return c
}

func TestAcceptanceIsRecordedOnceHoweverOftenItIsSeen(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, courier(8)))
	for hour := int64(1); hour <= 3; hour++ {
		r.commit(commitOf(at(hour*3_600_000), accepted(8)))
	}
	o := r.list()[0]
	// One change (outstanding to in progress) is one version bump; repeats add none.
	if o.Status != domain.InProgress || o.Version != 2 {
		t.Fatalf("status %v version %d", o.Status, o.Version)
	}
	if len(o.Evidence) != 1 || o.Evidence[0].Kind != domain.Accepted || o.Evidence[0].Actor != char ||
		o.Evidence[0].FirstSeenAt != at(3_600_000) || o.EvidenceConflict {
		t.Fatalf("%+v", o.Evidence)
	}
	if o.DeadlineAt == nil || *o.DeadlineAt != at(1_000+3*day) {
		t.Fatalf("a courier has until acceptance plus three days: %v", o.DeadlineAt)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_evidence`); n != 1 {
		t.Fatalf("%d evidence rows", n)
	}
}

func TestContradictingAcceptanceEvidenceIsFlaggedAndNeverRewritten(t *testing.T) {
	r := setup(t)
	a := accepted(8)
	a.AcceptedAt = ptr(now)
	r.commit(commitOf(now, a))
	other := a
	other.AcceptorID = char + 1
	r.commit(commitOf(at(1), other))
	o := r.list()[0]
	if !o.EvidenceConflict || o.Evidence[0].Actor != char {
		t.Fatalf("%+v", o)
	}
	version := o.Version
	r.commit(commitOf(at(2), other))
	if v := r.list()[0].Version; v != version {
		t.Fatalf("seeing the contradiction again changed the version: %d", v)
	}
}

func TestCompletionAddsItsOwnEvidence(t *testing.T) {
	r := setup(t)
	done := exchange(7)
	done.Status = domain.Finished
	done.AcceptedAt, done.CompletedAt, done.AcceptorID = ptr(at(-10)), ptr(at(-5)), 99
	r.commit(commitOf(now, done))
	o := r.list()[0]
	if len(o.Evidence) != 2 || o.Evidence[0].Kind != domain.Accepted || o.Evidence[1].Kind != domain.Completed {
		t.Fatalf("%+v", o.Evidence)
	}
	if o.DeadlineAt != nil {
		t.Fatalf("a settled contract is not due: %v", o.DeadlineAt)
	}
}

func unread(contract uint64) application.Imported {
	c := exchange(contract)
	c.ItemsState, c.Items = domain.ItemsPending, nil
	return c
}

func TestKnownItemsSurviveARunThatHasNotReadThem(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, exchange(7)))
	r.commit(commitOf(at(1), unread(7)))
	o := r.list()[0]
	if o.ItemsState != domain.ItemsKnown || len(o.Items) != 1 || o.Version != 1 {
		t.Fatalf("%+v", o)
	}
}

func TestPendingItemsBecomeKnownOrHiddenLater(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, unread(7)))
	if s := r.list()[0].ItemsState; s != domain.ItemsPending {
		t.Fatalf("%v", s)
	}
	r.commit(commitOf(at(1), exchange(7)))
	o := r.list()[0]
	if o.ItemsState != domain.ItemsKnown || len(o.Items) != 1 || o.Version != 2 {
		t.Fatalf("%+v", o)
	}
	hidden := exchange(9)
	hidden.ItemsState, hidden.Items = domain.ItemsHidden, nil
	r.commit(commitOf(at(2), exchange(7), hidden))
	states, err := r.store.ItemStates(context.Background(), workspace(wsA), id.NewCharacter(char))
	if err != nil {
		t.Fatal(err)
	}
	if states[9] != domain.ItemsHidden || states[7] != domain.ItemsKnown {
		t.Fatalf("%v", states)
	}
}

func TestAnOpenContractThatLeavesTheListIsFlaggedNotDropped(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, exchange(7), exchange(8)))
	rep := r.commit(commitOf(at(1_000), exchange(8)))
	if rep.Vanished != 1 {
		t.Fatalf("%+v", rep)
	}
	var seven *application.Obligation
	for _, o := range r.list() {
		if o.ContractID != nil && *o.ContractID == 7 {
			seven = &o
		}
	}
	if seven == nil || !seven.Vanished || seven.Version != 2 {
		t.Fatalf("%+v", seven)
	}
	// Back in the list: the flag clears.
	r.commit(commitOf(at(2_000), exchange(7), exchange(8)))
	for _, o := range r.list() {
		if o.Vanished {
			t.Fatalf("still vanished: %+v", o)
		}
	}
}

func TestClosedContractsArePrunedAfterSixtyDaysUnseenAndOpenOnesNever(t *testing.T) {
	r := setup(t)
	closed := exchange(7)
	closed.Status = domain.Closed
	r.commit(commitOf(now, closed, exchange(8)))
	rep := r.commit(commitOf(at(61 * day)))
	if rep.Pruned != 1 {
		t.Fatalf("%+v", rep)
	}
	got := r.list()
	if len(got) != 1 || got[0].ContractID == nil || *got[0].ContractID != 8 {
		t.Fatalf("%+v", got)
	}
}

func TestTheSourceRowRecordsTheLastCompleteImport(t *testing.T) {
	r := setup(t)
	c := commitOf(now, exchange(7))
	c.SkippedInvalid, c.SkippedOther = 2, 3
	r.commit(c)
	src, err := r.store.Sources(context.Background(), workspace(wsA))
	if err != nil {
		t.Fatal(err)
	}
	if len(src) != 1 || src[0].CommittedAt != now || src[0].SkippedInvalid != 2 || src[0].SkippedOther != 3 {
		t.Fatalf("%+v", src)
	}
}

func TestPurgingACharacterRemovesItsImportsOnly(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, exchange(7)))
	other := commitOf(now, exchange(7))
	other.Character = id.NewCharacter(otherChar)
	r.commit(other)
	if _, err := r.store.InsertManual(context.Background(), workspace(wsA), manualCourier(), "web", now); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.PurgeCharacter(context.Background(), workspace(wsA), id.NewCharacter(char)); err != nil {
		t.Fatal(err)
	}
	got := r.list()
	if len(got) != 2 {
		t.Fatalf("%d obligations", len(got))
	}
	var manual, theirs bool
	for _, o := range got {
		manual = manual || o.Origin == domain.FromManual
		theirs = theirs || (o.Character != nil && o.Character.Get() == otherChar)
	}
	if !manual || !theirs {
		t.Fatalf("manual %v other character %v", manual, theirs)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_sources`); n != 1 {
		t.Fatalf("%d sources", n)
	}
}

func TestAnotherWorkspaceSeesNothingAndCannotTouchIt(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, exchange(7)))
	oid := r.list()[0].ID
	ctx := context.Background()
	b := workspace(wsB)
	if got, err := r.store.List(ctx, b); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	if got, err := r.store.Get(ctx, b, oid); err != nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
	if src, err := r.store.Sources(ctx, b); err != nil || len(src) != 0 {
		t.Fatalf("%v %v", src, err)
	}
	if err := r.store.DeleteManual(ctx, b, oid, 1); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if len(r.list()) != 1 {
		t.Fatal("the row is gone")
	}
}

func TestACommitThatRacesAccountDeletionLeavesNothing(t *testing.T) {
	r := setup(t)
	r.exec(`DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA)
	_, err := r.store.CommitSync(context.Background(), commitOf(now, exchange(7)))
	if !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	for _, q := range []string{`SELECT COUNT(*) FROM contracts_obligations`, `SELECT COUNT(*) FROM contracts_items`, `SELECT COUNT(*) FROM contracts_sources`} {
		if n := r.count(q); n != 0 {
			t.Fatalf("%s = %d", q, n)
		}
	}
}

func TestDeletingTheWorkspaceRemovesEverythingAndTheEraserIsIdempotent(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, exchange(7), courier(8)))
	ctx := context.Background()
	removed, err := r.store.EraseWorkspace(ctx, workspace(wsA))
	if err != nil || removed < 2 {
		t.Fatalf("removed %d err %v", removed, err)
	}
	if again, err := r.store.EraseWorkspace(ctx, workspace(wsA)); err != nil || again != 0 {
		t.Fatalf("again %d err %v", again, err)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_obligations`) + r.count(`SELECT COUNT(*) FROM contracts_items`); n != 0 {
		t.Fatalf("%d rows left", n)
	}
}

func TestTwoSyncsOfOneCharacterAtOnceLeaveOneCopy(t *testing.T) {
	r := setup(t)
	other := r.another()
	in := []application.Imported{exchange(7), courier(8)}
	var wg sync.WaitGroup
	var reps [2]application.CommitReport
	var errs [2]error
	for i, s := range []*pgstore.Store{r.store, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reps[i], errs[i] = s.CommitSync(context.Background(), commitOf(now+clock.Millis(i), in...))
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("%v %v", errs[0], errs[1])
	}
	// Whichever ran second found the first one's rows and inserted nothing.
	if reps[0].Inserted+reps[1].Inserted != 2 || min(reps[0].Inserted, reps[1].Inserted) != 0 {
		t.Fatalf("%+v %+v", reps[0], reps[1])
	}
	if r.count(`SELECT COUNT(*) FROM contracts_obligations`) != 2 || r.count(`SELECT COUNT(*) FROM contracts_items`) != 1 ||
		r.count(`SELECT COUNT(*) FROM contracts_sources`) != 1 {
		t.Fatal("not one copy")
	}
}

func TestASyncWaitsForAWorkspaceBeingDeletedAndThenFindsItGone(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	deleter, err := pgtest.Connect(t, r.db).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deleter.Exec(ctx, `DELETE FROM accounts_workspaces WHERE workspace_id = $1`, wsA); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.store.CommitSync(ctx, commitOf(now, exchange(7)))
		done <- err
	}()
	r.waitForLockWaiter()
	if err := deleter.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_obligations`); n != 0 {
		t.Fatalf("%d obligations", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_sources`); n != 0 {
		t.Fatalf("%d sources", n)
	}
}

func TestTheManualLimitHoldsWhenAddsRace(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	for i := 0; i < application.MaxManual-1; i++ {
		m := manualCourier()
		m.Title = fmt.Sprintf("m%d", i)
		if _, err := r.store.InsertManual(ctx, workspace(wsA), m, "t", now); err != nil {
			t.Fatal(err)
		}
	}
	other := r.another()
	var wg sync.WaitGroup
	var errs [2]error
	for i, s := range []*pgstore.Store{r.store, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = s.InsertManual(ctx, workspace(wsA), manualCourier(), "t", now)
		}()
	}
	wg.Wait()
	won := 0
	for _, e := range errs {
		if e == nil {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("exactly one add must win: %v %v", errs[0], errs[1])
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_obligations`); n != application.MaxManual {
		t.Fatalf("%d rows", n)
	}
}

func TestAnAcknowledgementLosesToAChangeMadeFirst(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	done := exchange(7)
	done.Status = domain.Finished
	r.commit(commitOf(now, done))
	oid := r.list()[0].ID
	// A change holds the row while the player's click arrives.
	change, err := pgtest.Connect(t, r.db).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := change.Exec(ctx, `UPDATE contracts_obligations SET version = version + 1 WHERE obligation_id = $1`, oid); err != nil {
		t.Fatal(err)
	}
	other := r.another()
	res := make(chan error, 1)
	go func() { res <- other.Acknowledge(ctx, workspace(wsA), oid, 1, "web", now) }()
	r.waitForLockWaiter()
	if err := change.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-res; !errors.Is(err, application.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	if n := r.count(`SELECT COUNT(*) FROM contracts_reviews`); n != 0 {
		t.Fatalf("%d reviews", n)
	}
}

func TestOnlyASettledContractCanBeAcknowledged(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, exchange(7)))
	err := r.store.Acknowledge(context.Background(), workspace(wsA), r.list()[0].ID, 1, "web", now)
	var inv application.Invalid
	if !errors.As(err, &inv) {
		t.Fatalf("err = %v", err)
	}
}

func TestAListIsOneSnapshotEvenWhenAPurgeCommitsMidway(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.commit(commitOf(now, exchange(7)))
	other := r.another()
	// The hook runs after the obligations were read and before their items: the purge commits
	// in between, and the list must still pair each obligation with its own items.
	got, err := pgstore.ListWithHook(r.store, ctx, workspace(wsA), func() {
		if _, err := other.PurgeCharacter(ctx, workspace(wsA), id.NewCharacter(char)); err != nil {
			t.Error(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].Items) != 1 {
		t.Fatalf("the snapshot was torn: %+v", got)
	}
}

func TestManualEntriesLiveAndDieByVersion(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	w := workspace(wsA)
	oid, err := r.store.InsertManual(ctx, w, manualCourier(), "web", now)
	if err != nil {
		t.Fatal(err)
	}
	o, _ := r.store.Get(ctx, w, oid)
	if o == nil || o.Origin != domain.FromManual || o.ItemsState != domain.ItemsSealed || o.Version != 1 ||
		o.DeadlineAt == nil || *o.DeadlineAt != at(5*day) {
		t.Fatalf("%+v", o)
	}
	if err := r.store.SetManualStatus(ctx, w, oid, domain.Finished, 5, now); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("a stale version is a conflict: %v", err)
	}
	if err := r.store.SetManualStatus(ctx, w, oid, domain.Finished, 1, now); err != nil {
		t.Fatal(err)
	}
	o, _ = r.store.Get(ctx, w, oid)
	if o.Status != domain.Finished || o.Version != 2 || o.DeadlineAt != nil {
		t.Fatalf("a settled entry is not due: %+v", o)
	}
	if err := r.store.SetManualStatus(ctx, w, oid, domain.Outstanding, 2, now); err != nil {
		t.Fatal(err)
	}
	if o, _ = r.store.Get(ctx, w, oid); o.DeadlineAt == nil {
		t.Fatal("reopening restores the deadline")
	}
	if err := r.store.DeleteManual(ctx, w, "ffffffffffffffffffffffffffffffff", 1); !errors.Is(err, application.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if err := r.store.DeleteManual(ctx, w, oid, 1); !errors.Is(err, application.ErrConflict) {
		t.Fatalf("%v", err)
	}
	if err := r.store.DeleteManual(ctx, w, oid, 3); err != nil {
		t.Fatal(err)
	}
}

func TestAnImportedObligationCannotBeEditedThroughTheManualCalls(t *testing.T) {
	r := setup(t)
	r.commit(commitOf(now, exchange(7)))
	oid := r.list()[0].ID
	ctx := context.Background()
	if err := r.store.SetManualStatus(ctx, workspace(wsA), oid, domain.Closed, 1, now); !errors.Is(err, application.ErrNotFound) && !errors.Is(err, application.ErrConflict) {
		t.Fatalf("%v", err)
	}
	if err := r.store.DeleteManual(ctx, workspace(wsA), oid, 1); !errors.Is(err, application.ErrNotFound) && !errors.Is(err, application.ErrConflict) {
		t.Fatalf("%v", err)
	}
	if len(r.list()) != 1 {
		t.Fatal("an imported obligation was changed or removed")
	}
}

func TestWorkspaceIDsListsEveryWorkspace(t *testing.T) {
	r := setup(t)
	got, err := r.store.WorkspaceIDs(context.Background())
	if err != nil || len(got) != 2 || got[0].String() != wsA || got[1].String() != wsB {
		t.Fatalf("%v %v", got, err)
	}
}
