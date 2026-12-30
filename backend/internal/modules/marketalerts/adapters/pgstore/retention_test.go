package pgstore_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
)

const pruneCutoff = clock.Millis(1_000)

func (r rig) alertRow(id int64, status string, updatedAt int64) {
	r.t.Helper()
	r.exec(`INSERT INTO market_alerts_alerts (alert_id, demand_key, owner_id, region_id, type_id, scope, side, kind, direction,
price_threshold, repeat, cooldown_ms, status, created_at, updated_at)
VALUES ($1, $2, 1, 10000002, 34, 'region', 'sell', 'price', 'above', 100, 1, 0, $3, 0, $4)`, id, fmt.Sprintf("k%d", id), status, updatedAt)
}

// eventRow inserts one crossing; state is the notification state, or "" for no notification row.
func (r rig) eventRow(id, alert, createdAt int64, delivery, state string) {
	r.t.Helper()
	r.exec(`INSERT INTO market_alerts_events (event_id, event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
VALUES ($1, $2, $3, 1, 'triggered', 1, 0, $4, $5)`, id, fmt.Sprintf("e%d", id), alert, delivery, createdAt)
	if state != "" {
		r.exec(`INSERT INTO market_alerts_notifications (event_id, state, updated_at) VALUES ($1, $2, 0)`, id, state)
	}
}

func (r rig) idsOf(column, table string) []int64 {
	r.t.Helper()
	rows, err := r.conn.Query(context.Background(), "SELECT "+column+" FROM "+table+" ORDER BY "+column)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func (r rig) pruneAlerts(budget int) application.PruneReport {
	r.t.Helper()
	rep, err := r.store.Prune(context.Background(), pruneCutoff, budget)
	if err != nil {
		r.t.Fatal(err)
	}
	return rep
}

func TestPruneRemovesFinishedHistoryAndProtectsUnfinishedDelivery(t *testing.T) {
	r := setup(t)
	r.alertRow(1, "active", 0)
	// Old, finished, but not the newest of the alert: removed with the notification.
	r.eventRow(1, 1, 999, "pending", "sent")
	r.eventRow(2, 1, 999, "suppressed_cooldown", "")
	r.eventRow(3, 1, 999, "pending", "failed")
	r.eventRow(0, 1, 999, "pending", "cancelled")
	// Old but unfinished: kept however old.
	r.eventRow(4, 1, 999, "pending", "pending")
	r.eventRow(5, 1, 999, "pending", "sending")
	r.eventRow(6, 1, 999, "pending", "blocking")
	r.eventRow(7, 1, 999, "pending", "") // a crossing still waiting for its notification row
	// At the cutoff and newer: kept.
	r.eventRow(8, 1, 1000, "pending", "sent")
	r.eventRow(9, 1, 1001, "pending", "sent")
	rep := r.pruneAlerts(100)
	if rep != (application.PruneReport{Events: 4, Alerts: 0}) {
		t.Fatalf("report %+v", rep)
	}
	if got := r.idsOf("event_id", "market_alerts_events"); !slices.Equal(got, []int64{4, 5, 6, 7, 8, 9}) {
		t.Fatalf("events %v", got)
	}
	if got := r.idsOf("event_id", "market_alerts_notifications"); !slices.Equal(got, []int64{4, 5, 6, 8, 9}) {
		t.Fatalf("notifications %v", got)
	}
	if again := r.pruneAlerts(100); again != (application.PruneReport{}) {
		t.Fatalf("a second run removed %+v", again)
	}
}

func TestPruneKeepsTheNewestCrossingOfALiveAlertEvenWhenOld(t *testing.T) {
	r := setup(t)
	r.alertRow(1, "active", 0)
	r.eventRow(1, 1, 995, "pending", "sent")
	r.eventRow(2, 1, 999, "pending", "sent")
	r.pruneAlerts(100)
	if got := r.idsOf("event_id", "market_alerts_events"); !slices.Equal(got, []int64{2}) {
		t.Fatalf("events %v", got)
	}
}

func TestPruneRemovesDeletedAlertsAfterTheirHistoryAndOnlyWhenOldEnough(t *testing.T) {
	r := setup(t)
	r.alertRow(1, "deleted", 999)  // history goes, old: removed
	r.alertRow(2, "deleted", 1000) // at the cutoff: kept
	r.alertRow(3, "deleted", 999)  // still has unfinished delivery: kept
	r.alertRow(4, "paused", 999)   // not deleted: kept
	r.eventRow(1, 1, 999, "pending", "sent")
	r.eventRow(2, 3, 999, "pending", "pending")
	first := r.pruneAlerts(100)
	second := r.pruneAlerts(100)
	if first.Events+second.Events != 1 || first.Alerts+second.Alerts != 1 {
		t.Fatalf("reports %+v then %+v", first, second)
	}
	if got := r.idsOf("alert_id", "market_alerts_alerts"); !slices.Equal(got, []int64{2, 3, 4}) {
		t.Fatalf("alerts %v", got)
	}
}

func TestPruneWorkIsBoundedAndProtectedRowsDoNotStarveTheRest(t *testing.T) {
	r := setup(t)
	r.alertRow(1, "deleted", 0)
	for id := int64(1); id <= 3; id++ {
		r.eventRow(id, 1, 999, "pending", "pending")
	}
	for id := int64(4); id <= 8; id++ {
		r.eventRow(id, 1, 999, "pending", "sent")
	}
	var runs []int64
	for {
		rep := r.pruneAlerts(2)
		if rep.Events == 0 {
			break
		}
		runs = append(runs, rep.Events)
	}
	if fmt.Sprint(runs) != "[2 2 1]" {
		t.Fatalf("batches %v", runs)
	}
	if got := r.idsOf("event_id", "market_alerts_events"); !slices.Equal(got, []int64{1, 2, 3}) {
		t.Fatalf("events %v", got)
	}
}
