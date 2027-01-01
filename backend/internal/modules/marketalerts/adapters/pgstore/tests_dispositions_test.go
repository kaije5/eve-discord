package pgstore_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/kernel/job"
	"github.com/kaije5/eve-discord/backend/internal/kernel/market"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/marketalerts/domain"
)

// A crossing is written with its state in one transaction. When the event row is refused, the state
// must not move, and the same evaluation must record the crossing once the fault is gone.
func TestAFailedEventWriteRollsBackTheStateAndTheRetryRecordsIt(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	r.exec(`CREATE FUNCTION refuse_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	r.exec(`CREATE TRIGGER refuse_event BEFORE INSERT ON market_alerts_events FOR EACH ROW EXECUTE FUNCTION refuse_event()`)
	last := t0 + 1000
	met := domain.State{Phase: domain.Met, LastTrigger: &last}
	rev := clock.Millis(7)
	w := application.EvaluationWrite{ID: aid, ExpectedVersion: 0, State: met, ObservedAt: t0 + 2000, BaselineRevision: &rev, Now: t0 + 2000,
		Crossing: crossing(aid, application.DeliveryPending, true), Correlation: corr}
	if _, err := r.store.WriteEvaluation(context.Background(), w); err == nil {
		t.Fatal("a refused event insert must fail the write")
	}
	got, _ := r.store.Get(context.Background(), aid)
	if got.Version != 0 || got.State.Phase != domain.Unknown {
		t.Fatalf("the state write survived its event: version %d phase %v", got.Version, got.State.Phase)
	}
	if r.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key LIKE 'market-dm:%'`) != 0 {
		t.Fatal("a send job was queued for a crossing that was rolled back")
	}
	r.exec(`DROP TRIGGER refuse_event ON market_alerts_events`)
	res, err := r.store.WriteEvaluation(context.Background(), w)
	if err != nil || !res.Written || !res.Recorded {
		t.Fatalf("retry = %+v %v", res, err)
	}
}

// A create that fails in the database leaves neither an alert nor a kick job behind.
func TestAFailedAlertInsertQueuesNothing(t *testing.T) {
	r := setup(t)
	r.exec(`CREATE FUNCTION refuse_alert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	r.exec(`CREATE TRIGGER refuse_alert BEFORE INSERT ON market_alerts_alerts FOR EACH ROW EXECUTE FUNCTION refuse_alert()`)
	if _, ok, err := r.store.Create(context.Background(), r.newAlert(alice, "k", r.spec(t), 25)); err == nil || ok {
		t.Fatalf("create = %v %v, want a failure", ok, err)
	}
	if r.count(`SELECT COUNT(*) FROM outbox`) != 0 || r.count(`SELECT COUNT(*) FROM market_alerts_alerts`) != 0 {
		t.Fatal("a failed create left rows behind")
	}
}

// Many evaluators that read the same version race to write it. One wins; the crossing, the
// notification and the send job exist once.
func TestConcurrentEvaluationsOfOneAlertRecordOneCrossing(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	last := t0 + 1000
	var wg sync.WaitGroup
	var written atomic.Int32
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rev := clock.Millis(7)
			res, err := r.store.WriteEvaluation(context.Background(), application.EvaluationWrite{ID: aid, ExpectedVersion: 0,
				State: domain.State{Phase: domain.Met, LastTrigger: &last}, ObservedAt: t0 + 2000, BaselineRevision: &rev, Now: t0 + 2000,
				Crossing: crossing(aid, application.DeliveryPending, true), Correlation: corr})
			if err == nil && res.Written {
				written.Add(1)
			}
		}()
	}
	wg.Wait()
	if written.Load() != 1 {
		t.Fatalf("%d evaluations wrote the same version, want 1", written.Load())
	}
	if r.count(`SELECT COUNT(*) FROM market_alerts_events`) != 1 || r.count(`SELECT COUNT(*) FROM market_alerts_notifications`) != 1 ||
		r.count(`SELECT COUNT(*) FROM outbox WHERE idempotency_key LIKE 'market-dm:%'`) != 1 {
		t.Fatal("a crossing was recorded more than once")
	}
}

// Pause and resume race on one alert. Each call is either applied or reports what it found, and
// every applied change moves the version by one, so the final status follows the last one.
func TestConcurrentPauseAndResumeConvergeToAConsistentStatus(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	aid := r.create(t, alice, "k")
	kick := func(market.Market, int64) job.Envelope { return r.kick(aid) }
	for round := range 10 {
		before, _ := r.store.Get(ctx, aid)
		var wg sync.WaitGroup
		var applied atomic.Int32
		for _, c := range []application.Change{
			{Owner: alice, ID: aid, From: []application.Status{application.Active}, To: application.Paused, Now: t0},
			{Owner: alice, ID: aid, From: []application.Status{application.Paused}, To: application.Active, Now: t0, Kick: kick},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := r.store.Change(ctx, c)
				if err != nil || !res.Found {
					t.Errorf("round %d: change = %+v %v", round, res, err)
					return
				}
				if res.Applied {
					applied.Add(1)
				}
			}()
		}
		wg.Wait()
		after, _ := r.store.Get(ctx, aid)
		if after.Status != application.Active && after.Status != application.Paused {
			t.Fatalf("round %d: status %v", round, after.Status)
		}
		if after.Version-before.Version != int64(applied.Load()) {
			t.Fatalf("round %d: version moved %d for %d applied changes", round, after.Version-before.Version, applied.Load())
		}
		if before.Status == application.Active && applied.Load() == 2 && after.Status != application.Active {
			t.Fatalf("round %d: a pause then a resume ended %v", round, after.Status)
		}
		if after.Status == application.Paused {
			if _, err := r.store.Change(ctx, application.Change{Owner: alice, ID: aid, From: []application.Status{application.Paused}, To: application.Active, Now: t0, Kick: kick}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A queued retry is created at the time of the attempt that asked for it, keeps the run's
// correlation, is scheduled for its due time and carries the next attempt number.
func TestARetryJobKeepsTheCorrelationAndItsDueTime(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	_, ev := r.pendingNotification(t, alice)
	r.store.Claim(ctx, ev, 1, t0+5000, "sending")
	due := t0 + 7000
	if _, _, err := r.store.Finish(ctx, application.Finish{EventID: ev, Attempt: 1, State: "pending", Code: "temporary", StartedAt: t0 + 5000, Now: t0 + 5500, Due: &due, Correlation: corr}); err != nil {
		t.Fatal(err)
	}
	key := fmt.Sprintf("market-dm:%d:2", ev)
	if got := r.text(`SELECT created_at::text || '/' || available_at::text FROM outbox WHERE idempotency_key = $1`, key); got != fmt.Sprintf("%d/%d", t0+5500, due) {
		t.Fatalf("created/available = %s", got)
	}
	if got := r.text(`SELECT (envelope::jsonb->>'correlation_id') || '/' || (envelope::jsonb->>'scheduled_for') FROM outbox WHERE idempotency_key = $1`, key); got != fmt.Sprintf("%s/%d", corr, due) {
		t.Fatalf("correlation/scheduled = %s", got)
	}
	if got := r.text(`SELECT envelope::jsonb->'payload'->>'attempt' FROM outbox WHERE idempotency_key = $1`, key); got != "2" {
		t.Fatalf("attempt = %s", got)
	}
}

// A crossing whose owner differs from its alert's owner is never delivered to either.
func TestAnEventOfAnotherOwnerThanItsAlertIsNeverLoaded(t *testing.T) {
	r := setup(t)
	_, ev := r.pendingNotification(t, alice)
	r.exec(`UPDATE market_alerts_events SET owner_id = 222`)
	p, err := r.store.Load(context.Background(), ev, 1, t0+5000, t0)
	if p != nil || err == nil {
		t.Fatalf("load = %+v %v, want a refusal", p, err)
	}
}

// Erasing a user twice is a no-op the second time.
func TestErasingAUserTwiceRemovesNothingTheSecondTime(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.pendingNotification(t, alice)
	if _, err := r.store.MarkOwnerDeleted(ctx, alice, t0+9000); err != nil {
		t.Fatal(err)
	}
	if n, err := r.store.DeleteOwner(ctx, alice); err != nil || n == 0 {
		t.Fatalf("first erase = %d %v", n, err)
	}
	keys, err := r.store.MarkOwnerDeleted(ctx, alice, t0+9500)
	if err != nil || len(keys) != 0 {
		t.Fatalf("second mark = %v %v", keys, err)
	}
	if n, err := r.store.DeleteOwner(ctx, alice); err != nil || n != 0 {
		t.Fatalf("second erase = %d %v", n, err)
	}
}

// Loading a crossing reads the notification and then its alert. An erase that lands between the two
// reads leaves a crossing without an alert; the job ends quietly and nothing is sent. The test
// removes only the alert, as the reader would see it mid-erase.
func TestAnAlertErasedBetweenTheTwoReadsOfLoadEndsTheJob(t *testing.T) {
	r := setup(t)
	_, ev := r.pendingNotification(t, alice)
	r.exec(`ALTER TABLE market_alerts_events DROP CONSTRAINT market_alerts_events_alert_id_fkey`)
	r.exec(`DELETE FROM market_alerts_alerts`)
	p, err := r.store.Load(context.Background(), ev, 1, t0+5000, t0)
	if p != nil || err != nil {
		t.Fatalf("load = %+v %v, want nothing and no error", p, err)
	}
}

// The send job is queued in the same transaction as the crossing. When the queue refuses it, the
// crossing, the notification and the state change all roll back, and the alert stays active.
func TestACrossingWhoseSendJobCannotBeQueuedIsNotRecorded(t *testing.T) {
	r := setup(t)
	aid := r.create(t, alice, "k")
	r.exec(`CREATE FUNCTION reject_dm() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	r.exec(`CREATE TRIGGER reject_dm BEFORE INSERT ON outbox FOR EACH ROW WHEN (NEW.queue = 'jobs:notifications') EXECUTE FUNCTION reject_dm()`)
	last := t0 + 1000
	rev := clock.Millis(7)
	_, err := r.store.WriteEvaluation(context.Background(), application.EvaluationWrite{ID: aid, State: domain.State{Phase: domain.Met, LastTrigger: &last},
		ObservedAt: t0 + 2000, BaselineRevision: &rev, Now: t0 + 2000, Crossing: crossing(aid, application.DeliveryPending, true), Correlation: corr})
	if err == nil {
		t.Fatal("a refused send job must fail the write")
	}
	if r.count(`SELECT COUNT(*) FROM market_alerts_events`) != 0 || r.count(`SELECT COUNT(*) FROM market_alerts_notifications`) != 0 {
		t.Fatal("a crossing without its send job was recorded")
	}
	if got, _ := r.store.Get(context.Background(), aid); got.Version != 0 || got.Status != application.Active {
		t.Fatalf("alert = %+v", got)
	}
}

// An evaluation of one market reads only the alerts of that market.
func TestTheActiveAlertsOfOtherMarketsAreNotReadForAMarket(t *testing.T) {
	r := setup(t)
	r.create(t, alice, "a")
	other := market.Market{Region: forge.Region, Type: 35}
	if got, err := r.store.ActiveOnMarket(context.Background(), other); err != nil || len(got) != 0 {
		t.Fatalf("alerts on another market = %d %v", len(got), err)
	}
	if got, _ := r.store.ActiveOnMarket(context.Background(), forge); len(got) != 1 {
		t.Fatalf("alerts on the market = %d", len(got))
	}
}
