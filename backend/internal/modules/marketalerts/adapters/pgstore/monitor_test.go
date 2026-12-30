package pgstore_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	mon "github.com/kaije5/eve-discord/backend/internal/kernel/monitoring"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

const (
	freshness  = 15 * time.Minute
	unprovenAt = t0 + 10_000
	workerMs   = 45_000
	dayMs      = 24 * 60 * 60 * 1000
	minuteMs   = 60_000
)

// inputs answers the demand questions from memory, so a test states what the market looks like.
type inputs struct {
	demanded []mon.DemandedMarket
	holds    map[market.Market]uint64
}

func (i *inputs) Demanded(context.Context) ([]mon.DemandedMarket, error) { return i.demanded, nil }

func (i *inputs) HolderCounts(_ context.Context, prefix string) ([]mon.HolderCount, error) {
	if prefix != "market-alerts:" {
		return nil, nil
	}
	var out []mon.HolderCount
	for m, n := range i.holds {
		out = append(out, mon.HolderCount{Market: m, Count: n})
	}
	return out, nil
}

// monRig is a migrated database that tests fill with raw rows: the monitors read the tables
// only, so the rows are written the way the evaluator and the delivery worker leave them.
type monRig struct {
	t    *testing.T
	conn *pgx.Conn
	in   *inputs
	eval *pgstore.EvaluationMonitor
	del  *pgstore.DeliveryMonitor
	n    int
}

func newMonRig(t *testing.T) *monRig {
	t.Helper()
	db := pgtest.Migrated(t)
	pool, err := pg.Open(context.Background(), pg.Config{URL: secret.New(db.URL), MaxConns: 4, AcquireTimeout: 5 * time.Second,
		StatementTimeout: 20 * time.Second, LockTimeout: 5 * time.Second, IdleInTxTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	in := &inputs{holds: map[market.Market]uint64{}}
	return &monRig{t: t, conn: pgtest.Connect(t, db), in: in,
		eval: pgstore.NewEvaluationMonitor(pool, in, in, freshness, unprovenAt), del: pgstore.NewDeliveryMonitor(pool)}
}

func (r *monRig) exec(sql string, args ...any) {
	r.t.Helper()
	if _, err := r.conn.Exec(context.Background(), sql, args...); err != nil {
		r.t.Fatal(err)
	}
}

func i64(v int64) *int64   { return &v }
func str(s string) *string { return &s }

// coverage is the proof an alert holds of the last evaluation.
type coverage struct{ observed, revision, valid *int64 }

// alert inserts one alert. A window makes it an average alert.
func (r *monRig) alert(mk market.Market, status string, window *int64, updated clock.Millis, c coverage, evaluated *int64) {
	r.t.Helper()
	r.n++
	kind, price, pct := "price", i64(100), (*string)(nil)
	if window != nil {
		kind, price, pct = "average", nil, str("10")
	}
	r.exec(`INSERT INTO market_alerts_alerts (demand_key, owner_id, region_id, type_id, scope, side, kind, direction, price_threshold,
percent_threshold, window_days, repeat, cooldown_ms, status, created_at, updated_at, last_evaluated_at, covered_observed_at,
covered_baseline_revision, covered_inputs_valid)
VALUES ($1, 1, $2, $3, 'region', 'sell', $4, 'above', $5, $6, $7, 0, 0, $8, 0, $9, $10, $11, $12, $13)`,
		fmt.Sprintf("key-%d", r.n), int64(mk.Region), int64(mk.Type), kind, price, pct, window, status, int64(updated), evaluated, c.observed, c.revision, c.valid)
}

func (r *monRig) evaluation(at clock.Millis) mon.StageEvidence {
	r.t.Helper()
	e, err := r.eval.Collect(context.Background(), at)
	if err != nil {
		r.t.Fatal(err)
	}
	return e
}

func demand(mk market.Market, observed, fetched clock.Millis, baselines map[uint32]clock.Millis) mon.DemandedMarket {
	return mon.DemandedMarket{Market: mk, DemandSince: t0, Snapshot: &mon.SnapshotState{ObservedAt: observed, FetchedAt: fetched}, Baselines: baselines}
}

// current is an alert that evaluated the snapshot observed at t0+1000.
func current() coverage { return coverage{observed: i64(int64(t0) + 1_000), valid: i64(1)} }

func TestEvaluationStageIsEvaluation(t *testing.T) {
	r := newMonRig(t)
	if r.eval.Stage() != mon.Evaluation || r.del.Stage() != mon.Delivery {
		t.Fatalf("%s %s", r.eval.Stage(), r.del.Stage())
	}
}

func TestNoActiveAlertsExpectNothing(t *testing.T) {
	r := newMonRig(t)
	r.alert(forge, "paused", nil, t0, coverage{}, nil)
	r.alert(forge, "completed", nil, t0, coverage{}, nil)
	r.alert(forge, "deleted", nil, t0, coverage{}, nil)
	e := r.evaluation(t0 + minuteMs)
	if e.Expected != 0 || e.Current != 0 || len(e.Outstanding) != 0 || e.OldestDueSince != nil || e.LastSuccess != nil || e.Crossings != nil {
		t.Fatalf("%+v", e)
	}
}

func TestAnEvaluatedAlertIsCurrentAndRepeatsChangeNothing(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+1_000, t0+2_000, nil)}
	r.in.holds[forge] = 1
	r.alert(forge, "active", nil, t0+3_000, current(), i64(int64(t0)+3_000))
	e1 := r.evaluation(t0 + minuteMs)
	e2 := r.evaluation(t0 + minuteMs)
	if e1.Expected != 1 || e1.Current != 1 || len(e1.Outstanding) != 0 || e1.OldestDueSince != nil || e1.LastSuccess == nil || *e1.LastSuccess != t0+3_000 {
		t.Fatalf("%+v", e1)
	}
	if e2.Current != 1 || *e2.LastSuccess != *e1.LastSuccess {
		t.Fatalf("%+v", e2)
	}
}

func TestANewSnapshotMakesTheAlertPendingFromWhenItArrived(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+50_000, t0+60_000, nil)}
	r.in.holds[forge] = 1
	r.alert(forge, "active", nil, t0+3_000, current(), nil)
	e := r.evaluation(t0 + 70_000)
	if e.Outstanding[mon.AlertPending] != 1 || e.Current != 0 || e.OldestDueSince == nil || *e.OldestDueSince != t0+60_000 {
		t.Fatalf("the pending age starts when the input arrived, not when the alert was last touched: %+v", e)
	}
	if len(e.DueUnits) != 1 {
		t.Fatalf("due work must be named: %+v", e.DueUnits)
	}
	for _, since := range e.DueUnits {
		if since != *e.OldestDueSince {
			t.Fatalf("%v", e.DueUnits)
		}
	}
}

func TestSameUnfinishedWorkKeepsItsIdentityAndDifferentWorkDiffers(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+50_000, t0+60_000, nil)}
	r.in.holds[forge] = 2
	r.alert(forge, "active", nil, t0+3_000, current(), nil)
	first := r.evaluation(t0 + 70_000)
	// A newer snapshot for the same unfinished work moves its age, not its identity.
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+110_000, t0+120_000, nil)}
	second := r.evaluation(t0 + 130_000)
	for unit := range first.DueUnits {
		if _, ok := second.DueUnits[unit]; !ok {
			t.Fatalf("the same unfinished work got a new identity: %v -> %v", first.DueUnits, second.DueUnits)
		}
	}
	// An alert in another coverage state is other work.
	r.alert(forge, "active", nil, t0+3_000, coverage{observed: i64(int64(t0) + 5_000), valid: i64(1)}, nil)
	if third := r.evaluation(t0 + 130_000); len(third.DueUnits) != 2 {
		t.Fatalf("%+v", third.DueUnits)
	}
}

func TestABaselineOnlyChangeInvalidatesAverageCoverage(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+1_000, t0+2_000, map[uint32]clock.Millis{7: t0 + 90_000})}
	r.in.holds[forge] = 1
	r.alert(forge, "active", i64(7), t0+3_000, coverage{observed: i64(int64(t0) + 1_000), revision: i64(int64(t0) + 40_000), valid: i64(1)}, nil)
	e := r.evaluation(t0 + 100_000)
	if e.Outstanding[mon.AlertBaselineOutdated] != 1 || e.OldestDueSince == nil || *e.OldestDueSince != t0+90_000 {
		t.Fatalf("%+v", e)
	}
	r.exec(`UPDATE market_alerts_alerts SET covered_baseline_revision = $1`, int64(t0)+90_000)
	if e := r.evaluation(t0 + 100_000); e.Current != 1 || len(e.Outstanding) != 0 {
		t.Fatalf("%+v", e)
	}
}

func TestAnAverageAlertWaitsWhileItsMarketHasNoBaseline(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+1_000, t0+2_000, nil)}
	r.in.holds[forge] = 1
	r.alert(forge, "active", i64(7), t0+3_000, coverage{}, nil)
	e := r.evaluation(t0 + 100_000)
	if e.Outstanding[mon.AlertWaitingInputs] != 1 || e.OldestDueSince != nil || len(e.DueUnits) != 0 {
		t.Fatalf("%+v", e)
	}
}

func TestNoMatchingOrderIsWaitingNotAStall(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+1_000, t0+2_000, nil)}
	r.in.holds[forge] = 1
	r.alert(forge, "active", nil, t0+3_000, coverage{observed: i64(int64(t0) + 1_000), valid: i64(0)}, i64(int64(t0)+3_000))
	e := r.evaluation(t0 + 100_000)
	if e.Outstanding[mon.AlertWaitingInputs] != 1 || e.OldestDueSince != nil {
		t.Fatalf("%+v", e)
	}
}

func TestMissingOrStaleSnapshotsAreWaitingAndBelongToCollection(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{{Market: forge, DemandSince: t0}}
	r.in.holds[forge] = 1
	r.alert(forge, "active", nil, t0+3_000, coverage{}, nil)
	if e := r.evaluation(t0 + 100_000); e.Outstanding[mon.AlertWaitingInputs] != 1 || e.OldestDueSince != nil {
		t.Fatalf("missing: %+v", e)
	}
	// A snapshot exactly at the freshness limit is usable input; one millisecond older is stale.
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0, t0, nil)}
	at := t0 + clock.Millis(freshness.Milliseconds())
	if e := r.evaluation(at); e.Outstanding[mon.AlertPending] != 1 {
		t.Fatalf("at the limit the snapshot is usable: %+v", e)
	}
	if e := r.evaluation(at + 1); e.Outstanding[mon.AlertWaitingInputs] != 1 || e.OldestDueSince != nil {
		t.Fatalf("stale: %+v", e)
	}
}

func TestActiveAlertsBeyondTheHoldsAreOverdueFromTheirActivation(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+1_000, t0+2_000, nil)}
	r.alert(forge, "active", nil, t0+7_000, coverage{}, nil)
	r.alert(forge, "active", nil, t0+9_000, coverage{}, nil)
	r.in.holds[forge] = 1 // one hold for two alerts: one lost its demand
	e := r.evaluation(t0 + 100_000)
	if e.Expected != 2 || e.Outstanding[mon.AlertDemandMissing] != 1 || e.OldestDueSince == nil || *e.OldestDueSince != t0+7_000 {
		t.Fatalf("%+v", e)
	}
	r.in.holds = map[market.Market]uint64{}
	if e := r.evaluation(t0 + 100_000); e.Outstanding[mon.AlertDemandMissing] != 2 {
		t.Fatalf("no holds at all: %+v", e)
	}
}

func TestRowsWithoutABaselineProofArePendingFromTheUnprovenFloor(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+1_000, t0+2_000, map[uint32]clock.Millis{7: t0 + 500})}
	r.in.holds[forge] = 1
	r.alert(forge, "active", i64(7), t0+100, current(), nil)
	e := r.evaluation(t0 + 100_000)
	if e.Outstanding[mon.AlertBaselineOutdated] != 1 || e.OldestDueSince == nil || *e.OldestDueSince != unprovenAt {
		t.Fatalf("a missing proof must not be blamed on time before monitoring: %+v", e)
	}
}

func TestOneStalledAlertIsVisibleAmongHealthyOnes(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+1_000, t0+2_000, nil)}
	r.in.holds[forge] = 5
	for range 4 {
		r.alert(forge, "active", nil, t0+3_000, current(), i64(int64(t0)+3_000))
	}
	r.alert(forge, "active", nil, t0+3_000, coverage{observed: i64(int64(t0) - 5_000), valid: i64(1)}, nil)
	e := r.evaluation(t0 + 100_000)
	if e.Expected != 5 || e.Current != 4 || e.Outstanding[mon.AlertPending] != 1 {
		t.Fatalf("%+v", e)
	}
}

func TestCollectingEvaluationEvidenceWritesNothing(t *testing.T) {
	r := newMonRig(t)
	r.in.demanded = []mon.DemandedMarket{demand(forge, t0+50_000, t0+60_000, nil)}
	r.in.holds[forge] = 1
	r.alert(forge, "active", nil, t0+3_000, current(), nil)
	before := r.rows()
	r.evaluation(t0 + 100_000)
	r.evaluation(t0 + 100_000)
	if after := r.rows(); after != before {
		t.Fatalf("collecting changed the data:\n%s\n%s", before, after)
	}
}

// --- delivery ---

// event inserts one crossing and returns its id.
func (r *monRig) event(outcome, delivery string, created clock.Millis) int64 {
	r.t.Helper()
	r.alert(forge, "active", nil, t0, coverage{}, nil)
	r.n++
	var eid int64
	if err := r.conn.QueryRow(context.Background(),
		`INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
VALUES ($1, (SELECT MAX(alert_id) FROM market_alerts_alerts), 1, $2, 150, $3, $4, $3) RETURNING event_id`,
		fmt.Sprintf("event-%d", r.n), outcome, int64(created), delivery).Scan(&eid); err != nil {
		r.t.Fatal(err)
	}
	return eid
}

func (r *monRig) note(eid int64, state string, attempts int64, updated clock.Millis, next *int64, lastErr *string) {
	r.t.Helper()
	r.exec(`INSERT INTO market_alerts_notifications (event_id, state, attempts, updated_at, next_attempt_at, last_error) VALUES ($1, $2, $3, $4, $5, $6)`,
		eid, state, attempts, int64(updated), next, lastErr)
}

// queued is an eligible event with one delivery row.
func (r *monRig) queued(state string, updated clock.Millis, next *int64, lastErr *string) {
	r.t.Helper()
	attempts := int64(1)
	if state == "pending" {
		attempts = 0
	}
	r.note(r.event("triggered", "pending", updated), state, attempts, updated, next, lastErr)
}

func (r *monRig) delivery(at clock.Millis) mon.StageEvidence {
	r.t.Helper()
	e, err := r.del.Collect(context.Background(), at)
	if err != nil {
		r.t.Fatal(err)
	}
	return e
}

func TestNoCrossingsExpectNothingAndCountZero(t *testing.T) {
	r := newMonRig(t)
	e := r.delivery(t0 + 100_000)
	if e.Expected != 0 || e.Current != 0 || e.Crossings == nil || *e.Crossings != 0 || len(e.Outcomes) != 0 || e.OldestDueSince != nil || e.LastSuccess != nil {
		t.Fatalf("%+v", e)
	}
}

func TestAQueuedFirstAttemptIsDueFromItsQueueTime(t *testing.T) {
	r := newMonRig(t)
	queued := t0 - 7*minuteMs
	r.queued("pending", queued, nil, nil)
	e := r.delivery(t0)
	if e.Expected != 1 || e.Current != 0 || e.Outstanding[mon.DeliveryOverdue] != 1 || e.OldestDueSince == nil || *e.OldestDueSince != queued {
		t.Fatalf("%+v", e)
	}
}

func TestAnEventWithoutADeliveryRowIsMissing(t *testing.T) {
	r := newMonRig(t)
	created := t0 - 2*minuteMs
	r.event("triggered", "pending", created)
	// A cooldown crossing and one suppressed for consent never get a delivery row, and are not missing.
	r.event("cooldown", "suppressed_cooldown", created)
	r.event("triggered", "suppressed_no_consent", created)
	e := r.delivery(t0)
	if e.Expected != 1 || e.Outstanding[mon.DeliveryRowMissing] != 1 || e.OldestDueSince == nil || *e.OldestDueSince != created || e.Outcomes[mon.Suppressed] != 2 {
		t.Fatalf("%+v", e)
	}
}

func TestAFutureRetryIsWaitingAndAPastOneIsOverdue(t *testing.T) {
	r := newMonRig(t)
	now := t0
	r.queued("pending", now-10*minuteMs, i64(int64(now)+4_000), str("temporary"))
	e := r.delivery(now)
	if e.Outstanding[mon.DeliveryRetryScheduled] != 1 || e.OldestDueSince != nil {
		t.Fatalf("a scheduled retry is not overdue: %+v", e)
	}
	e = r.delivery(now + 10_000)
	if e.Outstanding[mon.DeliveryOverdue] != 1 || *e.OldestDueSince != now+4_000 {
		t.Fatalf("%+v", e)
	}
}

func TestAClaimIsInFlightUntilItOutlivesTheWorkerTimeout(t *testing.T) {
	r := newMonRig(t)
	claimed := t0
	r.queued("sending", claimed, nil, nil)
	if e := r.delivery(claimed + workerMs - 1); e.Outstanding[mon.DeliveryInFlight] != 1 || e.OldestDueSince != nil {
		t.Fatalf("%+v", e)
	}
	e := r.delivery(claimed + workerMs)
	if e.Outstanding[mon.DeliveryStuckSending] != 1 || *e.OldestDueSince != claimed+workerMs {
		t.Fatalf("%+v", e)
	}
}

func TestABlockRepairThatNeverFinishesIsReported(t *testing.T) {
	r := newMonRig(t)
	started := t0 - 5*minuteMs
	r.queued("blocking", started, nil, str("50007"))
	e := r.delivery(t0)
	if e.Outstanding[mon.DeliveryBlockedAccount] != 1 || *e.OldestDueSince != started+workerMs {
		t.Fatalf("%+v", e)
	}
	if e := r.delivery(started + 1_000); e.Outstanding[mon.DeliveryInFlight] != 1 {
		t.Fatalf("%+v", e)
	}
}

func TestEveryTerminalOutcomeIsCountedOnceAndSeparately(t *testing.T) {
	r := newMonRig(t)
	at := t0 - 10*minuteMs
	// A retried send that finally succeeded: two attempts, one outcome.
	r.note(r.event("triggered", "pending", at), "sent", 2, at, nil, str("temporary"))
	r.queued("cancelled", at, nil, nil)
	r.queued("suppressed_no_consent", at, nil, nil)
	r.queued("suppressed_blocked", at, nil, nil)
	r.queued("failed", at, nil, str("unknown"))
	r.queued("failed", at, nil, str("unconfirmed"))
	r.queued("failed", at, nil, str("50278"))
	r.queued("failed", at, nil, str("invalid_destination"))
	r.event("cooldown", "suppressed_cooldown", at)
	e := r.delivery(t0)
	want := map[mon.Outcome]uint64{mon.Sent: 1, mon.Cancelled: 1, mon.Suppressed: 3, mon.Unconfirmed: 1, mon.Rejected: 2, mon.Failed: 1}
	if len(e.Outcomes) != len(want) {
		t.Fatalf("%v", e.Outcomes)
	}
	for o, n := range want {
		if e.Outcomes[o] != n {
			t.Errorf("%s: %d, want %d (%v)", o, e.Outcomes[o], n, e.Outcomes)
		}
	}
	// Finished rows are accounted for; the cooldown crossing is an outcome but not a delivery.
	if e.Current != 8 || e.Expected != 8 || len(e.Outstanding) != 0 || *e.Crossings != 9 || e.LastSuccess == nil || *e.LastSuccess != at {
		t.Fatalf("%+v crossings %v", e, e.Crossings)
	}
}

func TestCrossingsFollowWhenTheEventWasCreatedNotWhenDeliveryFinished(t *testing.T) {
	r := newMonRig(t)
	at := t0 + 3*dayMs
	// Created two days ago, delivered a second ago: an outcome of the window, not a crossing of it.
	r.note(r.event("triggered", "pending", at-2*dayMs), "sent", 1, at-1_000, nil, nil)
	// Created in the window and unfinished: a crossing without an outcome.
	r.note(r.event("triggered", "pending", at-1_000), "pending", 0, at-1_000, nil, nil)
	e := r.delivery(at)
	if *e.Crossings != 1 || e.Outcomes[mon.Sent] != 1 {
		t.Fatalf("%+v crossings %v", e, e.Crossings)
	}
}

func TestRowsOlderThanTheWindowAreNotCounted(t *testing.T) {
	r := newMonRig(t)
	at := t0 + 3*dayMs
	start := at - dayMs
	r.note(r.event("triggered", "pending", start-5), "sent", 1, start-1, nil, nil)
	r.note(r.event("triggered", "pending", start), "sent", 1, start, nil, nil)
	e := r.delivery(at)
	if e.Outcomes[mon.Sent] != 1 || *e.Crossings != 1 {
		t.Fatalf("a row exactly at the window start is in, one before it is out: %+v", e)
	}
	// Unfinished work stays visible however old it is.
	r.queued("pending", start-dayMs, nil, nil)
	if e := r.delivery(at); e.Outstanding[mon.DeliveryOverdue] != 1 {
		t.Fatalf("%+v", e)
	}
}

func TestOneOverdueDeliveryStandsOutAmongFinishedOnes(t *testing.T) {
	r := newMonRig(t)
	for range 20 {
		r.queued("sent", t0-minuteMs, nil, nil)
	}
	r.queued("pending", t0-6*minuteMs, nil, nil)
	e := r.delivery(t0)
	if e.Expected != 21 || e.Current != 20 || e.Outstanding[mon.DeliveryOverdue] != 1 || *e.LastSuccess != t0-minuteMs {
		t.Fatalf("%+v", e)
	}
}

func TestCollectingDeliveryEvidenceWritesNothing(t *testing.T) {
	r := newMonRig(t)
	r.queued("pending", t0-6*minuteMs, nil, nil)
	r.event("triggered", "pending", t0-6*minuteMs)
	before := r.rows()
	r.delivery(t0)
	r.delivery(t0)
	if after := r.rows(); after != before {
		t.Fatalf("collecting changed the data:\n%s\n%s", before, after)
	}
}

// rows is a fingerprint of everything a monitor could touch, including the outbox and the job tables.
func (r *monRig) rows() string {
	r.t.Helper()
	var s string
	if err := r.conn.QueryRow(context.Background(), `SELECT
(SELECT COALESCE(string_agg(c1, ','), '') FROM (SELECT (event_id, state, attempts, updated_at)::text AS c1 FROM market_alerts_notifications ORDER BY 1) x) || '|' ||
(SELECT COALESCE(string_agg(c2, ','), '') FROM (SELECT (alert_id, version, updated_at, status)::text AS c2 FROM market_alerts_alerts ORDER BY 1) y) || '|' ||
(SELECT count(*)::text FROM market_alerts_events) || '|' || (SELECT count(*)::text FROM outbox)`).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}
