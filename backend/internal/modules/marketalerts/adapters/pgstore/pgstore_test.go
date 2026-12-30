package pgstore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/kernel/money"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/adapters/pgstore"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
	"github.com/kaije5/eve-discord/backend/internal/platform/pg"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
	"github.com/kaije5/eve-discord/backend/internal/platform/sqlcheck"
)

func TestMain(m *testing.M) { sqlcheck.Main(m) }

const t0 = clock.Millis(1_800_000_000_000)

var (
	forge = market.Market{Region: 10000002, Type: 34}
	alice = id.NewDiscordUser(111)
	bob   = id.NewDiscordUser(222)
)

type ids struct{ n atomic.Int64 }

// New returns a version 4 UUID shaped identifier, unique per call.
func (i *ids) New() string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", i.n.Add(1)) }

const corr = "11111111-1111-4111-8111-111111111111"

type rig struct {
	t     *testing.T
	store *pgstore.Store
	conn  *pgx.Conn
	ids   *ids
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
	n := &ids{}
	return rig{t: t, store: pgstore.New(pool, n), conn: pgtest.Connect(t, db), ids: n}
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

func (r rig) text(sql string, args ...any) string {
	r.t.Helper()
	var s *string
	if err := r.conn.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	if s == nil {
		return "<null>"
	}
	return *s
}

func absolute(t *testing.T, hundredths int64, d domain.Direction) domain.Threshold {
	t.Helper()
	p, err := money.NewPrice(hundredths)
	if err != nil {
		t.Fatal(err)
	}
	th, err := domain.AbsoluteThreshold(p, d)
	if err != nil {
		t.Fatal(err)
	}
	return th
}

func (r rig) kick(a application.AlertID) job.Envelope {
	payload, _ := json.Marshal(application.EvaluateJob{Region: uint32(forge.Region), Type: uint32(forge.Type)})
	return job.Envelope{JobID: r.ids.New(), JobType: application.EvaluateJobType, SchemaVersion: 1, CreatedAt: int64(t0), ScheduledFor: int64(t0),
		CorrelationID: r.ids.New(), IdempotencyKey: fmt.Sprintf("alert-created:%d", a), Payload: payload}
}

func (r rig) newAlert(owner id.DiscordUser, key string, spec application.Spec, max uint32) application.NewAlert {
	return application.NewAlert{Owner: owner, DemandKey: key, Spec: spec, CooldownMs: 60_000, Max: max, Now: t0, Kick: r.kick}
}

func (r rig) spec(t *testing.T) application.Spec {
	return application.Spec{Market: forge, Scope: market.Region(), Side: market.Sell, Threshold: absolute(t, 150_000, domain.Above), Repeat: true}
}

func (r rig) create(t *testing.T, owner id.DiscordUser, key string) application.AlertID {
	t.Helper()
	aid, ok, err := r.store.Create(context.Background(), r.newAlert(owner, key, r.spec(t), 25))
	if err != nil || !ok {
		t.Fatalf("create %s: ok=%v err=%v", key, ok, err)
	}
	return aid
}

func TestCreateStoresTheAlertAndQueuesOneKickInTheSameTransaction(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k1")
	got, err := r.store.Get(context.Background(), aid)
	if err != nil || got == nil {
		t.Fatalf("get: %v %v", got, err)
	}
	if got.Owner != alice || got.Status != application.Active || got.Version != 0 || got.Spec.Market != forge || got.State.Phase != domain.Unknown {
		t.Fatalf("stored alert = %+v", got)
	}
	if !got.Spec.Threshold.IsAbsolute() || got.Spec.Threshold.Amount().Hundredths() != 150_000 || got.Spec.Threshold.Direction() != domain.Above || !got.Spec.Repeat || got.CooldownMs != 60_000 {
		t.Fatalf("threshold round trip = %+v", got.Spec)
	}
	if n := r.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key = $1 AND event_type = 'EvaluateMarketAlerts' AND queue = 'jobs:alerts:evaluate'`, fmt.Sprintf("alert-created:%d", aid)); n != 1 {
		t.Fatalf("kick jobs = %d, want 1", n)
	}
}

func TestPercentageAlertAtALocationRoundTripsExactly(t *testing.T) {
	r := setup(t)
	pc, err := domain.ParsePercent("12.5")
	if err != nil {
		t.Fatal(err)
	}
	th, err := domain.PercentageThreshold(pc, domain.Below, 30)
	if err != nil {
		t.Fatal(err)
	}
	spec := application.Spec{Market: forge, Scope: market.Location(60003760), Side: market.Buy, Threshold: th}
	aid, ok, err := r.store.Create(context.Background(), r.newAlert(alice, "pct", spec, 25))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got, err := r.store.Get(context.Background(), aid)
	if err != nil || got == nil {
		t.Fatal(got, err)
	}
	days, isWindow := got.Spec.Threshold.WindowDays()
	loc, isLoc := got.Spec.Scope.LocationID()
	if got.Spec.Threshold.IsAbsolute() || !isWindow || days != 30 || got.Spec.Threshold.Percent().String() != "12.5" || got.Spec.Threshold.Direction() != domain.Below ||
		!isLoc || loc != 60003760 || got.Spec.Side != market.Buy || got.Spec.Repeat {
		t.Fatalf("round trip = %+v", got.Spec)
	}
}

func TestOwnerLimitHoldsUnderConcurrentCreates(t *testing.T) {
	r := setup(t)
	var wg sync.WaitGroup
	var created atomic.Int32
	spec := r.spec(t)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, ok, err := r.store.Create(context.Background(), r.newAlert(alice, fmt.Sprintf("c%d", i), spec, 3))
			if err != nil {
				t.Error(err)
			}
			if ok {
				created.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if created.Load() != 3 {
		t.Fatalf("created %d alerts with a limit of 3", created.Load())
	}
	if n := r.count(`SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = 111`); n != 3 {
		t.Fatalf("rows = %d, want 3", n)
	}
	// Another owner is not counted against this one.
	r.create(t, bob, "bob1")
}

func TestPausedAlertsCountTowardsTheLimitButDeletedOnesDoNot(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	a := r.create(t, alice, "a")
	b := r.create(t, alice, "b")
	if _, err := r.store.Change(ctx, application.Change{Owner: alice, ID: a, From: []application.Status{application.Active}, To: application.Paused, Now: t0}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := r.store.Create(ctx, r.newAlert(alice, "c", r.spec(t), 2)); ok {
		t.Fatal("a paused alert must still count")
	}
	if _, err := r.store.Change(ctx, application.Change{Owner: alice, ID: b, From: []application.Status{application.Active, application.Paused}, To: application.Deleted, Now: t0}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := r.store.Create(ctx, r.newAlert(alice, "d", r.spec(t), 2)); err != nil || !ok {
		t.Fatalf("a deleted alert must free its slot: ok=%v err=%v", ok, err)
	}
	held, _ := r.store.CountHeld(ctx, alice)
	active, _ := r.store.CountActive(ctx, alice)
	if held != 2 || active != 1 {
		t.Fatalf("held=%d active=%d, want 2 and 1", held, active)
	}
	list, err := r.store.ByOwner(ctx, alice)
	if err != nil || len(list) != 2 {
		t.Fatalf("by owner = %d %v, want the 2 not deleted", len(list), err)
	}
}

func (r rig) write(t *testing.T, aid application.AlertID, version int64, st domain.State, c *application.Crossing, now clock.Millis) application.WriteResult {
	t.Helper()
	rev := clock.Millis(7)
	res, err := r.store.WriteEvaluation(context.Background(), application.EvaluationWrite{ID: aid, ExpectedVersion: version, State: st, ObservedAt: now,
		BaselineRevision: &rev, Now: now, Crossing: c, Correlation: corr})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func crossing(aid application.AlertID, d application.Disposition, triggered bool) *application.Crossing {
	p, _ := money.NewPrice(160_000)
	b, _ := money.NewPrice(100_000)
	return &application.Crossing{Alert: aid, Owner: alice, Triggered: triggered, Price: p, Baseline: &b, Deviation: "60", ObservedAt: t0 + 1000, Delivery: d, CreatedAt: t0 + 2000}
}

func TestACrossingIsOneTransactionOfStateEventNotificationAndSendJob(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	last := t0 + 1000
	res := r.write(t, aid, 0, domain.State{Phase: domain.Met, LastTrigger: &last}, crossing(aid, application.DeliveryPending, true), t0+2000)
	if !res.Written || !res.Recorded {
		t.Fatalf("write = %+v", res)
	}
	got, _ := r.store.Get(context.Background(), aid)
	if got.Version != 1 || got.State.Phase != domain.Met || got.State.LastTrigger == nil || *got.State.LastTrigger != last || got.LastObservedAt == nil || *got.LastObservedAt != t0+2000 {
		t.Fatalf("state = %+v", got)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_alerts_events WHERE event_key = $1 AND outcome = 'triggered' AND price = 160000 AND baseline = 100000 AND deviation = '60' AND delivery = 'pending'`, fmt.Sprintf("alert:%d:v1", aid)); n != 1 {
		t.Fatalf("events = %d", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'pending' AND attempts = 0`); n != 1 {
		t.Fatalf("notifications = %d", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM outbox WHERE event_type = 'SendNotification' AND queue = 'jobs:notifications' AND idempotency_key LIKE 'market-dm:%:1'`); n != 1 {
		t.Fatalf("send jobs = %d", n)
	}
}

func TestACooldownCrossingIsRecordedWithoutANotification(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	res := r.write(t, aid, 0, domain.State{Phase: domain.Met}, crossing(aid, application.DeliverySuppressedCooldown, false), t0+2000)
	if !res.Written || !res.Recorded {
		t.Fatalf("write = %+v", res)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_alerts_events WHERE outcome = 'cooldown' AND delivery = 'suppressed_cooldown'`); n != 1 {
		t.Fatalf("events = %d", n)
	}
	if r.count(`SELECT COUNT(*) FROM market_alerts_notifications`) != 0 || r.count(`SELECT COUNT(*) FROM outbox WHERE event_type = 'SendNotification'`) != 0 {
		t.Fatal("a suppressed crossing must not queue a notification")
	}
}

func TestAStaleVersionWritesNothing(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	r.write(t, aid, 0, domain.State{Phase: domain.Armed}, nil, t0+1000)
	res := r.write(t, aid, 0, domain.State{Phase: domain.Met}, crossing(aid, application.DeliveryPending, true), t0+2000)
	if res.Written || res.Recorded {
		t.Fatalf("a write on a stale version must change nothing: %+v", res)
	}
	if r.count(`SELECT COUNT(*) FROM market_alerts_events`) != 0 || r.count(`SELECT COUNT(*) FROM market_alerts_notifications`) != 0 {
		t.Fatal("a lost compare-and-set left a crossing behind")
	}
	got, _ := r.store.Get(context.Background(), aid)
	if got.Version != 1 || got.State.Phase != domain.Armed {
		t.Fatalf("state = %+v", got)
	}
}

func TestARepeatedCrossingKeyKeepsTheStateButAddsNoSecondNotification(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	// A crossing with this key already exists, as if an earlier write of it was replayed.
	r.exec(`INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
VALUES ($1, $2, 111, 'triggered', 160000, 1, 'pending', 1)`, fmt.Sprintf("alert:%d:v1", aid), int64(aid))
	res := r.write(t, aid, 0, domain.State{Phase: domain.Met}, crossing(aid, application.DeliveryPending, true), t0+2000)
	if !res.Written || res.Recorded {
		t.Fatalf("write = %+v, want written and not recorded", res)
	}
	if r.count(`SELECT COUNT(*) FROM market_alerts_notifications`) != 0 || r.count(`SELECT COUNT(*) FROM outbox WHERE event_type = 'SendNotification'`) != 0 {
		t.Fatal("a repeated crossing queued a second notification")
	}
}

func TestACompletedStateEndsTheAlert(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	last := t0
	r.write(t, aid, 0, domain.State{Phase: domain.Met, LastTrigger: &last, Completed: true}, crossing(aid, application.DeliveryPending, true), t0+2000)
	got, _ := r.store.Get(context.Background(), aid)
	if got.Status != application.Completed {
		t.Fatalf("status = %v", got.Status)
	}
	if on, _ := r.store.ActiveOnMarket(context.Background(), forge); len(on) != 0 {
		t.Fatal("a completed alert is still listed as active on its market")
	}
}

func TestActiveListsSkipPausedAlerts(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	a := r.create(t, alice, "a")
	r.create(t, bob, "b")
	if _, err := r.store.Change(ctx, application.Change{Owner: alice, ID: a, From: []application.Status{application.Active}, To: application.Paused, Now: t0}); err != nil {
		t.Fatal(err)
	}
	on, _ := r.store.ActiveOnMarket(ctx, forge)
	all, _ := r.store.AllActive(ctx)
	if len(on) != 1 || on[0].Owner != bob || len(all) != 1 {
		t.Fatalf("active on market = %d, all = %d", len(on), len(all))
	}
}

func TestPauseCancelsAPendingNotificationAndResumeStartsFresh(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	aid := r.create(t, alice, "k")
	last := t0
	r.write(t, aid, 0, domain.State{Phase: domain.Met, LastTrigger: &last}, crossing(aid, application.DeliveryPending, true), t0+2000)
	res, err := r.store.Change(ctx, application.Change{Owner: alice, ID: aid, From: []application.Status{application.Active}, To: application.Paused, Now: t0 + 3000})
	if err != nil || !res.Found || !res.Applied || res.Before != application.Active {
		t.Fatalf("pause = %+v %v", res, err)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE state = 'cancelled' AND pause_enabled = 0`); n != 1 {
		t.Fatalf("a pending notification must be cancelled when its alert is paused, got %d", n)
	}
	var seen []int64
	res, err = r.store.Change(ctx, application.Change{Owner: alice, ID: aid, From: []application.Status{application.Paused}, To: application.Active, Now: t0 + 4000,
		Kick: func(m market.Market, version int64) job.Envelope {
			seen = append(seen, version)
			payload, _ := json.Marshal(application.EvaluateJob{Region: uint32(m.Region), Type: uint32(m.Type)})
			return job.Envelope{JobID: r.ids.New(), JobType: application.EvaluateJobType, SchemaVersion: 1, CreatedAt: int64(t0), ScheduledFor: int64(t0),
				CorrelationID: r.ids.New(), IdempotencyKey: fmt.Sprintf("alert-resumed:%d:%d", aid, version), Payload: payload}
		}})
	if err != nil || !res.Applied || len(seen) != 1 {
		t.Fatalf("resume = %+v %v kicks=%v", res, err, seen)
	}
	got, _ := r.store.Get(ctx, aid)
	if got.Status != application.Active || got.State.Phase != domain.Unknown || got.Version != 3 || seen[0] != 3 {
		t.Fatalf("resumed alert = %+v kick version %v", got, seen)
	}
	if n := r.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key = $1`, fmt.Sprintf("alert-resumed:%d:3", aid)); n != 1 {
		t.Fatalf("resume kick = %d", n)
	}
}

func TestChangeReportsMissingWrongStateAndForeignAlertsWithoutWriting(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	aid := r.create(t, alice, "k")
	if res, err := r.store.Change(ctx, application.Change{Owner: bob, ID: aid, From: []application.Status{application.Active}, To: application.Deleted, Now: t0}); err != nil || res.Found {
		t.Fatalf("another user's alert must look missing: %+v %v", res, err)
	}
	if res, err := r.store.Change(ctx, application.Change{Owner: alice, ID: 9999, From: []application.Status{application.Active}, To: application.Deleted, Now: t0}); err != nil || res.Found {
		t.Fatalf("missing alert: %+v %v", res, err)
	}
	res, err := r.store.Change(ctx, application.Change{Owner: alice, ID: aid, From: []application.Status{application.Paused}, To: application.Active, Now: t0})
	if err != nil || !res.Found || res.Applied || res.Before != application.Active {
		t.Fatalf("wrong state: %+v %v", res, err)
	}
	if got, _ := r.store.Get(ctx, aid); got.Version != 0 {
		t.Fatalf("a refused change moved the version to %d", got.Version)
	}
}

func TestRecordUnusableMarksCoverageWithoutTouchingTheVersionAndNeverGoesBack(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	if err := r.store.RecordUnusable(context.Background(), aid, t0+500); err != nil {
		t.Fatal(err)
	}
	if err := r.store.RecordUnusable(context.Background(), aid, t0+100); err != nil {
		t.Fatal(err)
	}
	if got := r.text(`SELECT covered_observed_at::text || '/' || covered_inputs_valid::text || '/' || version::text FROM market_alerts_alerts WHERE alert_id = $1`, int64(aid)); got != fmt.Sprintf("%d/0/0", t0+500) {
		t.Fatalf("coverage = %s", got)
	}
}

// ---- notifications

// pendingNotification writes a crossing for a new alert of owner and returns the event id.
func (r rig) pendingNotification(t *testing.T, owner id.DiscordUser) (application.AlertID, int64) {
	t.Helper()
	aid := r.create(t, owner, fmt.Sprintf("n%d", r.ids.n.Load()))
	last := t0
	c := crossing(aid, application.DeliveryPending, true)
	c.Owner = owner
	r.write(t, aid, 0, domain.State{Phase: domain.Met, LastTrigger: &last}, c, t0+2000)
	var ev int64
	if err := r.conn.QueryRow(context.Background(), `SELECT event_id FROM market_alerts_events WHERE alert_id = $1`, int64(aid)).Scan(&ev); err != nil {
		t.Fatal(err)
	}
	return aid, ev
}

func TestLoadReturnsTheDueAttemptWithItsAlertAndNothingElse(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	aid, ev := r.pendingNotification(t, alice)
	if p, err := r.store.Load(ctx, ev, 2, t0+5000, t0); err != nil || p != nil {
		t.Fatalf("attempt 2 is not due yet: %+v %v", p, err)
	}
	p, err := r.store.Load(ctx, ev, 1, t0+5000, t0)
	if err != nil || p == nil {
		t.Fatalf("load: %v %v", p, err)
	}
	if p.Alert.ID != aid || p.Crossing.Price.Hundredths() != 160_000 || p.Crossing.Baseline == nil || p.Crossing.Baseline.Hundredths() != 100_000 ||
		p.Crossing.Deviation != "60" || p.Crossing.Owner != alice || p.State != "pending" {
		t.Fatalf("pending = %+v", p)
	}
}

func TestClaimAdmitsOneWorkerAndCountsTheSend(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_, ev := r.pendingNotification(t, alice)
	ok, err := r.store.Claim(ctx, ev, 1, t0+5000, "sending")
	if err != nil || !ok {
		t.Fatalf("first claim: %v %v", ok, err)
	}
	if again, _ := r.store.Claim(ctx, ev, 1, t0+5001, "sending"); again {
		t.Fatal("a second worker claimed a row that is already sending")
	}
	if got := r.text(`SELECT state || '/' || attempts::text FROM market_alerts_notifications WHERE event_id = $1`, ev); got != "sending/1" {
		t.Fatalf("row = %s", got)
	}
}

func TestClaimToBlockingDoesNotCountASend(t *testing.T) {
	r := setup(t)
	_, ev := r.pendingNotification(t, alice)
	if ok, err := r.store.Claim(context.Background(), ev, 1, t0+5000, "blocking"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if got := r.text(`SELECT state || '/' || attempts::text FROM market_alerts_notifications WHERE event_id = $1`, ev); got != "blocking/0" {
		t.Fatalf("row = %s", got)
	}
}

func TestFinishWithARetryQueuesTheNextAttemptOnceAtItsDueTime(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_, ev := r.pendingNotification(t, alice)
	r.store.Claim(ctx, ev, 1, t0+5000, "sending")
	due := t0 + 7000
	outcome, found, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 1, State: "pending", Code: "rate_limited", StartedAt: t0 + 5000, Now: t0 + 5500, Due: &due, Correlation: corr})
	if err != nil || !found || outcome != "pending" {
		t.Fatalf("finish = %q %v %v", outcome, found, err)
	}
	if got := r.text(`SELECT state || '/' || last_error || '/' || next_attempt_at::text FROM market_alerts_notifications WHERE event_id = $1`, ev); got != fmt.Sprintf("pending/rate_limited/%d", due) {
		t.Fatalf("row = %s", got)
	}
	if n := r.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key = $1 AND available_at = $2`, fmt.Sprintf("market-dm:%d:2", ev), int64(due)); n != 1 {
		t.Fatalf("attempt 2 jobs = %d", n)
	}
	// Not due before the delay.
	if p, _ := r.store.Load(ctx, ev, 2, t0+6000, t0); p != nil {
		t.Fatal("attempt 2 loaded before its due time")
	}
	if p, _ := r.store.Load(ctx, ev, 2, due, t0); p == nil {
		t.Fatal("attempt 2 not loaded when due")
	}
}

func TestFinishAfterTheAlertWasPausedCancelsInsteadOfRetrying(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	aid, ev := r.pendingNotification(t, alice)
	r.store.Claim(ctx, ev, 1, t0+5000, "sending")
	if _, err := r.store.Change(ctx, application.Change{Owner: alice, ID: aid, From: []application.Status{application.Active}, To: application.Paused, Now: t0 + 5200}); err != nil {
		t.Fatal(err)
	}
	due := t0 + 7000
	outcome, found, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 1, State: "pending", Code: "temporary", StartedAt: t0 + 5000, Now: t0 + 5500, Due: &due, Correlation: corr})
	if err != nil || !found || outcome != "cancelled" {
		t.Fatalf("finish = %q %v %v", outcome, found, err)
	}
	if r.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key = $1`, fmt.Sprintf("market-dm:%d:2", ev)) != 0 {
		t.Fatal("a cancelled notification queued another attempt")
	}
}

func TestFinishSentRecordsTheResultAndQueuesNothing(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_, ev := r.pendingNotification(t, alice)
	r.store.Claim(ctx, ev, 1, t0+5000, "sending")
	outcome, found, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 1, State: "sent", StartedAt: t0 + 5000, Now: t0 + 5500, Correlation: corr})
	if err != nil || !found || outcome != "sent" {
		t.Fatalf("finish = %q %v %v", outcome, found, err)
	}
	if n := r.count(`SELECT COUNT(*) FROM outbox WHERE event_type = 'SendNotification' AND idempotency_key LIKE '%:2'`); n != 0 {
		t.Fatalf("a sent notification queued %d more attempts", n)
	}
	if _, _, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 1, State: "failed", Code: "x", StartedAt: t0, Now: t0, Correlation: corr}); err == nil {
		t.Fatal("a second result for a finished row was accepted without a trace")
	}
	if got := r.text(`SELECT state FROM market_alerts_notifications WHERE event_id = $1`, ev); got != "sent" {
		t.Fatalf("a finished row was overwritten: %s", got)
	}
}

func TestFinishAfterTheOwnerWasErasedIsASilentNoOpButAMismatchIsAnError(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_, ev := r.pendingNotification(t, alice)
	r.store.Claim(ctx, ev, 1, t0+5000, "sending")
	// A result for another attempt than the one in flight must not be lost silently.
	_, _, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 2, State: "sent", StartedAt: t0, Now: t0, Correlation: corr})
	if err == nil || fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("mismatch error = %v", err)
	}
	if _, err := r.store.MarkOwnerDeleted(ctx, alice, t0+6000); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.DeleteOwner(ctx, alice); err != nil {
		t.Fatal(err)
	}
	_, found, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 1, State: "sent", StartedAt: t0, Now: t0, Correlation: corr})
	if err != nil || found {
		t.Fatalf("finish after erasure = found %v, %v", found, err)
	}
}

func TestARowLeftSendingByADeadProcessIsSettledAsUnconfirmedAndNeverSentAgain(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_, ev := r.pendingNotification(t, alice)
	r.store.Claim(ctx, ev, 1, t0+5000, "sending")
	// Within the worker timeout the row still belongs to its worker.
	if p, err := r.store.Load(ctx, ev, 1, t0+6000, t0+4000); err != nil || p != nil {
		t.Fatalf("load: %v %v", p, err)
	}
	if got := r.text(`SELECT state FROM market_alerts_notifications WHERE event_id = $1`, ev); got != "sending" {
		t.Fatalf("a fresh sending row was settled: %s", got)
	}
	// A redelivered job after the timeout finds the row stale.
	if p, err := r.store.Load(ctx, ev, 1, t0+60_000, t0+6000); err != nil || p != nil {
		t.Fatalf("load: %v %v", p, err)
	}
	if got := r.text(`SELECT state || '/' || last_error FROM market_alerts_notifications WHERE event_id = $1`, ev); got != "failed/unconfirmed" {
		t.Fatalf("row = %s", got)
	}
	if p, _ := r.store.Load(ctx, ev, 1, t0+90_000, t0+8000); p != nil {
		t.Fatal("an unconfirmed message became sendable again")
	}
}

func TestBlockingIsLoadableAndFinishBlockSettlesIt(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_, ev := r.pendingNotification(t, alice)
	r.store.Claim(ctx, ev, 1, t0+5000, "sending")
	if _, _, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 1, State: "blocking", Code: "50007", StartedAt: t0 + 5000, Now: t0 + 5500, Correlation: corr}); err != nil {
		t.Fatal(err)
	}
	p, err := r.store.Load(ctx, ev, 1, t0+9000, t0)
	if err != nil || p == nil || p.State != "blocking" || p.LastError != "50007" {
		t.Fatalf("blocking load = %+v %v", p, err)
	}
	if err := r.store.FinishBlock(ctx, ev); err != nil {
		t.Fatal(err)
	}
	if got := r.text(`SELECT state FROM market_alerts_notifications WHERE event_id = $1`, ev); got != "failed" {
		t.Fatalf("state = %s", got)
	}
	if p, _ := r.store.Load(ctx, ev, 1, t0+9000, t0); p != nil {
		t.Fatal("a settled block loaded again")
	}
}

// ---- erasure

func TestEraseMarksEveryAlertDeletedReturnsItsKeysAndThenRemovesAllOfTheOwnersRows(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	first, _ := r.pendingNotification(t, alice)
	r.create(t, alice, "second")
	bobAlert, bobEv := r.pendingNotification(t, bob)

	keys, err := r.store.MarkOwnerDeleted(ctx, alice, t0+9000)
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys = %v %v", keys, err)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = 111 AND status = 'deleted' AND version >= 1`); n != 2 {
		t.Fatalf("marked = %d", n)
	}
	// An evaluation that read the alert before is refused its write.
	if res := r.write(t, first, 1, domain.State{Phase: domain.Met}, nil, t0+9500); res.Written {
		t.Fatal("an evaluation in flight wrote after the alert was erased")
	}
	removed, err := r.store.DeleteOwner(ctx, alice)
	if err != nil || removed != 2+1+1 {
		t.Fatalf("removed = %d %v, want 2 alerts + 1 event + 1 notification", removed, err)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = 111`); n != 0 {
		t.Fatalf("alerts left = %d", n)
	}
	if got, _ := r.store.Get(ctx, bobAlert); got == nil || got.Status != application.Active && got.Status != application.Completed {
		t.Fatal("another user's alert was touched")
	}
	if p, _ := r.store.Load(ctx, bobEv, 1, t0+9000, t0); p == nil {
		t.Fatal("another user's notification disappeared")
	}
	// A second run finds nothing.
	if keys, err := r.store.MarkOwnerDeleted(ctx, alice, t0+9100); err != nil || len(keys) != 0 {
		t.Fatalf("second mark = %v %v", keys, err)
	}
	if n, err := r.store.DeleteOwner(ctx, alice); err != nil || n != 0 {
		t.Fatalf("second delete = %d %v", n, err)
	}
}

func TestDatabaseFailuresAreTransientForTheJobSystem(t *testing.T) {
	r := setup(t)
	r.exec(`ALTER TABLE market_alerts_alerts RENAME TO market_alerts_alerts_gone`)
	_, err := r.store.Get(context.Background(), 1)
	if err == nil || fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("category = %v err = %v", fault.CategoryOf(err), err)
	}
}

// ---- what the notification buttons and the list read

func (r rig) sendNotification(t *testing.T, ev int64) {
	t.Helper()
	ctx := context.Background()
	if ok, err := r.store.Claim(ctx, ev, 1, t0+5000, "sending"); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, _, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 1, State: "sent", StartedAt: t0 + 5000, Now: t0 + 5500, Correlation: corr}); err != nil {
		t.Fatal(err)
	}
}

func TestLastTriggerIsTheNewestTriggeredEventWithItsDeliveryState(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	aid, ev := r.pendingNotification(t, alice)
	got, err := r.store.LastTrigger(ctx, aid)
	if err != nil || got == nil || got.Delivery != "pending" {
		t.Fatalf("queued = %+v %v", got, err)
	}
	r.sendNotification(t, ev)
	if got, err = r.store.LastTrigger(ctx, aid); err != nil || got == nil || got.Delivery != "sent" {
		t.Fatalf("sent = %+v %v", got, err)
	}
	// A crossing inside the cooldown is not a trigger, and an alert that never fired has none.
	other := r.create(t, alice, "quiet")
	r.write(t, other, 0, domain.State{Phase: domain.Met}, crossing(other, application.DeliverySuppressedCooldown, false), t0+2000)
	if got, err = r.store.LastTrigger(ctx, other); err != nil || got != nil {
		t.Fatalf("cooldown only = %+v %v", got, err)
	}
	// A triggered event with no notification row reports its own disposition.
	third := r.create(t, alice, "noconsent")
	r.write(t, third, 0, domain.State{Phase: domain.Met}, crossing(third, application.DeliverySuppressedConsent, true), t0+2000)
	if got, err = r.store.LastTrigger(ctx, third); err != nil || got == nil || got.Delivery != "suppressed_no_consent" {
		t.Fatalf("no consent = %+v %v", got, err)
	}
}

func TestSentAlertFindsOnlyASentNotificationOfTheCallersLiveAlert(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	aid, ev := r.pendingNotification(t, alice)
	if _, ok, err := r.store.SentAlert(ctx, alice, ev); err != nil || ok {
		t.Fatalf("a notification that was not sent yet: ok=%v err=%v", ok, err)
	}
	r.sendNotification(t, ev)
	if got, ok, err := r.store.SentAlert(ctx, alice, ev); err != nil || !ok || got != aid {
		t.Fatalf("sent = %d %v %v", got, ok, err)
	}
	if _, ok, err := r.store.SentAlert(ctx, bob, ev); err != nil || ok {
		t.Fatalf("another user's event must read as missing: ok=%v err=%v", ok, err)
	}
	if _, ok, err := r.store.SentAlert(ctx, alice, ev+1000); err != nil || ok {
		t.Fatalf("an unknown event: ok=%v err=%v", ok, err)
	}
	r.exec(`UPDATE market_alerts_alerts SET status = 'deleted' WHERE alert_id = $1`, int64(aid))
	if _, ok, err := r.store.SentAlert(ctx, alice, ev); err != nil || ok {
		t.Fatalf("a deleted alert: ok=%v err=%v", ok, err)
	}
}

func TestPauseIsAllowedOnlyForTheNewestSentTriggerThatStillOffersIt(t *testing.T) {
	r := setup(t)
	status := func(aid application.AlertID) string {
		return r.text(`SELECT status FROM market_alerts_alerts WHERE alert_id = $1`, int64(aid))
	}
	refused := func(name string, aid application.AlertID, ev int64) {
		t.Helper()
		if res, err := r.pauseChange(aid, ev); err != nil || res.Applied || !res.Superseded {
			t.Fatalf("%s: %+v %v, want superseded", name, res, err)
		}
		if s := status(aid); s != "active" {
			t.Fatalf("%s: a refused pause left the alert %s", name, s)
		}
	}
	aid, ev := r.pendingNotification(t, alice)
	refused("not sent yet", aid, ev)
	r.sendNotification(t, ev)
	other := r.create(t, alice, "other")
	refused("another alert's event", other, ev)
	// A newer triggered event supersedes this one.
	r.exec(`INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
VALUES ('newer', $1, $2, 'triggered', 1, 1, 'pending', 1)`, int64(aid), int64(alice.Get()))
	refused("superseded", aid, ev)
	r.exec(`UPDATE market_alerts_events SET outcome = 'cooldown' WHERE event_key = 'newer'`)
	r.exec(`UPDATE market_alerts_notifications SET pause_enabled = 0 WHERE event_id = $1`, ev)
	refused("pause switched off", aid, ev)
	r.exec(`UPDATE market_alerts_notifications SET pause_enabled = 1 WHERE event_id = $1`, ev)
	if res, err := r.pauseChange(aid, ev); err != nil || !res.Applied || res.Superseded || status(aid) != "paused" {
		t.Fatalf("a valid button = %+v %v, status %s", res, err, status(aid))
	}
}

// pauseChange is the pause button's change: the newest-trigger check runs in the same transaction.
func (r rig) pauseChange(aid application.AlertID, ev int64) (application.ChangeResult, error) {
	return r.store.Change(context.Background(), application.Change{Owner: alice, ID: aid, From: []application.Status{application.Active},
		To: application.Paused, Now: t0 + 9000, PauseEvent: ev})
}

// waitForLockWaiter blocks until a backend is waiting on a row lock of the alerts table.
func (r rig) waitForLockWaiter(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if r.count(`SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%market_alerts_alerts%'`) > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the pause never waited for the alert's row")
}

func TestAPauseRacingANewerCrossingIsRefusedInsideItsOwnTransaction(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	aid, ev := r.pendingNotification(t, alice)
	r.sendNotification(t, ev)
	// An evaluation holds the alert's row and has written a newer sent crossing it has not committed.
	other, err := pgx.Connect(ctx, r.conn.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close(context.Background()) })
	tx, err := other.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM market_alerts_alerts WHERE alert_id = $1 FOR UPDATE`, int64(aid)); err != nil {
		t.Fatal(err)
	}
	var newer int64
	if err := tx.QueryRow(ctx, `INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
VALUES ('newer', $1, $2, 'triggered', 1, 1, 'pending', 1) RETURNING event_id`, int64(aid), int64(alice.Get())).Scan(&newer); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO market_alerts_notifications (event_id, state, pause_enabled, updated_at) VALUES ($1, 'sent', 1, 1)`, newer); err != nil {
		t.Fatal(err)
	}

	type outcome struct {
		res application.ChangeResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := r.pauseChange(aid, ev)
		done <- outcome{res, err}
	}()
	r.waitForLockWaiter(t)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-done
	if got.err != nil || !got.res.Found || !got.res.Superseded || got.res.Applied {
		t.Fatalf("a pause on a superseded notification = %+v %v, want found, superseded and not applied", got.res, got.err)
	}
	if s := r.text(`SELECT status FROM market_alerts_alerts WHERE alert_id = $1`, int64(aid)); s != "active" {
		t.Fatalf("the refused pause changed the alert to %s", s)
	}
	if n := r.count(`SELECT COUNT(*) FROM market_alerts_notifications WHERE pause_enabled = 0`); n != 0 {
		t.Fatalf("the refused pause switched %d notification buttons off", n)
	}

	// The button of the newest notification still works.
	if res, err := r.pauseChange(aid, newer); err != nil || !res.Applied || res.Superseded {
		t.Fatalf("the newest notification's pause = %+v %v", res, err)
	}
	if s := r.text(`SELECT status FROM market_alerts_alerts WHERE alert_id = $1`, int64(aid)); s != "paused" {
		t.Fatalf("status = %s", s)
	}
}
