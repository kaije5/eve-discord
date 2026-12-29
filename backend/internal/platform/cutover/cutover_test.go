package cutover_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/cutover"
	"github.com/kaije5/eve-discord/backend/internal/platform/migrate"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/redistest"
	"github.com/kaije5/eve-discord/backend/internal/platform/secret"
)

// boundary is the injected "now" of every run: after the synthetic rows, before nothing real.
const boundary = clock.Millis(seedClock + 1000)

type env struct {
	db      pgtest.Database
	rds     redistest.Namespace
	legacy  string
	fresh   string
	ms      []migrate.Migration
	runSeq  int
	started bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db := pgtest.Migrated(t)
	rds := redistest.New(t)
	ms, err := migrate.LoadVerified("../../../../migrations/postgres")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{db: db, rds: rds, legacy: rds.Prefix, fresh: rds.Prefix + "go", ms: ms}
	t.Cleanup(func() {
		ctx := context.Background()
		keys, _ := rds.Client.Keys(ctx, e.fresh+":*").Result()
		if len(keys) > 0 {
			rds.Client.Del(ctx, keys...)
		}
	})
	return e
}

func (e *env) opts(mods ...func(*cutover.Options)) cutover.Options {
	o := cutover.Options{
		DatabaseURL: secret.New(e.db.URL), ExpectDatabase: e.db.Name, Migrations: e.ms,
		Redis: e.rds.Client, LegacyNamespace: e.legacy, NewNamespace: e.fresh,
		Clock: clock.NewManual(boundary), AcceptUncertain: true,
		NewRunID: func() string { e.runSeq++; return fmt.Sprintf("run-%d", e.runSeq) },
	}
	for _, m := range mods {
		m(&o)
	}
	return o
}

func apply(o *cutover.Options)                     { o.Apply = true }
func noAccept(o *cutover.Options)                  { o.AcceptUncertain = false }
func hooks(h cutover.Hooks) func(*cutover.Options) { return func(o *cutover.Options) { o.Hooks = h } }

func run(t *testing.T, e *env, mods ...func(*cutover.Options)) (*cutover.Report, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return cutover.Run(ctx, e.opts(mods...))
}

func mustRun(t *testing.T, e *env, mods ...func(*cutover.Options)) *cutover.Report {
	t.Helper()
	rep, err := run(t, e, mods...)
	if err != nil {
		t.Fatalf("run: %v\nblockers: %v", err, blockers(rep))
	}
	return rep
}

func blockers(r *cutover.Report) []string {
	if r == nil {
		return nil
	}
	return r.Blockers
}

func effect(t *testing.T, r *cutover.Report, kind, class string) int {
	t.Helper()
	for _, ef := range r.Effects {
		if ef.Kind == kind && ef.Class == class {
			return ef.Count
		}
	}
	return 0
}

func hasBlocker(r *cutover.Report, sub string) bool {
	for _, b := range blockers(r) {
		if strings.Contains(b, sub) {
			return true
		}
	}
	return false
}

func hasLedger(t *testing.T, db pgtest.Database) bool {
	return scalar[bool](t, db, `SELECT to_regclass('cutover.run') IS NOT NULL`)
}

func gate(t *testing.T, e *env, ns string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return cutover.RequireComplete(ctx, secret.New(e.db.URL), ns)
}

// finalState digests everything a finished cutover leaves behind, except run ids and the
// identity-numbered phase log, so two routes to the same end can be compared.
func finalState(t *testing.T, db pgtest.Database) string {
	return snapshot(t, db, append(allTables(),
		"cutover.retired_outbox", "cutover.retired_notification", "cutover.retired_execution",
		"cutover.retired_schedule", "cutover.reset_grant")...)
}

func TestDryRunReportsEveryDataClassAndWritesNothing(t *testing.T) {
	e := newEnv(t)
	seedSynthetic(t, e.db)
	before := snapshot(t, e.db, allTables()...)
	rep := mustRun(t, e)
	if rep.Mode != "dry-run" || rep.State != "not-started" {
		t.Fatalf("mode %q state %q", rep.Mode, rep.State)
	}
	if len(rep.Blockers) != 0 {
		t.Fatalf("blockers: %v", rep.Blockers)
	}
	rows := map[string]int64{}
	for _, c := range rep.Counts {
		rows[c.Class] = c.Rows
	}
	if rows["accounts"] != 7 || rows["grants"] != 6 || rows["jobs"] != 11+7+5+1 {
		t.Fatalf("counts by class: %v", rows)
	}
	for _, class := range []string{"accounts", "grants", "market-data", "alerts", "jobs", "inventory", "contracts", "logistics", "colonies", "industry", "finance", "planning", "today", "monitoring", "history"} {
		if _, ok := rows[class]; !ok {
			t.Errorf("no data class %q in the report", class)
		}
	}
	if after := snapshot(t, e.db, allTables()...); after != before {
		t.Fatal("a dry run changed the database")
	}
	if hasLedger(t, e.db) {
		t.Fatal("a dry run created the cutover ledger")
	}
	if n := len(e.rds.Client.Keys(context.Background(), e.fresh+":*").Val()); n != 0 {
		t.Fatalf("a dry run wrote %d Redis keys", n)
	}
}

func TestEveryPendingEffectIsClassified(t *testing.T) {
	e := newEnv(t)
	seedSynthetic(t, e.db)
	rep := mustRun(t, e)
	want := []struct {
		kind, class string
		n           int
	}{
		{"outbox", "not_started", 3}, {"outbox", "retry_scheduled", 1}, {"outbox", "uncertain_send", 2},
		{"outbox", "interrupted_internal", 1}, {"outbox", "already_finished", 1}, {"outbox", "settled", 2},
		{"outbox", "failed_terminal", 1}, {"outbox", "unclassified", 0},
		{"execution", "uncertain_send", 1}, {"execution", "interrupted_internal", 1},
		{"notification", "unsent", 1}, {"notification", "retry_unsent", 1}, {"notification", "uncertain_send", 1},
		{"notification", "settled", 4}, {"notification", "block_repair_pending", 0},
		{"reservation", "active", 1}, {"reservation", "settled", 1},
		{"hold", "trip_hold", 1}, {"hold", "pending_release", 1},
		{"reminder", "pending", 1},
		{"obligation", "pending_purge", 1}, {"obligation", "pending_removal", 1},
		{"schedule", "grants_sync_removed", 1}, {"schedule", "rebased", 1}, {"schedule", "one_shot_retired", 1},
		{"schedule", "kept", 1}, {"schedule", "disabled", 1},
		{"grant", "reset_to_reauthorisation", 2},
	}
	for _, w := range want {
		if got := effect(t, rep, w.kind, w.class); got != w.n {
			t.Errorf("%s/%s = %d, want %d", w.kind, w.class, got, w.n)
		}
	}
	for _, ef := range rep.Effects {
		if ef.Disposition == "" {
			t.Errorf("%s/%s has no disposition", ef.Kind, ef.Class)
		}
	}
}

func TestUnclassifiedAndBlockingEffectsRefuseTheApply(t *testing.T) {
	t.Run("an outbox row of an unknown type", func(t *testing.T) {
		e := newEnv(t)
		seedSynthetic(t, e.db)
		exec(t, e.db, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ('ffffffffffffffffffffffffffffff01', 'MysteryJob', 'Maintenance', '{}', 'k-mystery', 'pending', 1, 1)`)
		rep, err := run(t, e, apply)
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "unclassified") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
		if hasLedger(t, e.db) {
			t.Fatal("a refused run wrote a ledger")
		}
	})
	t.Run("a block repair still pending", func(t *testing.T) {
		e := newEnv(t)
		seedSynthetic(t, e.db)
		seedNotification(t, e.db, "evblock", "blocking", 1)
		rep, err := run(t, e, apply)
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "block repair") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
	})
}

func TestUncertainSendsNeedExplicitAcceptance(t *testing.T) {
	e := newEnv(t)
	seedSynthetic(t, e.db)
	rep, err := run(t, e, apply, noAccept)
	if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "uncertain") {
		t.Fatalf("err %v blockers %v", err, blockers(rep))
	}
	if hasLedger(t, e.db) {
		t.Fatal("a refused run wrote a ledger")
	}
	// The dry run says the same, so the operator learns it before the window.
	dry := mustRun(t, e, noAccept)
	if !hasBlocker(dry, "uncertain") {
		t.Fatalf("the dry run does not warn: %v", dry.Blockers)
	}
}

func TestRefusesTheWrongDatabaseAndTheWrongSchema(t *testing.T) {
	t.Run("name", func(t *testing.T) {
		e := newEnv(t)
		seedSynthetic(t, e.db)
		before := snapshot(t, e.db, allTables()...)
		rep, err := run(t, e, apply, func(o *cutover.Options) { o.ExpectDatabase = "some_other_database" })
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "database") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
		if snapshot(t, e.db, allTables()...) != before || hasLedger(t, e.db) {
			t.Fatal("a refused run changed the database")
		}
	})
	t.Run("no migration history", func(t *testing.T) {
		e := newEnv(t)
		empty := pgtest.NewEmpty(t)
		e.db = empty
		rep, err := run(t, e, apply)
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "schema") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
	})
	t.Run("an altered migration", func(t *testing.T) {
		e := newEnv(t)
		exec(t, e.db, `UPDATE _sqlx_migrations SET checksum = '\x00'::bytea WHERE version = 1`)
		rep, err := run(t, e, apply)
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "schema") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
	})
	t.Run("a migration this build does not ship", func(t *testing.T) {
		e := newEnv(t)
		exec(t, e.db, `INSERT INTO _sqlx_migrations (version, description, installed_on, success, checksum, execution_time) VALUES (9999, 'later', now(), true, '\x00'::bytea, 1)`)
		rep, err := run(t, e, apply)
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "schema") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
	})
}

func TestRejectsActiveWriters(t *testing.T) {
	t.Run("another session on the database", func(t *testing.T) {
		e := newEnv(t)
		seedSynthetic(t, e.db)
		other, err := pgx.Connect(context.Background(), e.db.URL)
		if err != nil {
			t.Fatal(err)
		}
		before := snapshot(t, e.db, allTables()...)
		rep, runErr := run(t, e, apply)
		_ = other.Close(context.Background())
		if !errors.Is(runErr, cutover.ErrRefused) || !hasBlocker(rep, "writer") {
			t.Fatalf("err %v blockers %v", runErr, blockers(rep))
		}
		if snapshot(t, e.db, allTables()...) != before || hasLedger(t, e.db) {
			t.Fatal("a refused run changed the database")
		}
		// With the session gone the same run goes through.
		mustRun(t, e, apply)
	})
	t.Run("a live consumer in the legacy Redis namespace", func(t *testing.T) {
		e := newEnv(t)
		seedSynthetic(t, e.db)
		ctx := context.Background()
		stream := e.legacy + ":stream:notifications"
		if err := e.rds.Client.XGroupCreateMkStream(ctx, stream, "workers", "$").Err(); err != nil {
			t.Fatal(err)
		}
		e.rds.Client.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"k": "v"}})
		if err := e.rds.Client.XReadGroup(ctx, &redis.XReadGroupArgs{Group: "workers", Consumer: "legacy-1", Streams: []string{stream, ">"}, Count: 1}).Err(); err != nil {
			t.Fatal(err)
		}
		rep, err := run(t, e, apply, func(o *cutover.Options) { o.ActiveWindow = time.Hour })
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "consumer") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
		// The consumer leaves; the legacy keys themselves are never touched.
		e.rds.Client.XGroupDelConsumer(ctx, stream, "workers", "legacy-1")
		mustRun(t, e, apply, func(o *cutover.Options) { o.ActiveWindow = time.Hour })
		if e.rds.Client.Exists(ctx, stream).Val() != 1 {
			t.Fatal("the tool deleted a legacy Redis key")
		}
	})
}

func TestTheRedisNamespaceAfterTheResetMustBeFresh(t *testing.T) {
	t.Run("used", func(t *testing.T) {
		e := newEnv(t)
		seedSynthetic(t, e.db)
		e.rds.Client.Set(context.Background(), e.fresh+":epoch", "1", 0)
		rep, err := run(t, e, apply)
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "namespace") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
	})
	t.Run("the same as the legacy one", func(t *testing.T) {
		e := newEnv(t)
		seedSynthetic(t, e.db)
		rep, err := run(t, e, apply, func(o *cutover.Options) { o.NewNamespace = o.LegacyNamespace })
		if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "namespace") {
			t.Fatalf("err %v blockers %v", err, blockers(rep))
		}
	})
}

func TestApplyRetiresEffectsWithoutTouchingBusinessRecords(t *testing.T) {
	e := newEnv(t)
	seedSynthetic(t, e.db)
	business := snapshot(t, e.db, businessTables...)
	grantCipher := scalar[string](t, e.db, `SELECT string_agg(encode(refresh_ciphertext, 'hex'), ',' ORDER BY grant_id) FROM grants_grants`)

	if err := gate(t, e, e.fresh); !errors.Is(err, cutover.ErrNotComplete) {
		t.Fatalf("before the cutover the gate says %v", err)
	}
	rep := mustRun(t, e, apply)
	if rep.Mode != "apply" || rep.State != "complete" {
		t.Fatalf("mode %q state %q", rep.Mode, rep.State)
	}
	if snapshot(t, e.db, businessTables...) != business {
		t.Fatal("a business record changed")
	}
	if got := scalar[string](t, e.db, `SELECT string_agg(encode(refresh_ciphertext, 'hex'), ',' ORDER BY grant_id) FROM grants_grants`); got != grantCipher {
		t.Fatal("a sealed credential was rewritten or replaced")
	}

	// Outbox: only settled history and the terminal failure remain; every retired row is kept, with its class.
	if n := scalar[int](t, e.db, `SELECT count(*) FROM outbox`); n != 3 {
		t.Fatalf("outbox rows left: %d", n)
	}
	if n := scalar[int](t, e.db, `SELECT count(*) FROM outbox WHERE status = 'pending' OR (status = 'published' AND idempotency_key NOT IN ('k-settled','k-dead'))`); n != 0 {
		t.Fatalf("%d rows could still be published or recovered", n)
	}
	if n := scalar[int](t, e.db, `SELECT count(*) FROM cutover.retired_outbox`); n != 8 {
		t.Fatalf("retired outbox rows: %d", n)
	}
	if n := scalar[int](t, e.db, `SELECT count(*) FROM cutover.retired_outbox WHERE class = 'uncertain_send'`); n != 2 {
		t.Fatalf("uncertain rows: %d", n)
	}
	// Retired work is never recorded as executed.
	if n := scalar[int](t, e.db, `SELECT count(*) FROM job_executions e JOIN cutover.retired_outbox r USING (idempotency_key) WHERE e.status = 'succeeded' AND r.class <> 'already_finished'`); n != 0 {
		t.Fatalf("%d retired rows now look executed", n)
	}
	// Running attempts are closed as failed with their own category, never as succeeded.
	if n := scalar[int](t, e.db, `SELECT count(*) FROM job_executions WHERE status = 'running'`); n != 0 {
		t.Fatalf("%d attempts still running", n)
	}
	if n := scalar[int](t, e.db, `SELECT count(*) FROM job_executions WHERE error_category = 'CutoverRetired' AND status = 'failed'`); n != 2 {
		t.Fatalf("closed attempts: %d", n)
	}
	// Notifications: nothing pending or in flight; uncertain ones are failed, never resent.
	if n := scalar[int](t, e.db, `SELECT count(*) FROM market_alerts_notifications WHERE state IN ('pending','sending','blocking')`); n != 0 {
		t.Fatalf("%d notifications could still send", n)
	}
	if got := scalar[string](t, e.db, `SELECT n.last_error FROM market_alerts_notifications n JOIN market_alerts_events e USING (event_id) WHERE e.event_key = 'ev2'`); got != "unconfirmed by cutover" {
		t.Fatalf("uncertain send recorded as %q", got)
	}
	if n := scalar[int](t, e.db, `SELECT count(*) FROM market_alerts_notifications WHERE state = 'sent'`); n != 1 {
		t.Fatalf("a sent notification changed: %d", n)
	}
	// Grants: every generation advanced, none usable.
	if n := scalar[int](t, e.db, `SELECT count(*) FROM grants_grants WHERE status <> 'needs_reauth'`); n != 0 {
		t.Fatalf("%d grants still usable", n)
	}
	if got := scalar[string](t, e.db, `SELECT string_agg(generation::text, ',' ORDER BY grant_id) FROM grants_grants`); got != "4,2" {
		t.Fatalf("generations %s", got)
	}
	// Schedules.
	if n := scalar[int](t, e.db, `SELECT count(*) FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%'`); n != 0 {
		t.Fatalf("%d grant schedules left", n)
	}
	if got := scalar[int64](t, e.db, `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = 'retention'`); got != int64(boundary) {
		t.Fatalf("retention next run %d", got)
	}
	if got := scalar[int64](t, e.db, `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = 'monitoring-sample'`); got != seedClock+5000 {
		t.Fatalf("a future schedule moved to %d", got)
	}
	if got := scalar[int64](t, e.db, `SELECT enabled FROM scheduled_jobs WHERE schedule_key = 'one-shot'`); got != 0 {
		t.Fatal("an overdue one-shot would still run")
	}
	// Completion marker bound to the fresh namespace.
	if err := gate(t, e, e.fresh); err != nil {
		t.Fatalf("gate after the cutover: %v", err)
	}
	if err := gate(t, e, e.legacy); !errors.Is(err, cutover.ErrNamespaceMismatch) {
		t.Fatalf("the legacy namespace passes the gate: %v", err)
	}
	if n := len(e.rds.Client.Keys(context.Background(), e.fresh+":*").Val()); n != 0 {
		t.Fatalf("the tool wrote %d keys into the namespace Go will use", n)
	}
}

func TestASecondRunCannotDiscardNewGoWork(t *testing.T) {
	e := newEnv(t)
	seedSynthetic(t, e.db)
	mustRun(t, e, apply)
	// Go starts and does work: a job, a crossing, a schedule, a fresh consent, a running attempt.
	exec(t, e.db, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ('99999999999999999999999999999991', 'SendNotification', 'Notifications', '{}', 'go-1', 'pending', $1, $1)`, seedClock+10_000)
	id := seedNotification(t, e.db, "go-ev", "pending", 0)
	exec(t, e.db, `INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, interval_ms, next_run_at, enabled, updated_at)
VALUES ('grants-sync:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1:assets', 'authrefresh', 'grants.sync', 1, '{}', 3600000, 5, 1, 1)`)
	exec(t, e.db, `UPDATE grants_grants SET status = 'active', generation = generation + 1 WHERE grant_id = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1'`)
	exec(t, e.db, `INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at)
VALUES ('99999999999999999999999999999991', 0, 'SendNotification', 'go-1', 'c', 'running', $1)`, seedClock+10_000)
	before := finalState(t, e.db)

	for _, mods := range [][]func(*cutover.Options){{apply}, {}, {apply, func(o *cutover.Options) { o.AcceptUncertain = false }}} {
		rep, err := run(t, e, mods...)
		if err != nil {
			t.Fatalf("second run: %v %v", err, blockers(rep))
		}
		if rep.State != "complete" || (rep.Mode != "already-complete" && rep.Mode != "dry-run") {
			t.Fatalf("mode %q state %q", rep.Mode, rep.State)
		}
		if finalState(t, e.db) != before {
			t.Fatal("a second run changed the database")
		}
	}
	if n := scalar[int](t, e.db, `SELECT count(*) FROM market_alerts_notifications WHERE event_id = $1 AND state = 'pending'`, id); n != 1 {
		t.Fatal("new Go notification was cancelled")
	}
}

func TestNewWorkAfterTheFenceBlocksAnUnfinishedRunInsteadOfBeingDiscarded(t *testing.T) {
	e := newEnv(t)
	seedSynthetic(t, e.db)
	stop := errors.New("simulated crash")
	_, err := run(t, e, apply, hooks(cutover.Hooks{AfterCommit: func(p cutover.Phase) error {
		if p == cutover.PhaseGrants {
			return stop
		}
		return nil
	}}))
	if !errors.Is(err, stop) {
		t.Fatalf("expected the simulated crash, got %v", err)
	}
	// Someone starts a worker anyway (the gate was off) and it writes.
	exec(t, e.db, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at)
VALUES ('99999999999999999999999999999992', 'SendNotification', 'Notifications', '{}', 'go-2', 'pending', 1, 1)`)
	exec(t, e.db, `INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price, observed_at, delivery, created_at)
SELECT 'go-late', alert_id, 1001, 'triggered', 1, 1, 'pending', 1 FROM market_alerts_alerts LIMIT 1`)
	before := finalState(t, e.db)
	rep, err := run(t, e, apply)
	if !errors.Is(err, cutover.ErrRefused) || !hasBlocker(rep, "after the fence") {
		t.Fatalf("err %v blockers %v", err, blockers(rep))
	}
	if finalState(t, e.db) != before {
		t.Fatal("the refused run changed the database")
	}
	if n := scalar[int](t, e.db, `SELECT count(*) FROM outbox WHERE idempotency_key = 'go-2'`); n != 1 {
		t.Fatal("new work was discarded")
	}
}

func TestInterruptionAtEveryPhaseBoundaryIsSurvivable(t *testing.T) {
	// The reference: one uninterrupted run.
	ref := newEnv(t)
	seedSynthetic(t, ref.db)
	mustRun(t, ref, apply)
	want := finalState(t, ref.db)
	wantPhases := scalar[string](t, ref.db, `SELECT string_agg(phase, ',' ORDER BY seq) FROM cutover.phase_log`)
	if got := joinPhases(cutover.Phases); got != wantPhases {
		t.Fatalf("phases %s, ledger %s", got, wantPhases)
	}

	for _, p := range cutover.Phases {
		for _, where := range []string{"inside", "after"} {
			t.Run(fmt.Sprintf("%s the %s phase", where, p), func(t *testing.T) {
				e := newEnv(t)
				seedSynthetic(t, e.db)
				crash := errors.New("simulated crash")
				var h cutover.Hooks
				if where == "inside" {
					h.BeforeCommit = func(q cutover.Phase) error {
						if q == p {
							return crash
						}
						return nil
					}
				} else {
					h.AfterCommit = func(q cutover.Phase) error {
						if q == p {
							return crash
						}
						return nil
					}
				}
				_, err := run(t, e, apply, hooks(h))
				if !errors.Is(err, crash) {
					t.Fatalf("expected the simulated crash, got %v", err)
				}
				var done string
				wantDone := joinPhases(cutover.Phases[:indexOf(p)+b2i(where == "after")])
				if hasLedger(t, e.db) {
					done = scalar[string](t, e.db, `SELECT COALESCE((SELECT string_agg(phase, ',' ORDER BY seq) FROM cutover.phase_log), '')`)
				} else if p == cutover.PhasePrepare && where == "inside" {
					wantDone = "" // the ledger itself rolled back with the phase
				} else {
					t.Fatal("the ledger is missing after an interruption past its first phase")
				}
				if done != wantDone {
					t.Fatalf("phases recorded %q, want %q", done, wantDone)
				}
				// Go cannot start until the last phase committed.
				marker := p == cutover.PhaseComplete && where == "after"
				if err := gate(t, e, e.fresh); marker != (err == nil) {
					t.Fatalf("gate after the interruption: %v (marker expected: %v)", err, marker)
				}
				// A dry run in between neither fails nor changes anything.
				mid := finalState2(t, e)
				if rep := mustRun(t, e); rep.Mode != "dry-run" && rep.Mode != "already-complete" {
					t.Fatalf("mode %q", rep.Mode)
				}
				if finalState2(t, e) != mid {
					t.Fatal("a dry run changed the interrupted database")
				}
				// Resume to the end; the result is the same as without any interruption.
				rep := mustRun(t, e, apply)
				if rep.State != "complete" {
					t.Fatalf("state %q", rep.State)
				}
				if got := finalState(t, e.db); got != want {
					t.Fatal("the resumed run ended in a different state than the uninterrupted one")
				}
				if err := gate(t, e, e.fresh); err != nil {
					t.Fatalf("gate after resume: %v", err)
				}
				// And once more, which must be a no-op.
				again := mustRun(t, e, apply)
				if again.Mode != "already-complete" || finalState(t, e.db) != want {
					t.Fatalf("a repeat run was %q or changed the state", again.Mode)
				}
			})
		}
	}
}

func finalState2(t *testing.T, e *env) string {
	if !hasLedger(t, e.db) {
		return snapshot(t, e.db, allTables()...)
	}
	return finalState(t, e.db)
}

func joinPhases(ps []cutover.Phase) string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = string(p)
	}
	return strings.Join(s, ",")
}

func indexOf(p cutover.Phase) int {
	for i, q := range cutover.Phases {
		if q == p {
			return i
		}
	}
	return -1
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestTheGateRefusesADatabaseThatWasNeverCutOver(t *testing.T) {
	db := pgtest.Migrated(t)
	ctx := context.Background()
	if err := cutover.RequireComplete(ctx, secret.New(db.URL), "eve-go"); !errors.Is(err, cutover.ErrNotComplete) {
		t.Fatalf("got %v", err)
	}
}

func TestAnEmptyOrUnknownTargetIsRefusedBeforeAnythingElse(t *testing.T) {
	e := newEnv(t)
	for name, mod := range map[string]func(*cutover.Options){
		"no expected database": func(o *cutover.Options) { o.ExpectDatabase = "" },
		"no new namespace":     func(o *cutover.Options) { o.NewNamespace = "" },
		"no legacy namespace":  func(o *cutover.Options) { o.LegacyNamespace = "" },
		"no history":           func(o *cutover.Options) { o.Migrations = nil },
		"no clock":             func(o *cutover.Options) { o.Clock = nil },
	} {
		if _, err := run(t, e, mod); err == nil || errors.Is(err, cutover.ErrRefused) {
			t.Errorf("%s: err %v, want a usage error", name, err)
		}
	}
}

func TestTwoRunsCannotOverlap(t *testing.T) {
	e := newEnv(t)
	seedSynthetic(t, e.db)
	ctx := context.Background()
	other, err := pgx.Connect(ctx, e.db.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended('eve-companion-cutover', 0))`); err != nil {
		t.Fatal(err)
	}
	rep, runErr := run(t, e, apply)
	_ = other.Close(ctx)
	if !errors.Is(runErr, cutover.ErrRefused) || !hasBlocker(rep, "another cutover run") {
		t.Fatalf("err %v blockers %v", runErr, blockers(rep))
	}
	if hasLedger(t, e.db) {
		t.Fatal("a refused run wrote a ledger")
	}
}
