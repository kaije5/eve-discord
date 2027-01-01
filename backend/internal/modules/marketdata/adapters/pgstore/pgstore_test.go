package pgstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const t0 = clock.Millis(1_800_000_000_000)

var (
	forge   = market.Market{Region: 10000002, Type: 34}
	tritan  = market.Market{Region: 10000002, Type: 35}
	domain1 = market.Market{Region: 10000043, Type: 34}
)

var planner = application.Planner{OrdersInterval: 5 * time.Minute, HistoryInterval: time.Hour}

type rig struct {
	t     *testing.T
	store *pgstore.Store
	conn  *pgx.Conn
}

func setup(t *testing.T) rig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 24, AcquireTimeout: 10 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 10 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := rig{t: t, store: pgstore.New(pool, planner), conn: pgtest.Connect(t, db)}
	r.exec(`INSERT INTO market_data_regions (region_id, name, name_lower) VALUES (10000002, 'The Forge', 'the forge'), (10000043, 'Domain', 'domain')`)
	r.exec(`INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES (34, 'Tritanium', 'tritanium', 1), (35, 'Pyerite', 'pyerite', 1), (99, 'Not Tradable', 'not tradable', 0)`)
	r.exec(`INSERT INTO market_data_stations (station_id, name, name_lower, region_id) VALUES (60003760, 'Jita IV - Moon 4', 'jita iv - moon 4', 10000002)`)
	return r
}

func (r rig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.conn.Exec(context.Background(), sql, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r rig) count(sql string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.conn.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r rig) demand(m market.Market) int {
	r.t.Helper()
	return r.count(`SELECT COALESCE(SUM(demand),0) FROM market_data_subscriptions WHERE region_id=$1 AND type_id=$2`, int64(m.Region), int64(m.Type))
}

func (r rig) schedules() int {
	r.t.Helper()
	return r.count(`SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%'`)
}

func (r rig) hold(holder string, m market.Market) application.SubscriptionID {
	r.t.Helper()
	sid, err := r.store.Hold(context.Background(), holder, m, t0)
	if err != nil {
		r.t.Fatalf("hold %s: %v", holder, err)
	}
	return sid
}

func TestTwoHoldersShareOneSubscriptionAndOnePairOfSchedules(t *testing.T) {
	r := setup(t)
	a, b := r.hold("alert:1", forge), r.hold("alert:2", forge)
	if a != b {
		t.Fatalf("holders got different subscriptions: %d %d", a, b)
	}
	if got := r.demand(forge); got != 2 {
		t.Fatalf("demand = %d, want 2", got)
	}
	if got := r.schedules(); got != 2 {
		t.Fatalf("schedules = %d, want 2 (orders and history of one market)", got)
	}
	var key, queue, payload string
	var interval int64
	if err := r.conn.QueryRow(context.Background(),
		`SELECT schedule_key, queue, payload, interval_ms FROM scheduled_jobs WHERE job_type='FetchMarketOrders'`).Scan(&key, &queue, &payload, &interval); err != nil {
		t.Fatal(err)
	}
	if key != "market-orders:10000002:34" || queue != "jobs:market:orders" || interval != 300000 {
		t.Fatalf("orders schedule = %q %q %d", key, queue, interval)
	}
	var p application.FetchJob
	if err := json.Unmarshal([]byte(payload), &p); err != nil || p.SubscriptionID != int64(a) || p.Region != 10000002 || p.Type != 34 {
		t.Fatalf("payload = %s (%v)", payload, err)
	}
}

func TestHoldingTwiceIsOneHold(t *testing.T) {
	r := setup(t)
	r.hold("alert:1", forge)
	r.hold("alert:1", forge)
	if got := r.demand(forge); got != 1 {
		t.Fatalf("demand = %d, want 1", got)
	}
	if got := r.schedules(); got != 2 {
		t.Fatalf("schedules = %d, want 2", got)
	}
}

func TestReleasingTheLastHolderRemovesTheSchedulesAndKeepsTheSubscription(t *testing.T) {
	r := setup(t)
	r.hold("alert:1", forge)
	r.hold("alert:2", forge)
	if err := r.store.Release(context.Background(), "alert:1", t0); err != nil {
		t.Fatal(err)
	}
	if r.demand(forge) != 1 || r.schedules() != 2 {
		t.Fatalf("one holder left: demand %d schedules %d", r.demand(forge), r.schedules())
	}
	if err := r.store.Release(context.Background(), "alert:2", t0); err != nil {
		t.Fatal(err)
	}
	if r.demand(forge) != 0 || r.schedules() != 0 {
		t.Fatalf("no holder left: demand %d schedules %d", r.demand(forge), r.schedules())
	}
	if got := r.count(`SELECT COUNT(*) FROM market_data_subscriptions`); got != 1 {
		t.Fatalf("subscription rows = %d, want the stored market kept", got)
	}
	if err := r.store.Release(context.Background(), "alert:never-held", t0); err != nil {
		t.Fatalf("releasing an unknown holder: %v", err)
	}
}

func TestAHolderThatMovesLeavesItsOldMarket(t *testing.T) {
	r := setup(t)
	r.hold("alert:1", forge)
	r.hold("alert:1", tritan)
	if r.demand(forge) != 0 || r.demand(tritan) != 1 {
		t.Fatalf("demand forge %d tritan %d", r.demand(forge), r.demand(tritan))
	}
	if got := r.count(`SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%:10000002:34'`); got != 0 {
		t.Fatalf("the old market kept %d schedules", got)
	}
	if got := r.count(`SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key LIKE 'market-%:10000002:35'`); got != 2 {
		t.Fatalf("the new market has %d schedules, want 2", got)
	}
}

func TestHoldRejectsAnUnknownRegionAndAnUntradableItemAndWritesNothing(t *testing.T) {
	r := setup(t)
	for name, m := range map[string]market.Market{
		"region": {Region: 1, Type: 34}, "untradable": {Region: 10000002, Type: 99}, "unknown item": {Region: 10000002, Type: 5},
	} {
		_, err := r.store.Hold(context.Background(), "alert:1", m, t0)
		if fault.CategoryOf(err) != fault.Validation {
			t.Fatalf("%s: err = %v, want a validation fault", name, err)
		}
	}
	if r.count(`SELECT COUNT(*) FROM market_data_subscriptions`)+r.count(`SELECT COUNT(*) FROM market_data_demand_holders`)+r.schedules() != 0 {
		t.Fatal("a rejected hold left rows behind")
	}
}

func TestReplaceHoldsMakesThePrefixExactlyTheWantedHoldsAndSkipsInvalidOnes(t *testing.T) {
	r := setup(t)
	r.hold("alert:1", forge)
	r.hold("alert:2", forge)
	r.hold("other:1", forge)
	skipped, err := r.store.ReplaceHolds(context.Background(), "alert:", []market.Hold{
		{Holder: "alert:2", Market: tritan},                             // moves
		{Holder: "alert:3", Market: market.Market{Region: 1, Type: 34}}, // invalid: skipped
		{Holder: "alert:4", Market: domain1},                            // new
	}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 1 || skipped[0] != "alert:3" {
		t.Fatalf("skipped = %v", skipped)
	}
	if r.demand(forge) != 1 { // only other:1, which has another prefix
		t.Fatalf("forge demand = %d, want 1", r.demand(forge))
	}
	if r.demand(tritan) != 1 || r.demand(domain1) != 1 {
		t.Fatalf("tritan %d domain %d", r.demand(tritan), r.demand(domain1))
	}
	if got := r.count(`SELECT COUNT(*) FROM market_data_demand_holders WHERE holder = 'alert:3'`); got != 0 {
		t.Fatal("a skipped holder is still held")
	}
}

func TestReconcileCreatesMissingSchedulesRefreshesIntervalsAndDropsOrphans(t *testing.T) {
	r := setup(t)
	r.hold("alert:1", forge)
	r.exec(`DELETE FROM scheduled_jobs WHERE job_type = 'FetchMarketHistory'`)
	r.exec(`UPDATE scheduled_jobs SET interval_ms = 1000 WHERE job_type = 'FetchMarketOrders'`)
	r.exec(`INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at)
VALUES ('market-orders:1:2', 'MarketOrders', 'FetchMarketOrders', 1, '{}', 1000, 0, 1, 0)`)
	rep, err := r.store.Reconcile(context.Background(), t0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Created != 1 || rep.Removed != 1 {
		t.Fatalf("report = %+v, want 1 created 1 removed", rep)
	}
	var interval int64
	if err := r.conn.QueryRow(context.Background(), `SELECT interval_ms FROM scheduled_jobs WHERE job_type='FetchMarketOrders'`).Scan(&interval); err != nil || interval != 300000 {
		t.Fatalf("interval = %d (%v), want the configured 300000", interval, err)
	}
	if r.schedules() != 2 {
		t.Fatalf("schedules = %d, want 2", r.schedules())
	}
	again, err := r.store.Reconcile(context.Background(), t0)
	if err != nil || again.Created != 0 || again.Removed != 0 {
		t.Fatalf("second reconcile = %+v %v, want nothing to do", again, err)
	}
}

func TestConcurrentHoldsAndReleasesKeepDemandExact(t *testing.T) {
	r := setup(t)
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := r.store.Hold(context.Background(), fmt.Sprintf("alert:%d", i), forge, t0)
			errs <- err
		}(i)
	}
	wg.Wait()
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- r.store.Release(context.Background(), fmt.Sprintf("alert:%d", i), t0)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := r.demand(forge); got != 10 {
		t.Fatalf("demand = %d, want 10", got)
	}
	if got := r.count(`SELECT COUNT(*) FROM market_data_demand_holders`); got != 10 {
		t.Fatalf("holders = %d, want 10", got)
	}
	if r.schedules() != 2 {
		t.Fatalf("schedules = %d, want 2", r.schedules())
	}
}

func TestHoldersMovingBetweenMarketsConcurrentlyDoNotDeadlock(t *testing.T) {
	r := setup(t)
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 10; i++ {
		r.hold(fmt.Sprintf("alert:%d", i), forge)
	}
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			_, err := r.store.Hold(context.Background(), fmt.Sprintf("alert:%d", i), tritan, t0)
			errs <- err
		}(i)
		go func(i int) {
			defer wg.Done()
			_, err := r.store.Hold(context.Background(), fmt.Sprintf("swap:%d", i), forge, t0)
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if r.demand(forge) != 10 || r.demand(tritan) != 10 {
		t.Fatalf("forge %d tritan %d, want 10 each", r.demand(forge), r.demand(tritan))
	}
}

// ---- collection

func uuid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func event(n int, key string) *application.Event {
	return &application.Event{Type: "MarketSnapshotUpdated", Queue: "AlertsEvaluate", Envelope: job.Envelope{
		JobID: uuid(n), JobType: "MarketSnapshotUpdated", SchemaVersion: 1, CreatedAt: int64(t0), ScheduledFor: int64(t0),
		CorrelationID: uuid(1000 + n), IdempotencyKey: key, Payload: json.RawMessage(`{"region_id":10000002,"type_id":34,"observed_at":1}`)}}
}

func price(h int64) *money.Price {
	p, err := money.NewPrice(h)
	if err != nil {
		panic(err)
	}
	return &p
}

func rows(sell, buy int64) []domain.LocationBest {
	return []domain.LocationBest{{LocationID: 60003760, BestSell: price(sell), SellVolume: 5, BestBuy: price(buy), BuyVolume: 7}, {LocationID: 60003761, BestSell: price(sell + 1), SellVolume: 1}}
}

func TestStoringASnapshotWritesHeaderRowsAndOneOutboxEventTogether(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	stored, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 1000, ETag: "abc", Expires: t0 + 300000, OrderCount: 3}, rows(1000, 900), event(1, "snapshot:1:a"))
	if err != nil || !stored {
		t.Fatalf("stored = %v, err = %v", stored, err)
	}
	if got := r.count(`SELECT COUNT(*) FROM market_data_snapshot_locations`); got != 2 {
		t.Fatalf("location rows = %d", got)
	}
	if got := r.count(`SELECT COUNT(*) FROM outbox WHERE queue = 'jobs:alerts:evaluate' AND idempotency_key = 'snapshot:1:a'`); got != 1 {
		t.Fatalf("outbox rows = %d", got)
	}
	if got := r.count(`SELECT levels_stored FROM market_data_snapshots`); got != 0 {
		t.Fatalf("levels_stored = %d, want 0 (no ladder stored)", got)
	}
	head, err := r.store.SnapshotHead(context.Background(), sid)
	if err != nil || head == nil || head.ObservedAt != t0 || head.ETag != "abc" || head.Expires != t0+300000 {
		t.Fatalf("head = %+v %v", head, err)
	}
	// The same observation again: the outbox keeps one row for the key.
	if _, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 2000, ETag: "abc", OrderCount: 3}, rows(1000, 900), event(2, "snapshot:1:a")); err != nil {
		t.Fatal(err)
	}
	if got := r.count(`SELECT COUNT(*) FROM outbox`); got != 1 {
		t.Fatalf("outbox rows after a duplicate observation = %d, want 1", got)
	}
}

func TestAnOlderObservationNeverReplacesANewerSnapshot(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	if _, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0 + 1000, FetchedAt: t0 + 1000, OrderCount: 1}, rows(2000, 1900), nil); err != nil {
		t.Fatal(err)
	}
	stored, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 2000, OrderCount: 1}, rows(1000, 900), event(3, "snapshot:1:old"))
	if err != nil || stored {
		t.Fatalf("stored = %v err = %v, want the older observation refused", stored, err)
	}
	snap, err := r.store.Snapshot(context.Background(), forge)
	if err != nil || snap == nil || snap.ObservedAt != t0+1000 || snap.Locations[0].BestSell.Hundredths() != 2000 {
		t.Fatalf("snapshot = %+v %v, want the newer one kept", snap, err)
	}
	if got := r.count(`SELECT COUNT(*) FROM outbox`); got != 0 {
		t.Fatalf("a refused snapshot wrote %d outbox rows", got)
	}
}

func TestAFailedEventWriteRollsTheSnapshotBack(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	bad := event(4, "snapshot:1:bad")
	bad.Queue = "NoSuchQueue"
	if _, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0, OrderCount: 1}, rows(1000, 900), bad); err == nil {
		t.Fatal("an event for an unknown queue was accepted")
	}
	if got := r.count(`SELECT COUNT(*) FROM market_data_snapshots`) + r.count(`SELECT COUNT(*) FROM market_data_snapshot_locations`); got != 0 {
		t.Fatalf("snapshot rows left behind: %d", got)
	}
}

func TestStoringForAVanishedSubscriptionStoresNothing(t *testing.T) {
	r := setup(t)
	stored, err := r.store.StoreSnapshot(context.Background(), 4242, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0, OrderCount: 1}, rows(1, 1), event(5, "snapshot:4242:a"))
	if err != nil || stored {
		t.Fatalf("stored = %v err = %v", stored, err)
	}
}

func TestANewSnapshotReplacesTheLocationRows(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	for i, rs := range [][]domain.LocationBest{rows(1000, 900), {{LocationID: 7, BestSell: price(5), SellVolume: 1}}} {
		if _, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0 + clock.Millis(i), FetchedAt: t0, OrderCount: 1}, rs, nil); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := r.store.Snapshot(context.Background(), forge)
	if err != nil || len(snap.Locations) != 1 || snap.Locations[0].LocationID != 7 || snap.Locations[0].BestBuy != nil {
		t.Fatalf("snapshot = %+v %v", snap, err)
	}
}

func TestTouchingASnapshotMovesOnlyTheFetchTimeAndTheWindow(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	if _, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0, ETag: "e", Expires: t0 + 1, OrderCount: 1}, rows(1000, 900), nil); err != nil {
		t.Fatal(err)
	}
	if err := r.store.TouchSnapshot(context.Background(), sid, t0+5000, t0+9000); err != nil {
		t.Fatal(err)
	}
	head, _ := r.store.SnapshotHead(context.Background(), sid)
	snap, _ := r.store.Snapshot(context.Background(), forge)
	if head.ObservedAt != t0 || head.ETag != "e" || head.Expires != t0+9000 || snap.ObservedAt != t0 || snap.FetchedAt != t0+5000 || len(snap.Locations) != 2 {
		t.Fatalf("head %+v snap %+v", head, snap)
	}
}

// A 304 confirms the stored book: the confirmation time moves, never back, and the data stays.
func TestATouchConfirmsTheBookAndNeverMovesTheConfirmationBack(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	ctx := context.Background()
	if _, err := r.store.StoreSnapshot(ctx, sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0, ETag: "e", OrderCount: 1, WithLevels: true, Ladders: []domain.LocationLadder{ladder(60003760)}}, rows(1000, 900), nil); err != nil {
		t.Fatal(err)
	}
	if snap, _ := r.store.Snapshot(ctx, forge); snap.ConfirmedAt != 0 {
		t.Fatalf("a snapshot no 304 confirmed has ConfirmedAt %d", snap.ConfirmedAt)
	}
	if err := r.store.TouchSnapshot(ctx, sid, t0+600_000, 0); err != nil {
		t.Fatal(err)
	}
	if err := r.store.TouchSnapshot(ctx, sid, t0+300_000, 0); err != nil { // an older reply landing late
		t.Fatal(err)
	}
	snap, _ := r.store.Snapshot(ctx, forge)
	lv, _ := r.store.Levels(ctx, forge, 60003760)
	many, _ := r.store.LevelsMany(ctx, []application.LevelKey{{Market: forge, Location: 60003760}})
	if snap.ObservedAt != t0 || snap.ConfirmedAt != t0+600_000 || lv.ObservedAt != t0 || lv.ConfirmedAt != t0+600_000 ||
		many[application.LevelKey{Market: forge, Location: 60003760}].ConfirmedAt != t0+600_000 || len(snap.Locations) != 2 || len(lv.Asks) != 2 {
		t.Fatalf("snap %+v levels %+v many %+v", snap, lv, many)
	}
	if got := r.count(`SELECT COUNT(*) FROM outbox`); got != 0 {
		t.Fatalf("a 304 wrote %d outbox rows", got)
	}
}

// A new observation is new data: the old confirmation does not carry over, a stale (older) answer
// changes nothing, and the same observation keeps what confirmed it.
func TestANewObservationResetsTheConfirmationAnOlderOneKeepsIt(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	ctx := context.Background()
	store := func(observed clock.Millis) bool {
		ok, err := r.store.StoreSnapshot(ctx, sid, application.NewSnapshot{ObservedAt: observed, FetchedAt: observed + 1000, ETag: "e", OrderCount: 1}, rows(1000, 900), nil)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	store(t0)
	if err := r.store.TouchSnapshot(ctx, sid, t0+600_000, 0); err != nil {
		t.Fatal(err)
	}
	if store(t0 - 1) { // older than stored: nothing is written
		t.Fatal("an older observation was stored")
	}
	if snap, _ := r.store.Snapshot(ctx, forge); snap.ConfirmedAt != t0+600_000 || snap.ObservedAt != t0 {
		t.Fatalf("after an older answer: %+v", snap)
	}
	store(t0) // the same observation again
	if snap, _ := r.store.Snapshot(ctx, forge); snap.ConfirmedAt != t0+600_000 {
		t.Fatalf("after the same observation: ConfirmedAt %d", snap.ConfirmedAt)
	}
	store(t0 + 700_000) // the book changed
	if snap, _ := r.store.Snapshot(ctx, forge); snap.ObservedAt != t0+700_000 || snap.ConfirmedAt != 0 {
		t.Fatalf("after new data: %+v", snap)
	}
}

func TestAMarketNeverCollectedReadsAsNothing(t *testing.T) {
	r := setup(t)
	if snap, err := r.store.Snapshot(context.Background(), forge); err != nil || snap != nil {
		t.Fatalf("snapshot = %+v %v", snap, err)
	}
	sid := r.hold("alert:1", forge)
	if head, err := r.store.SnapshotHead(context.Background(), sid); err != nil || head != nil {
		t.Fatalf("head = %+v %v", head, err)
	}
	if etag, exp, err := r.store.HistoryHead(context.Background(), sid); err != nil || etag != "" || exp != 0 {
		t.Fatalf("history head = %q %d %v", etag, exp, err)
	}
	if days, rev, err := r.store.History(context.Background(), forge, 0, 30); err != nil || len(days) != 0 || rev != 0 {
		t.Fatalf("history = %v %d %v", days, rev, err)
	}
}

func day(d int32, avg int64) domain.HistoryDay {
	return domain.HistoryDay{Day: domain.UnixDay(d), Average: *price(avg), Volume: 10, OrderCount: 2}
}

func TestRecordingHistoryStoresDaysBaselinesStateAndTheEventTogether(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	var seen []domain.HistoryDay
	err := r.store.RecordHistory(context.Background(), sid, application.HistoryUpdate{
		Days: []domain.HistoryDay{day(100, 500), day(101, 700)}, ETag: "h1", Expires: t0 + 7_200_000, FetchedAt: t0,
		ScheduleKey: application.HistoryKey(forge), LoadFrom: 90,
		Recompute: func(stored []domain.HistoryDay) ([]market.Baseline, *application.Event) {
			seen = stored
			return []market.Baseline{{Average: *price(600), WindowDays: 30, DaysUsed: 2, TotalVolume: 20}}, event(6, "baseline:1:101")
		}})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("Recompute saw %d stored days, want the upserted ones", len(seen))
	}
	etag, exp, err := r.store.HistoryHead(context.Background(), sid)
	if err != nil || etag != "h1" || exp != t0+7_200_000 {
		t.Fatalf("history head = %q %d %v", etag, exp, err)
	}
	days, rev, err := r.store.History(context.Background(), forge, 100, 30)
	if err != nil || len(days) != 2 || rev != t0 {
		t.Fatalf("history = %v rev %d err %v", days, rev, err)
	}
	var next int64
	if err := r.conn.QueryRow(context.Background(), `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = $1`, application.HistoryKey(forge)).Scan(&next); err != nil || next != int64(t0+7_200_000) {
		t.Fatalf("next run = %d (%v), want the ESI expiry", next, err)
	}
	if got := r.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key = 'baseline:1:101'`); got != 1 {
		t.Fatalf("outbox rows = %d", got)
	}
}

func TestANotModifiedHistoryKeepsTheStoredETagAndRewritesBaselinesFromStoredDays(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	rec := func(u application.HistoryUpdate) {
		t.Helper()
		u.ScheduleKey, u.LoadFrom = application.HistoryKey(forge), 90
		u.Recompute = func(stored []domain.HistoryDay) ([]market.Baseline, *application.Event) {
			return []market.Baseline{{Average: *price(int64(len(stored)) * 100), WindowDays: 30, DaysUsed: uint32(len(stored))}}, nil
		}
		if err := r.store.RecordHistory(context.Background(), sid, u); err != nil {
			t.Fatal(err)
		}
	}
	rec(application.HistoryUpdate{Days: []domain.HistoryDay{day(100, 500)}, ETag: "h1", FetchedAt: t0})
	rec(application.HistoryUpdate{FetchedAt: t0 + 1000}) // a 304
	etag, _, _ := r.store.HistoryHead(context.Background(), sid)
	_, rev, _ := r.store.History(context.Background(), forge, 90, 30)
	if etag != "h1" || rev != t0+1000 {
		t.Fatalf("etag %q revision %d", etag, rev)
	}
}

func TestACatalogLookupFindsNamesAndMissesCleanly(t *testing.T) {
	r := setup(t)
	if n, ok, err := r.store.ItemName(context.Background(), 34); err != nil || !ok || n != "Tritanium" {
		t.Fatalf("item = %q %v %v", n, ok, err)
	}
	if _, ok, err := r.store.ItemName(context.Background(), 12345); err != nil || ok {
		t.Fatalf("missing item = %v %v", ok, err)
	}
	if n, ok, err := r.store.RegionName(context.Background(), 10000002); err != nil || !ok || n != "The Forge" {
		t.Fatalf("region = %q %v %v", n, ok, err)
	}
	if n, reg, ok, err := r.store.Station(context.Background(), 60003760); err != nil || !ok || n != "Jita IV - Moon 4" || reg != id.Region(10000002) {
		t.Fatalf("station = %q %d %v %v", n, reg, ok, err)
	}
}

func lvl(h int64, volume uint64) domain.Level { return domain.Level{Price: *price(h), Volume: volume} }

func ladder(loc uint64) domain.LocationLadder {
	return domain.LocationLadder{LocationID: loc, Asks: []domain.Level{lvl(1000, 5), lvl(1010, 2)}, Bids: []domain.Level{lvl(900, 7)}, AsksTruncated: true}
}

func TestStoringLaddersWritesLevelsFlagsAndMarksTheSnapshot(t *testing.T) {
	r := setup(t)
	sid := r.hold("contracts:ws:1", forge)
	snap := application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 1000, OrderCount: 3, WithLevels: true, Ladders: []domain.LocationLadder{ladder(60003760)}}
	if _, err := r.store.StoreSnapshot(context.Background(), sid, snap, rows(1000, 900), nil); err != nil {
		t.Fatal(err)
	}
	if got := r.count(`SELECT levels_stored FROM market_data_snapshots`); got != 1 {
		t.Fatalf("levels_stored = %d", got)
	}
	if got := r.count(`SELECT COUNT(*) FROM market_data_snapshot_levels`); got != 3 {
		t.Fatalf("level rows = %d", got)
	}
	lv, err := r.store.Levels(context.Background(), forge, 60003760)
	if err != nil || lv == nil {
		t.Fatalf("levels = %+v %v", lv, err)
	}
	if lv.ObservedAt != t0 || len(lv.Asks) != 2 || len(lv.Bids) != 1 || !lv.AsksTruncated || lv.BidsTruncated {
		t.Fatalf("levels = %+v", lv)
	}
	if lv.Asks[0].Price.Hundredths() != 1000 || lv.Asks[0].Volume != 5 || lv.Asks[1].Price.Hundredths() != 1010 || lv.Bids[0].Volume != 7 {
		t.Fatalf("order of levels: %+v", lv)
	}
	// A location with orders in the snapshot but no stored ladder is an empty book, not missing.
	other, err := r.store.Levels(context.Background(), forge, 60003761)
	if err != nil || other == nil || len(other.Asks) != 0 || len(other.Bids) != 0 || other.AsksTruncated {
		t.Fatalf("empty book = %+v %v", other, err)
	}
}

func TestASnapshotWrittenWithoutLevelsHasNoDepthNotAnEmptyBook(t *testing.T) {
	r := setup(t)
	sid := r.hold("contracts:ws:1", forge)
	if _, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0, OrderCount: 1}, rows(1000, 900), nil); err != nil {
		t.Fatal(err)
	}
	if lv, err := r.store.Levels(context.Background(), forge, 60003760); err != nil || lv != nil {
		t.Fatalf("levels = %+v %v, want none", lv, err)
	}
	if lv, err := r.store.Levels(context.Background(), tritan, 60003760); err != nil || lv != nil {
		t.Fatalf("a market never held = %+v %v", lv, err)
	}
}

func TestANewSnapshotReplacesTheLevelsAndTheFlags(t *testing.T) {
	r := setup(t)
	sid := r.hold("contracts:ws:1", forge)
	first := application.NewSnapshot{ObservedAt: t0, FetchedAt: t0, OrderCount: 1, WithLevels: true, Ladders: []domain.LocationLadder{ladder(60003760)}}
	second := application.NewSnapshot{ObservedAt: t0 + 1, FetchedAt: t0, OrderCount: 1, WithLevels: true,
		Ladders: []domain.LocationLadder{{LocationID: 60003760, Asks: []domain.Level{lvl(2000, 1)}}}}
	for _, s := range []application.NewSnapshot{first, second} {
		if _, err := r.store.StoreSnapshot(context.Background(), sid, s, rows(1000, 900), nil); err != nil {
			t.Fatal(err)
		}
	}
	lv, err := r.store.Levels(context.Background(), forge, 60003760)
	if err != nil || lv == nil || len(lv.Asks) != 1 || lv.Asks[0].Price.Hundredths() != 2000 || len(lv.Bids) != 0 || lv.AsksTruncated {
		t.Fatalf("levels = %+v %v", lv, err)
	}
	if got := r.count(`SELECT COUNT(*) FROM market_data_snapshot_levels`); got != 1 {
		t.Fatalf("level rows = %d", got)
	}
}

func TestAnOlderObservationDoesNotReplaceTheLevels(t *testing.T) {
	r := setup(t)
	sid := r.hold("contracts:ws:1", forge)
	newer := application.NewSnapshot{ObservedAt: t0 + 10, FetchedAt: t0, OrderCount: 1, WithLevels: true, Ladders: []domain.LocationLadder{ladder(60003760)}}
	older := application.NewSnapshot{ObservedAt: t0, FetchedAt: t0, OrderCount: 1, WithLevels: true,
		Ladders: []domain.LocationLadder{{LocationID: 60003760, Asks: []domain.Level{lvl(5, 1)}}}}
	for _, s := range []application.NewSnapshot{newer, older} {
		if _, err := r.store.StoreSnapshot(context.Background(), sid, s, rows(1000, 900), nil); err != nil {
			t.Fatal(err)
		}
	}
	lv, _ := r.store.Levels(context.Background(), forge, 60003760)
	if lv == nil || lv.ObservedAt != t0+10 || lv.Asks[0].Price.Hundredths() != 1000 {
		t.Fatalf("levels = %+v", lv)
	}
}

// The validators of every page are stored with the snapshot, in page order, and read back whole;
// a snapshot stored without them reads back with none (it is then read in full, never confirmed).
func TestPageETagsRoundTripInPageOrderAndAbsentOnesReadAsNone(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	ctx := context.Background()
	put := func(observed clock.Millis, etags []string) {
		t.Helper()
		if _, err := r.store.StoreSnapshot(ctx, sid, application.NewSnapshot{ObservedAt: observed, FetchedAt: observed, ETag: "e", PageETags: etags, OrderCount: 1}, rows(1000, 900), nil); err != nil {
			t.Fatal(err)
		}
	}
	put(t0, nil)
	if h, err := r.store.SnapshotHead(ctx, sid); err != nil || h == nil || len(h.PageETags) != 0 {
		t.Fatalf("head without validators = %+v %v", h, err)
	}
	put(t0+1, []string{`"b"`, `"a"`, ""})
	h, err := r.store.SnapshotHead(ctx, sid)
	if err != nil || h == nil || strings.Join(h.PageETags, "|") != `"b"|"a"|` || len(h.PageETags) != 3 {
		t.Fatalf("head = %+v %v", h, err)
	}
}

// The confirmation belongs to one observation with one set of page validators: the same observation
// with another validator on any page (or another page count) is new data and clears it, the same
// validators keep it. A 304 on page one can never leave a confirmation over a changed later page.
func TestTheConfirmationSurvivesOnlyTheSameObservationWithTheSamePageETags(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		next []string
		kept bool
	}{
		"same validators":    {[]string{"a", "b"}, true},
		"page 2 changed":     {[]string{"a", "b2"}, false},
		"page 1 changed":     {[]string{"a2", "b"}, false},
		"a page was added":   {[]string{"a", "b", "c"}, false},
		"a page was removed": {[]string{"a"}, false},
		"validators dropped": {nil, false},
		"same, other order":  {[]string{"b", "a"}, false},
	} {
		r := setup(t)
		sid := r.hold("alert:1", forge)
		put := func(etags []string) {
			t.Helper()
			if _, err := r.store.StoreSnapshot(ctx, sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 1000, ETag: "a", PageETags: etags, OrderCount: 1}, rows(1000, 900), nil); err != nil {
				t.Fatal(err)
			}
		}
		put([]string{"a", "b"})
		if err := r.store.TouchSnapshot(ctx, sid, t0+600_000, 0); err != nil {
			t.Fatal(err)
		}
		put(tc.next)
		snap, _ := r.store.Snapshot(ctx, forge)
		if got := snap.ConfirmedAt != 0; got != tc.kept {
			t.Fatalf("%s: ConfirmedAt %d, kept = %v, want %v", name, snap.ConfirmedAt, got, tc.kept)
		}
	}
}
