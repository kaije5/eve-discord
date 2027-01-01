package pgstore_test

import (
	"context"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/domain"
)

// A price that a float64 cannot hold (2^53 + 1 hundredths) is read back exactly.
func TestPricesBeyondFloatPrecisionRoundTripExactly(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	if _, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 1000, OrderCount: 1}, rows(1000, 900), nil); err != nil {
		t.Fatal(err)
	}
	const exact = int64(9_007_199_254_740_993)
	r.exec(`UPDATE market_data_snapshot_locations SET best_sell = $1, best_buy = $1`, exact)
	snap, err := r.store.Snapshot(context.Background(), forge)
	if err != nil || snap == nil || len(snap.Locations) == 0 {
		t.Fatalf("snapshot = %+v %v", snap, err)
	}
	for _, l := range snap.Locations {
		if l.BestSell == nil || l.BestSell.Hundredths() != exact || l.BestBuy == nil && l.LocationID == 60003760 {
			t.Fatalf("location %+v lost precision", l)
		}
	}
	if _, err := money.NewPrice(exact); err != nil {
		t.Fatal(err)
	}
}

// A snapshot is read in one transaction: its time is never paired with the prices of another
// snapshot, however often a collection replaces it meanwhile.
func TestASnapshotHeaderAndItsPricesComeFromOneRead(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	if _, err := r.store.StoreSnapshot(context.Background(), sid, application.NewSnapshot{ObservedAt: 1, FetchedAt: 1, OrderCount: 1}, rows(1000, 900), nil); err != nil {
		t.Fatal(err)
	}
	writer := r.conn
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := int64(2); n < 150; n++ {
			select {
			case <-stop:
				return
			default:
			}
			tx, err := writer.Begin(context.Background())
			if err != nil {
				return
			}
			_, _ = tx.Exec(context.Background(), `UPDATE market_data_snapshots SET observed_at = $1`, n)
			_, _ = tx.Exec(context.Background(), `UPDATE market_data_snapshot_locations SET best_sell = $1`, n)
			_ = tx.Commit(context.Background())
		}
	}()
	for range 300 {
		snap, err := r.store.Snapshot(context.Background(), forge)
		if err != nil || snap == nil {
			t.Fatalf("snapshot = %+v %v", snap, err)
		}
		if snap.ObservedAt > 1 {
			for _, l := range snap.Locations {
				if l.BestSell == nil || l.BestSell.Hundredths() != int64(snap.ObservedAt) {
					t.Fatalf("observed_at %d paired with a price of %v", snap.ObservedAt, l.BestSell)
				}
			}
		}
	}
	close(stop)
	wg.Wait()
}

// The days and the revision a baseline is computed from come from one read: a collection commit moves
// both together and a reader never sees one without the other.
func TestHistoryDaysAndTheBaselineRevisionComeFromOneRead(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	err := r.store.RecordHistory(context.Background(), sid, application.HistoryUpdate{
		Days: []domain.HistoryDay{day(100, 1)}, FetchedAt: 1, ScheduleKey: application.HistoryKey(forge), LoadFrom: 90,
		Recompute: func([]domain.HistoryDay) ([]market.Baseline, *application.Event) {
			return []market.Baseline{{Average: *price(1), WindowDays: 7, DaysUsed: 1, TotalVolume: 10}}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	writer := r.conn
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := int64(2); n < 150; n++ {
			select {
			case <-stop:
				return
			default:
			}
			tx, err := writer.Begin(context.Background())
			if err != nil {
				return
			}
			_, _ = tx.Exec(context.Background(), `UPDATE market_data_history SET average = $1`, n)
			_, _ = tx.Exec(context.Background(), `UPDATE market_data_baselines SET computed_at = $1`, n)
			_ = tx.Commit(context.Background())
		}
	}()
	for range 300 {
		days, rev, err := r.store.History(context.Background(), forge, 90, 7)
		if err != nil || len(days) != 1 {
			t.Fatalf("history = %v %v", days, err)
		}
		if days[0].Average.Hundredths() != int64(rev) {
			t.Fatalf("average %d paired with revision %d", days[0].Average.Hundredths(), rev)
		}
	}
	close(stop)
	wg.Wait()
}

// Storing the same observation twice leaves one snapshot and one event.
func TestTheSameObservationDeliveredTwiceStoresOneSnapshotAndOneEvent(t *testing.T) {
	r := setup(t)
	sid := r.hold("alert:1", forge)
	snap := application.NewSnapshot{ObservedAt: t0, FetchedAt: t0 + 1000, ETag: "e1", Expires: t0 + 300_000, OrderCount: 3}
	for range 2 {
		if _, err := r.store.StoreSnapshot(context.Background(), sid, snap, rows(1000, 900), event(1, "snapshot:1:a")); err != nil {
			t.Fatal(err)
		}
	}
	if r.count(`SELECT COUNT(*) FROM market_data_snapshots`) != 1 || r.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key = 'snapshot:1:a'`) != 1 {
		t.Fatal("a repeated delivery stored more than once")
	}
}
