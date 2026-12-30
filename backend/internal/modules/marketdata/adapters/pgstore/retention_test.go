package pgstore_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

const msPerDay = 86_400_000

// pruneNow is a clock far from the epoch so day arithmetic cannot go negative.
const pruneNow = clock.Millis(400 * msPerDay)

var policy = application.RetentionPolicy{SnapshotDays: 30, HistoryDays: 365, BaselineFloorDays: 90}

// subscription inserts a market row with the given demand and, when fetchedDaysAgo >= 0, a stored
// snapshot with one location row.
func (r rig) subscription(id, demand int64, fetchedDaysAgo int64) {
	r.t.Helper()
	r.exec(`INSERT INTO market_data_subscriptions (id, region_id, type_id, demand, created_at) VALUES ($1, 10000002, $1, $2, 0)`, id, demand)
	if fetchedDaysAgo >= 0 {
		at := int64(pruneNow) - fetchedDaysAgo*msPerDay
		r.exec(`INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, etag, order_count) VALUES ($1, $2, $2, 'e', 1)`, id, at)
		r.exec(`INSERT INTO market_data_snapshot_locations (subscription_id, location_id, sell_volume, buy_volume) VALUES ($1, 1, 1, 1)`, id)
	}
}

func (r rig) prune(p application.RetentionPolicy, batch int) application.PruneReport {
	r.t.Helper()
	rep, err := r.store.Prune(context.Background(), pruneNow, p, batch)
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func TestPruneRemovesOnlyUnusedSnapshotsOlderThanTheCutoffWithTheirLocations(t *testing.T) {
	r := setup(t)
	r.subscription(1, 0, 31)  // unused, expired
	r.subscription(2, 0, 30)  // unused, exactly at the cutoff: kept
	r.subscription(3, 2, 300) // still wanted: kept however old
	r.subscription(4, 0, -1)  // never fetched
	rep := r.prune(policy, 100)
	if rep.Snapshots != 1 || rep.HistoryRows != 0 {
		t.Fatalf("report %+v", rep)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_data_snapshots`); n != 2 {
		t.Fatalf("snapshots %d", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_data_snapshot_locations`); n != 2 {
		t.Fatalf("locations %d", n)
	}
	if again := r.prune(policy, 100); again != (application.PruneReport{}) {
		t.Fatalf("a second run removed %+v", again)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_data_subscriptions`); n != 4 {
		t.Fatalf("subscriptions are configuration and stay: %d", n)
	}
}

func TestPruneHistoryCutoffIsInUTCDaysAndNeverBelowTheBaselineWindow(t *testing.T) {
	r := setup(t)
	r.subscription(1, 1, -1)
	today := int64(domain.DayContaining(pruneNow))
	// First kept day = today - 365: today-366 goes, today-365 stays.
	for _, day := range []int64{today - 366, today - 365, today - 1} {
		r.exec(`INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) VALUES (1, $1, 1, 1, 1)`, day)
	}
	if rep := r.prune(policy, 100); rep.HistoryRows != 1 {
		t.Fatalf("report %+v", rep)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_data_history`); n != 2 {
		t.Fatalf("history rows %d", n)
	}
	// A short setting cannot cut into the 365-day row set below the 90-day baseline window: the
	// floor is 90, so only days before today-90 go.
	short := application.RetentionPolicy{SnapshotDays: 30, HistoryDays: 7, BaselineFloorDays: 90}
	r.exec(`INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) VALUES (1, $1, 1, 1, 1), (1, $2, 1, 1, 1)`, today-91, today-90)
	if rep := r.prune(short, 100); rep.HistoryRows != 2 {
		t.Fatalf("report %+v: today-365 and today-91 go; today-90 and today-1 stay", rep)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_data_history`); n != 2 {
		t.Fatalf("history rows %d", n)
	}
	// A setting longer than the floor keeps more.
	long := application.RetentionPolicy{SnapshotDays: 30, HistoryDays: 1000, BaselineFloorDays: 90}
	r.exec(`INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) VALUES (1, $1, 1, 1, 1)`, today-500)
	if rep := r.prune(long, 100); rep.HistoryRows != 0 {
		t.Fatalf("report %+v", rep)
	}
}

func TestPruneKeepsBaselinesAndHistoryValidators(t *testing.T) {
	r := setup(t)
	r.subscription(1, 1, -1)
	r.exec(`INSERT INTO market_data_baselines (subscription_id, window_days, average, days_used, total_volume, computed_at) VALUES (1, 30, 5, 30, 9, 0)`)
	r.exec(`INSERT INTO market_data_history_state (subscription_id, etag, fetched_at) VALUES (1, 'h', 0)`)
	r.prune(policy, 100)
	if r.count(`SELECT COUNT(*) FROM market_data_baselines`) != 1 || r.count(`SELECT COUNT(*) FROM market_data_history_state`) != 1 {
		t.Fatal("stored baselines and history validators describe the retained days and must survive")
	}
}

func TestPruneWorkIsBoundedAndWantedMarketsDoNotStarveExpiredOnes(t *testing.T) {
	r := setup(t)
	// Wanted markets come first by id and must not hide the expired ones behind them.
	for id := int64(1); id <= 3; id++ {
		r.subscription(id, 1, 100)
	}
	for id := int64(4); id <= 8; id++ {
		r.subscription(id, 0, 100)
	}
	var runs []int64
	for {
		rep := r.prune(policy, 2)
		if rep.Snapshots == 0 {
			break
		}
		runs = append(runs, rep.Snapshots)
	}
	if fmt.Sprint(runs) != "[2 2 1]" {
		t.Fatalf("batches %v", runs)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_data_snapshots`); n != 3 {
		t.Fatalf("snapshots %d", n)
	}
}

func TestPruneHistoryIsBoundedPerCall(t *testing.T) {
	r := setup(t)
	r.subscription(1, 1, -1)
	today := int64(domain.DayContaining(pruneNow))
	for i := range int64(5) {
		r.exec(`INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) VALUES (1, $1, 1, 1, 1)`, today-400-i)
	}
	var runs []int64
	for {
		rep := r.prune(policy, 2)
		if rep.HistoryRows == 0 {
			break
		}
		runs = append(runs, rep.HistoryRows)
	}
	if fmt.Sprint(runs) != "[2 2 1]" {
		t.Fatalf("batches %v", runs)
	}
}

// A holder locks the subscription row before it writes (Hold). A prune that meets that lock
// skips the market instead of waiting, and a market that has demand when the prune looks is kept.
func TestPruneSkipsAMarketThatAHolderIsChangingAndKeepsItOnceItIsWanted(t *testing.T) {
	r := setup(t)
	r.subscription(1, 0, 100)
	ctx := context.Background()
	tx, err := r.conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM market_data_subscriptions WHERE id = 1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	if rep := r.prune(policy, 100); rep.Snapshots != 0 {
		t.Fatalf("pruned a locked market: %+v", rep)
	}
	if _, err := tx.Exec(ctx, `UPDATE market_data_subscriptions SET demand = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if rep := r.prune(policy, 100); rep.Snapshots != 0 {
		t.Fatalf("pruned a market that has demand: %+v", rep)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_data_snapshots`); n != 1 {
		t.Fatalf("snapshots %d", n)
	}
}
