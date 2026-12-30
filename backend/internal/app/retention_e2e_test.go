package app_test

// End-to-end test of the RunRetention job (G06.7C) through the real composition root: the persisted
// schedule, the real scheduler, outbox, Redis Streams and worker, and a real PostgreSQL. It checks
// what the reference's retention does: finished work older than the configured period goes in
// bounded rounds, work that is not final stays, completion guards stay forever, and a restart or a
// repeated run changes nothing more. Synthetic rows only.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kaije5/eve-discord/backend/internal/app"
	"github.com/kaije5/eve-discord/backend/internal/kernel/clock"
	"github.com/kaije5/eve-discord/backend/internal/platform/pgtest"
	"github.com/kaije5/eve-discord/backend/internal/platform/sso/ssotest"
)

const retDay = int64(86_400_000)

type retWorld struct {
	e      env
	clk    *clock.Manual
	conn   *pgx.Conn
	cancel context.CancelFunc
	r      *app.Running
}

func (w *retWorld) start(t *testing.T) {
	t.Helper()
	sso := ssotest.New(t, w.clk)
	fd := newFakeDiscord(t)
	cfg := w.e.config(t, "EVE__CLIENT_ID", sso.ClientID, "EVE__CLIENT_SECRET", sso.Secret,
		"WORKERS__SCHEDULER_INTERVAL_SECS", "1", "WORKERS__OUTBOX_POLL_INTERVAL_MS", "50")
	ctx, cancel := context.WithCancel(context.Background())
	r, err := app.StartWith(ctx, cfg, w.e.logger(), app.Options{SSOBaseURL: sso.URL, DiscordBaseURL: fd.srv.URL, Clock: w.clk})
	if err != nil {
		cancel()
		t.Fatalf("start: %v", err)
	}
	w.cancel, w.r = cancel, r
	t.Cleanup(func() { cancel(); _ = r.Wait() })
}

func (w *retWorld) stop() { w.cancel(); _ = w.r.Wait() }

func (w *retWorld) sql(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.conn.Exec(context.Background(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (w *retWorld) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := w.conn.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (w *retWorld) eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			logs := w.e.log.String()
			if len(logs) > 3000 {
				logs = logs[len(logs)-3000:]
			}
			t.Fatalf("timed out waiting for %s\nlog tail:\n%s", what, logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (w *retWorld) now() int64 { return int64(w.clk.Now()) }

// seedOld adds rows of every kind that retention governs, old enough to go, plus rows that stay.
func (w *retWorld) seedOld(t *testing.T, tag string) {
	t.Helper()
	old := w.now() - 20*retDay // job retention is 14 days
	for _, k := range []string{tag + "-ok1", tag + "-ok2", tag + "-dead"} {
		status, cat := "succeeded", any(nil)
		if k == tag+"-dead" {
			status, cat = "dead_lettered", "PermanentInfra"
		}
		w.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at, published_at)
VALUES ($1, 'Evt', 'Maintenance', '{}', $1, 'published', 0, 1, $2)`, k, old)
		w.sql(t, `INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at, finished_at, error_category)
VALUES ('job-'||$1::text, 0, 'Echo', $1, 'c', $2, 1, 2, $3)`, k, status, cat)
	}
	// Work that is not final stays however old: a retry waiting, a running attempt, an abandoned one.
	for k, st := range map[string]string{tag + "-retry": "retry", tag + "-running": "running"} {
		w.sql(t, `INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at, published_at)
VALUES ($1, 'Evt', 'Maintenance', '{}', $1, 'published', 0, 1, $2)`, k, old)
		w.sql(t, `INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at)
VALUES ('job-'||$1::text, 0, 'Echo', $1, 'c', $2, 1)`, k, st)
	}
	// An orphan final execution (a scheduled job's), old.
	w.sql(t, `INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at, finished_at)
VALUES ($1, 0, 'Echo', $1, 'c', 'succeeded', 1, 2)`, tag+"-orphan")
	// Market data: an unused expired snapshot and an old history row.
	id := int64(len(tag)) * 1000
	w.sql(t, `INSERT INTO market_data_subscriptions (id, region_id, type_id, demand, created_at) VALUES ($1, 10000002, $1, 0, 0)`, id)
	w.sql(t, `INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, etag, order_count) VALUES ($1, 0, $2, 'e', 1)`, id, w.now()-40*retDay)
	w.sql(t, `INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) VALUES ($1, $2, 1, 1, 1)`, id, w.now()/retDay-400)
	// Monitoring older than seven days.
	bucket := (w.now() - 9*retDay) / 900_000 * 900_000
	w.sql(t, `INSERT INTO monitoring_buckets (bucket_start, samples, unknown_samples, first_sampled_at, last_sampled_at, max_gap_ms) VALUES ($1, 1, 0, $1, $1, 0)`, bucket)
}

func TestRetentionRunsOnItsScheduleAndOnlyRemovesFinishedOldWorkAcrossARestart(t *testing.T) {
	w := &retWorld{e: setup(t), clk: clock.NewManual(start0)}
	w.start(t)
	w.conn = pgtest.Connect(t, w.e.db)

	if n := w.count(t, `SELECT COUNT(*) FROM scheduled_jobs WHERE schedule_key = 'retention' AND job_type = 'RunRetention' AND queue = 'jobs:maintenance' AND interval_ms = 600000 AND enabled = 1`); n != 1 {
		t.Fatalf("the retention schedule exists %d times after start, want 1", n)
	}
	// The first run (due at once) finds nothing and succeeds.
	w.eventually(t, "the first retention run", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'RunRetention' AND status = 'succeeded'`) >= 1
	})
	runs := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'RunRetention' AND status = 'succeeded'`)

	w.seedOld(t, "a")
	guardsBefore := w.count(t, `SELECT COUNT(*) FROM job_completion_guards`)
	w.clk.Advance(11 * time.Minute)
	w.eventually(t, "the second run to prune", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'RunRetention' AND status = 'succeeded'`) > runs &&
			w.count(t, `SELECT COUNT(*) FROM outbox WHERE event_id LIKE 'a-%'`) == 2
	})
	// Finished work is gone, with its executions; unfinished work stays.
	if n := w.count(t, `SELECT COUNT(*) FROM outbox WHERE event_id IN ('a-ok1','a-ok2','a-dead')`); n != 0 {
		t.Fatalf("%d finished outbox rows left", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE idempotency_key LIKE 'a-%'`); n != 2 {
		t.Fatalf("%d executions of tag a left, want the retry and the running one", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_snapshots WHERE subscription_id = 1000`) + w.count(t, `SELECT COUNT(*) FROM market_data_history WHERE subscription_id = 1000`); n != 0 {
		t.Fatalf("expired market data left: %d rows", n)
	}
	if n := w.count(t, `SELECT COUNT(*) FROM market_data_subscriptions WHERE id = 1000`); n != 1 {
		t.Fatal("the market subscription is configuration and must stay")
	}
	// The monitoring sample (G06.7E) writes a current bucket of its own, which must stay.
	if n := w.count(t, fmt.Sprintf(`SELECT COUNT(*) FROM monitoring_buckets WHERE bucket_start < %d`, w.now()-7*retDay)); n != 0 {
		t.Fatalf("%d week-old monitoring buckets left", n)
	}
	// Every pruned success left its completion guard (a-ok1, a-ok2 and the orphan), and they stay.
	guards := w.count(t, `SELECT COUNT(*) FROM job_completion_guards`)
	if guards < guardsBefore+3 {
		t.Fatalf("guards %d, before %d: each pruned success must leave one", guards, guardsBefore)
	}

	// A restart: the schedule keeps its place, more old rows appear while the process is down, and
	// the next run after the restart removes exactly those.
	next := w.count(t, `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = 'retention'`)
	w.stop()
	w.seedOld(t, "bb")
	w.start(t)
	if got := w.count(t, `SELECT next_run_at FROM scheduled_jobs WHERE schedule_key = 'retention'`); got != next {
		t.Fatalf("a restart moved the retention schedule from %d to %d", next, got)
	}
	runs = w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'RunRetention' AND status = 'succeeded'`)
	w.clk.Advance(11 * time.Minute)
	w.eventually(t, "the run after the restart to prune", func() bool {
		return w.count(t, `SELECT COUNT(*) FROM job_executions WHERE job_type = 'RunRetention' AND status = 'succeeded'`) > runs &&
			w.count(t, `SELECT COUNT(*) FROM outbox WHERE event_id IN ('bb-ok1','bb-ok2','bb-dead')`) == 0
	})
	if n := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE idempotency_key LIKE 'bb-%'`); n != 2 {
		t.Fatalf("%d executions of tag bb left, want the retry and the running one", n)
	}
	// Tag a's unfinished rows were never touched by either run.
	if n := w.count(t, `SELECT COUNT(*) FROM job_executions WHERE idempotency_key LIKE 'a-%'`); n != 2 {
		t.Fatalf("%d executions of tag a left", n)
	}
	// Guards only ever grow.
	if after := w.count(t, `SELECT COUNT(*) FROM job_completion_guards`); after < guards+3 {
		t.Fatalf("guards %d after the restart, %d before", after, guards)
	}
}
