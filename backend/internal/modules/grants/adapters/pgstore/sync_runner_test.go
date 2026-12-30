package pgstore_test

// The runner policy of grants.sync (G06.7A, ported from modules/grants/src/runner.rs): what a sync
// records, when it is skipped, how each failure is classified, and that a result for a grant that
// changed meanwhile is never written. They run the real service against the real store.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kaije5/eve-discord/backend/internal/kernel/fault"
	"github.com/kaije5/eve-discord/backend/internal/kernel/id"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/application"
	"github.com/kaije5/eve-discord/backend/internal/modules/grants/domain"
)

type stateRow struct {
	LastComplete *int64
	LastAttempt  int64
	NextEligible *int64
	State        string
	Failures     int64
}

func (r *rig) syncRow(g id.Grant, source string) *stateRow {
	r.t.Helper()
	var s stateRow
	err := r.raw.QueryRow(context.Background(), `SELECT last_complete_at, last_attempt_at, next_eligible_at, error_state, failures
FROM grants_sync_state WHERE grant_id = $1 AND source = $2`, g.String(), source).Scan(&s.LastComplete, &s.LastAttempt, &s.NextEligible, &s.State, &s.Failures)
	if err != nil {
		if err.Error() == "no rows in result set" {
			return nil
		}
		r.t.Fatal(err)
	}
	return &s
}

func (r *rig) status(g id.Grant) string {
	r.t.Helper()
	var s string
	if err := r.raw.QueryRow(context.Background(), `SELECT status FROM grants_grants WHERE grant_id = $1`, g.String()).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

// consented is a rig with one active inventory grant.
func consented(t *testing.T) (*rig, id.Workspace, id.Grant) {
	t.Helper()
	r := newScheduledRig(t)
	ws := newWorkspace(t)
	r.link(ws, 100, "owner-1")
	if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
		t.Fatal(err)
	}
	gs, err := r.svc.List(context.Background(), as(ws))
	if err != nil || len(gs) != 1 {
		t.Fatalf("%v %v", gs, err)
	}
	return r, ws, gs[0].ID
}

func ms(v *int64) int64 {
	if v == nil {
		return -1
	}
	return *v
}

func TestASuccessfulSyncRecordsItsOutcomeAndASourceWithoutACacheWaitsHalfItsInterval(t *testing.T) {
	r, ws, g := consented(t)
	if err := r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	row := r.syncRow(g, "inventory-sync")
	if row == nil || row.State != "ok" || row.Failures != 0 || ms(row.LastComplete) != int64(t0) || row.LastAttempt != int64(t0) {
		t.Fatalf("%+v", row)
	}
	if want := int64(t0) + (30 * time.Minute).Milliseconds(); ms(row.NextEligible) != want {
		t.Fatalf("next eligible %d, want half the interval after the run: %d", ms(row.NextEligible), want)
	}
}

func TestASourcesCacheExpiryLongerThanTheHalfIntervalWinsAndAboveTheIntervalMovesTheSchedule(t *testing.T) {
	r, ws, g := consented(t)
	r.src.report = application.SyncReport{NextEligibleIn: 2 * time.Hour}
	if err := r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	row := r.syncRow(g, "inventory-sync")
	want := int64(t0) + (2 * time.Hour).Milliseconds()
	if ms(row.NextEligible) != want {
		t.Fatalf("next eligible %d, want %d", ms(row.NextEligible), want)
	}
	var next int64
	if err := r.raw.QueryRow(context.Background(), `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = $1`, "grants-sync:"+g.String()+":inventory-sync").Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next != want {
		t.Fatalf("the schedule was not deferred to the cache expiry: %d, want %d", next, want)
	}
}

func TestASourceWithAShortCacheExpiryStillWaitsHalfItsIntervalAndKeepsItsSchedule(t *testing.T) {
	r, ws, g := consented(t)
	var before int64
	key := "grants-sync:" + g.String() + ":inventory-sync"
	_ = r.raw.QueryRow(context.Background(), `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = $1`, key).Scan(&before)
	r.src.report = application.SyncReport{NextEligibleIn: time.Minute}
	if err := r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	if got := ms(r.syncRow(g, "inventory-sync").NextEligible); got != int64(t0)+(30*time.Minute).Milliseconds() {
		t.Fatalf("a one minute cache must not beat the half-interval floor: %d", got)
	}
	var after int64
	_ = r.raw.QueryRow(context.Background(), `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = $1`, key).Scan(&after)
	if after != before {
		t.Fatalf("the schedule moved from %d to %d", before, after)
	}
}

func TestADeliveryInsideTheCoolDownEndsQuietlyWithoutCallingTheSource(t *testing.T) {
	r, ws, g := consented(t)
	ctx := context.Background()
	if err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(29 * time.Minute)
	if err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatalf("a replay inside the cool-down is not an error: %v", err)
	}
	if len(r.src.calls) != 1 {
		t.Fatalf("the source ran %d times", len(r.src.calls))
	}
	r.clk.Advance(2 * time.Minute)
	if err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	if len(r.src.calls) != 2 {
		t.Fatalf("the source must run once the cool-down is over: %d", len(r.src.calls))
	}
}

func TestARateLimitIsRecordedWithItsCoolDownAndFailsTheJobAsRateLimited(t *testing.T) {
	r, ws, g := consented(t)
	ctx := context.Background()
	r.src.err = fault.NewRateLimited(90*time.Second, "ESI rate limit hit")
	err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1)
	if fault.CategoryOf(err) != fault.RateLimited || fault.RetryOf(err).After != 90*time.Second {
		t.Fatalf("the job must fail as a rate limit with the wait: %v", err)
	}
	row := r.syncRow(g, "inventory-sync")
	if row == nil || row.State != "rate_limited" || row.Failures != 1 || row.LastComplete != nil || ms(row.NextEligible) != int64(t0)+90_000 {
		t.Fatalf("%+v", row)
	}
	// A retry inside the cool-down is skipped, not sent to ESI again.
	r.clk.Advance(30 * time.Second)
	if err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatalf("%v", err)
	}
	if len(r.src.calls) != 1 {
		t.Fatalf("the source ran inside the cool-down: %d", len(r.src.calls))
	}
}

func TestATransientFailureTurnsTheSourceStaleAndKeepsTheLastCompleteTime(t *testing.T) {
	r, ws, g := consented(t)
	ctx := context.Background()
	if err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Hour)
	r.src.err = fault.New(fault.TransientInfra, "ESI server error 503")
	err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1)
	if fault.CategoryOf(err) != fault.TransientInfra {
		t.Fatalf("%v", err)
	}
	row := r.syncRow(g, "inventory-sync")
	if row.State != "stale" || row.Failures != 1 || ms(row.LastComplete) != int64(t0) || row.LastAttempt != int64(t0)+time.Hour.Milliseconds() || row.NextEligible != nil {
		t.Fatalf("%+v", row)
	}
	// A second failure counts; a success clears the state and the count.
	if err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1); err == nil {
		t.Fatal("expected a failure")
	}
	if r.syncRow(g, "inventory-sync").Failures != 2 {
		t.Fatalf("%+v", r.syncRow(g, "inventory-sync"))
	}
	r.src.err = nil
	if err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatal(err)
	}
	if row := r.syncRow(g, "inventory-sync"); row.State != "ok" || row.Failures != 0 {
		t.Fatalf("%+v", row)
	}
}

func TestAPermanentFailureIsAnUpstreamError(t *testing.T) {
	for name, cat := range map[string]fault.Category{"permanent": fault.PermanentInfra, "protocol": fault.UpstreamProtocol} {
		t.Run(name, func(t *testing.T) {
			r, ws, g := consented(t)
			r.src.err = fault.New(cat, "ESI rejected the request with status 400")
			err := r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1)
			if fault.CategoryOf(err) != cat {
				t.Fatalf("%v", err)
			}
			if row := r.syncRow(g, "inventory-sync"); row.State != "upstream_error" || row.NextEligible != nil || r.status(g) != "active" {
				t.Fatalf("%+v %s", row, r.status(g))
			}
		})
	}
}

func TestARefusedAccessTokenNeedsReauthStopsTheSchedulesAndEndsTheJobWithoutAnError(t *testing.T) {
	r, ws, g := consented(t)
	r.src.err = fault.New(fault.Authentication, "ESI refused the access token (status 403)")
	if err := r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1); err != nil {
		t.Fatalf("a 401 ends the job: the player must reconnect, retrying cannot help: %v", err)
	}
	row := r.syncRow(g, "inventory-sync")
	if row == nil || row.State != "reauth_required" || row.NextEligible != nil || r.status(g) != "needs_reauth" {
		t.Fatalf("%+v %s", row, r.status(g))
	}
	sched := r.schedules()
	if len(sched) != 2 {
		t.Fatalf("the schedules must stay, as in the reference: %+v", sched)
	}
	for _, sc := range sched {
		if sc.Enabled != 0 {
			t.Fatalf("a schedule of a grant that needs consent is still on: %+v", sc)
		}
	}
	gs, _ := r.svc.List(context.Background(), as(ws))
	if gs[0].Status != domain.NeedsReauth || gs[0].Sources[0].State != "reauth_required" {
		t.Fatalf("%+v", gs[0])
	}
}

func TestEVERejectingTheRefreshTokenRecordsReauthRequiredForTheSourceThatWasRunning(t *testing.T) {
	r, ws, g := consented(t)
	expire(r)
	r.srv.RejectRefresh = true
	if err := r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1); !errors.Is(err, domain.ErrNeedsReauth) {
		t.Fatalf("%v", err)
	}
	if row := r.syncRow(g, "inventory-sync"); row == nil || row.State != "reauth_required" || r.status(g) != "needs_reauth" {
		t.Fatalf("%+v", row)
	}
	// A grant that already needs consent records nothing more.
	before := *r.syncRow(g, "inventory-sync")
	r.clk.Advance(time.Hour)
	_ = r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1)
	if after := *r.syncRow(g, "inventory-sync"); after != before {
		t.Fatalf("%+v became %+v", before, after)
	}
}

func TestAnOutageOfTheTokenEndpointRecordsNothingAndAsksForARetry(t *testing.T) {
	r, ws, g := consented(t)
	expire(r)
	r.srv.TokenStatus = 503
	err := r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1)
	if err == nil || r.syncRow(g, "inventory-sync") != nil {
		t.Fatalf("%v %+v", err, r.syncRow(g, "inventory-sync"))
	}
}

func TestACancelledSyncRecordsNoFailure(t *testing.T) {
	r, ws, g := consented(t)
	r.src.err = context.Canceled
	if err := r.svc.SyncGrant(context.Background(), as(ws), g, "inventory-sync", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if r.syncRow(g, "inventory-sync") != nil {
		t.Fatal("a shutdown is not a source failure")
	}
}

func TestAResultForAGrantThatWasReplacedMeanwhileIsNeverRecordedAgainstTheNewOne(t *testing.T) {
	r, ws, g := consented(t)
	ctx := context.Background()
	r.src.onSync = func() {
		if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
			t.Error(err)
		}
	}
	err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1)
	if !errors.Is(err, domain.ErrStale) {
		t.Fatalf("%v", err)
	}
	gs, _ := r.svc.List(ctx, as(ws))
	if len(gs) != 1 || gs[0].ID == g || gs[0].Sources[0].LastCompleteAt != nil || gs[0].Sources[0].State != "ok" {
		t.Fatalf("the new grant must start clean: %+v", gs)
	}
	if r.count("grants_sync_state") != 0 {
		t.Fatal("a row of the replaced grant stayed")
	}
}

func TestAFailureThatArrivesAfterAReconnectDoesNotDisableTheNewGrant(t *testing.T) {
	r, ws, g := consented(t)
	ctx := context.Background()
	r.src.err = fault.New(fault.Authentication, "ESI refused the access token (status 403)")
	r.src.onSync = func() {
		if err := r.consent(ws, 100, "owner-1", "inventory"); err != nil {
			t.Error(err)
		}
	}
	_ = r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1)
	gs, _ := r.svc.List(ctx, as(ws))
	if len(gs) != 1 || gs[0].Status != domain.Active || r.count("grants_sync_state") != 0 {
		t.Fatalf("the reconnect was disabled by a failure of the old one: %+v rows=%d", gs, r.count("grants_sync_state"))
	}
	for _, s := range r.schedules() {
		if s.Enabled != 1 {
			t.Fatalf("a schedule of the new grant is off: %+v", s)
		}
	}
}

func TestADisconnectDuringASyncLeavesNoSyncStateBehind(t *testing.T) {
	r, ws, g := consented(t)
	ctx := context.Background()
	r.src.onSync = func() { _ = r.svc.Disconnect(ctx, as(ws), char(100)) }
	if err := r.svc.SyncGrant(ctx, as(ws), g, "inventory-sync", 1); !errors.Is(err, domain.ErrStale) {
		t.Fatalf("%v", err)
	}
	if r.count("grants_sync_state") != 0 {
		t.Fatal("a sync state row survived the grant")
	}
}
