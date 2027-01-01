package pgstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketdata/application"
)

// A hold is one transaction of the subscription, the holder and the schedules. When the schedule
// insert is refused, nothing of the hold remains.
func TestAHoldWhoseScheduleInsertFailsLeavesNothing(t *testing.T) {
	r := setup(t)
	r.exec(`CREATE FUNCTION refuse_schedule() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	r.exec(`CREATE TRIGGER refuse_schedule BEFORE INSERT ON scheduled_jobs FOR EACH ROW EXECUTE FUNCTION refuse_schedule()`)
	if _, err := r.store.Hold(context.Background(), "a:1", forge, t0); err == nil {
		t.Fatal("a refused schedule must fail the hold")
	}
	if r.count(`SELECT COUNT(*) FROM market_data_subscriptions`) != 0 || r.count(`SELECT COUNT(*) FROM market_data_demand_holders`) != 0 {
		t.Fatal("the hold did not roll back with the schedule insert")
	}
}

// The prefix of ReplaceHolds is text, not a pattern: "a%" must not match "a_b:1".
func TestAHolderPrefixIsLiteralNotAPattern(t *testing.T) {
	r := setup(t)
	r.hold("a_b:1", forge)
	for _, prefix := range []string{"a%", "_", "%", "a_b%"} {
		if _, err := r.store.ReplaceHolds(context.Background(), prefix, nil, t0); err != nil {
			t.Fatalf("%q: %v", prefix, err)
		}
		if r.demand(forge) != 1 {
			t.Fatalf("prefix %q released a holder it does not spell", prefix)
		}
	}
	if _, err := r.store.ReplaceHolds(context.Background(), "a_b:", nil, t0); err != nil || r.demand(forge) != 0 {
		t.Fatalf("the literal prefix must release its holder: demand %d %v", r.demand(forge), err)
	}
}

// Both schedules of a market name the market and its subscription in their payload.
func TestTheSchedulePayloadNamesTheMarketAndItsSubscription(t *testing.T) {
	r := setup(t)
	sid := r.hold("a:1", forge)
	want := fmt.Sprintf(`{"subscription_id":%d,"region_id":%d,"type_id":%d}`, int64(sid), forge.Region, forge.Type)
	for _, key := range []string{application.OrdersKey(forge), application.HistoryKey(forge)} {
		var payload string
		if err := r.conn.QueryRow(context.Background(), `SELECT payload::jsonb::text FROM scheduled_jobs WHERE schedule_key = $1`, key).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		var got, exp map[string]any
		if err := jsonUnmarshal(payload, &got); err != nil || jsonUnmarshal(want, &exp) != nil || fmt.Sprint(got) != fmt.Sprint(exp) {
			t.Fatalf("%s payload = %s, want %s (%v)", key, payload, want, err)
		}
	}
}

// Many holders of one market keep its schedules until the last one leaves.
func TestManyHoldersKeepTheSchedulesUntilTheLastLeaves(t *testing.T) {
	r := setup(t)
	const n = 300
	for i := range n {
		r.hold(fmt.Sprintf("a:%d", i), forge)
	}
	if r.schedules() != 2 || r.demand(forge) != n {
		t.Fatalf("schedules %d demand %d", r.schedules(), r.demand(forge))
	}
	for i := range n - 1 {
		if err := r.store.Release(context.Background(), fmt.Sprintf("a:%d", i), t0); err != nil {
			t.Fatal(err)
		}
	}
	if r.demand(forge) != 1 || r.schedules() != 2 {
		t.Fatalf("one holder left: demand %d schedules %d", r.demand(forge), r.schedules())
	}
	if err := r.store.Release(context.Background(), fmt.Sprintf("a:%d", n-1), t0); err != nil {
		t.Fatal(err)
	}
	if r.demand(forge) != 0 || r.schedules() != 0 {
		t.Fatalf("no holder left: demand %d schedules %d", r.demand(forge), r.schedules())
	}
}

// Reconcile applies a changed interval but never moves a schedule's next run.
func TestReconcileAppliesAChangedIntervalWithoutMovingTheNextRun(t *testing.T) {
	r := setup(t)
	r.hold("a:1", forge)
	r.exec(`UPDATE scheduled_jobs SET next_run_at = 4242, interval_ms = 1000`)
	if _, err := r.store.Reconcile(context.Background(), t0); err != nil {
		t.Fatal(err)
	}
	var interval, next int64
	if err := r.conn.QueryRow(context.Background(), `SELECT interval_ms, next_run_at FROM scheduled_jobs WHERE schedule_key = $1`, application.OrdersKey(forge)).Scan(&interval, &next); err != nil {
		t.Fatal(err)
	}
	if interval != 300_000 || next != 4242 {
		t.Fatalf("interval %d next run %d, want the configured interval and the old next run", interval, next)
	}
}

// Reconcile racing with holds never removes the schedules of a market that is held meanwhile, and
// leaves exactly two schedules per held market.
func TestReconcileRacingWithHoldsNeverRemovesAHeldMarketsSchedules(t *testing.T) {
	r := setup(t)
	r.exec(`INSERT INTO market_data_types (type_id, name, name_lower, marketable) VALUES (36, 'Mexallon', 'mexallon', 1)`)
	markets := []market.Market{forge, {Region: forge.Region, Type: 36}}
	for round := range 15 {
		m := markets[round%2]
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := r.store.Reconcile(context.Background(), t0); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := r.store.Hold(context.Background(), fmt.Sprintf("late:%d", round), m, t0); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		held := r.count(`SELECT COUNT(*) FROM market_data_subscriptions WHERE demand > 0`)
		if got := r.schedules(); got != 2*held {
			t.Fatalf("round %d: %d schedules for %d held markets", round, got, held)
		}
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
