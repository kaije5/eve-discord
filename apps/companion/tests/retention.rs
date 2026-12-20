#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::sync::Arc;
use std::time::Duration;

use companion::retention::{run_once, Settings};
use kernel::{Clock, ManualClock, UnixMillis};
use platform_storage::testing::TestDb;
use platform_storage::Database;

const DAY: i64 = 86_400_000;
const NOW: i64 = 500 * DAY;

fn settings() -> Settings {
    Settings {
        snapshot_days: 30,
        history_days: 365,
        job_days: 14,
        event_days: 90,
        baseline_floor_days: 90,
        batch: 2,
        max_rounds: 20,
    }
}

async fn database() -> (TestDb, Database) {
    let t = TestDb::migrated().await;
    let db = t.db.clone();
    (t, db)
}

/// Runs `sql`, numbering each `?` as a PostgreSQL `$n` placeholder bound to `binds` in order.
async fn exec(db: &Database, sql: &str, binds: &[i64]) {
    let mut numbered = String::with_capacity(sql.len() + 8);
    let mut next = 0;
    for ch in sql.chars() {
        if ch == '?' {
            next += 1;
            numbered.push_str(&format!("${next}"));
        } else {
            numbered.push(ch);
        }
    }
    let mut q = sqlx::query(sqlx::AssertSqlSafe(numbered));
    for b in binds {
        q = q.bind(*b);
    }
    q.execute(db.pool()).await.unwrap();
}

async fn count(db: &Database, table: &str) -> i64 {
    sqlx::query_scalar(sqlx::AssertSqlSafe(format!("SELECT count(*) FROM {table}")))
        .fetch_one(db.pool())
        .await
        .unwrap()
}

/// Old rows of every kind, in numbers larger than one batch, plus rows that must survive.
async fn seed(db: &Database) {
    // Finished jobs: 5 old, 1 recent.
    for i in 0..6_i64 {
        let published = if i < 5 { NOW - 20 * DAY } else { NOW - DAY };
        exec(
            db,
            &format!(
                "INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, \
                 available_at, created_at, published_at) VALUES ('e{i}', 'E', 'maintenance', '{{}}', \
                 'k{i}', 'published', 0, 0, {published})"
            ),
            &[],
        )
        .await;
        exec(
            db,
            &format!(
                "INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, \
                 correlation_id, status, started_at, finished_at) VALUES ('j{i}', 0, 'T', 'k{i}', \
                 'c', 'succeeded', 0, 0)"
            ),
            &[],
        )
        .await;
    }
    // Market: unused old snapshot and a wanted one.
    for (id, demand) in [(1_i64, 0_i64), (2, 1)] {
        exec(
            db,
            "INSERT INTO market_data_subscriptions (id, region_id, type_id, demand, created_at) \
             VALUES (?, 10000002, ?, ?, 0)",
            &[id, id, demand],
        )
        .await;
        exec(
            db,
            "INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at, order_count) \
             VALUES (?, 0, ?, 1)",
            &[id, NOW - 60 * DAY],
        )
        .await;
    }
    let today = NOW / DAY;
    for day in [today - 400, today - 400 + 1, today - 3] {
        exec(
            db,
            "INSERT INTO market_data_history (subscription_id, day, average, volume, order_count) \
             VALUES (2, ?, 1, 1, 1)",
            &[day],
        )
        .await;
    }
    // Alerts: a live alert with an old finished crossing and its newest crossing.
    exec(
        db,
        "INSERT INTO market_alerts_alerts (alert_id, demand_key, owner_id, region_id, type_id, \
         scope, side, kind, direction, price_threshold, repeat, cooldown_ms, status, created_at, \
         updated_at) VALUES (1, 'k', 1, 10000002, 34, 'region', 'sell', 'price', 'above', 100, 1, \
         0, 'active', 0, 0)",
        &[],
    )
    .await;
    for (id, at) in [
        (1_i64, NOW - 200 * DAY),
        (2, NOW - 150 * DAY),
        (3, NOW - DAY),
    ] {
        exec(
            db,
            "INSERT INTO market_alerts_events (event_id, event_key, alert_id, owner_id, outcome, \
             price, observed_at, delivery, created_at) VALUES (?, 'ev' || ?::bigint::text, 1, 1, 'triggered', 1, 0, \
             'pending', ?)",
            &[id, id, at],
        )
        .await;
        exec(
            db,
            "INSERT INTO market_alerts_notifications (event_id, state, updated_at) \
             VALUES (?, 'sent', 0)",
            &[id],
        )
        .await;
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_run_applies_every_policy_in_bounded_rounds_and_a_second_run_is_a_no_op() {
    let (_dir, db) = database().await;
    seed(&db).await;
    let clock = ManualClock::new(UnixMillis(NOW));

    let totals = run_once(&db, &clock, &settings(), || false).await.unwrap();
    assert_eq!(totals.jobs, 5);
    assert_eq!(totals.snapshots, 1);
    assert_eq!(totals.history_rows, 2);
    assert_eq!(totals.events, 2);
    assert!(
        totals.rounds >= 3,
        "batch of 2 needs several rounds: {totals:?}"
    );
    assert!(!totals.more);

    assert_eq!(count(&db, "outbox").await, 1);
    assert_eq!(count(&db, "job_executions").await, 1);
    assert_eq!(
        count(&db, "market_data_snapshots").await,
        1,
        "wanted market keeps its snapshot"
    );
    assert_eq!(count(&db, "market_data_history").await, 1);
    assert_eq!(
        count(&db, "market_alerts_events").await,
        1,
        "newest crossing stays"
    );
    assert_eq!(count(&db, "market_alerts_notifications").await, 1);
    // Configuration of active users is untouched.
    assert_eq!(count(&db, "market_alerts_alerts").await, 1);
    assert_eq!(count(&db, "market_data_subscriptions").await, 2);

    let again = run_once(&db, &clock, &settings(), || false).await.unwrap();
    assert_eq!((again.jobs, again.events, again.rounds), (0, 0, 0));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_run_is_bounded_by_max_rounds_and_reports_that_more_remains() {
    let (_dir, db) = database().await;
    seed(&db).await;
    let clock = ManualClock::new(UnixMillis(NOW));
    let limited = Settings {
        max_rounds: 1,
        ..settings()
    };
    let totals = run_once(&db, &clock, &limited, || false).await.unwrap();
    assert_eq!(totals.rounds, 1);
    assert!(totals.more);
    assert_eq!(totals.jobs, 2, "one round, batch of 2");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_cancelled_run_stops_before_touching_anything() {
    let (_dir, db) = database().await;
    seed(&db).await;
    let clock = ManualClock::new(UnixMillis(NOW));
    let totals = run_once(&db, &clock, &settings(), || true).await.unwrap();
    assert_eq!(totals.rounds, 0);
    assert_eq!(count(&db, "outbox").await, 6);
    let _ = Arc::new(clock.now());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn rows_exactly_at_the_cutoff_are_kept() {
    let (_dir, db) = database().await;
    exec(
        &db,
        "INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, \
         available_at, created_at, published_at) VALUES ('e', 'E', 'maintenance', '{}', 'k', \
         'published', 0, 0, ?)",
        &[NOW - 14 * DAY],
    )
    .await;
    exec(
        &db,
        "INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, \
         status, started_at, finished_at) VALUES ('j', 0, 'T', 'k', 'c', 'succeeded', 0, 0)",
        &[],
    )
    .await;
    let clock = ManualClock::new(UnixMillis(NOW));
    let totals = run_once(&db, &clock, &settings(), || false).await.unwrap();
    assert_eq!(totals.jobs, 0);
    clock.advance(Duration::from_millis(1));
    let totals = run_once(&db, &clock, &settings(), || false).await.unwrap();
    assert_eq!(
        totals.jobs, 1,
        "one millisecond later the row is past the cutoff"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn prunes_week_old_monitoring_history_in_batches_and_keeps_open_incidents() {
    let (_dir, db) = database().await;
    let bucket = 900_000_i64;
    // Four buckets older than seven days (batch is 2) and two inside the window.
    for i in 0..4_i64 {
        let start = NOW - 8 * DAY + i * bucket;
        exec(
            &db,
            "INSERT INTO monitoring_buckets (bucket_start, samples, unknown_samples, \
             first_sampled_at, last_sampled_at, max_gap_ms) VALUES (?, 1, 0, ?, ?, 0)",
            &[start, start, start],
        )
        .await;
        exec(
            &db,
            "INSERT INTO monitoring_bucket_series (bucket_start, series, last_status, worst_status, \
             outcomes) VALUES (?, 'overall', 'healthy', 'healthy', '{}')",
            &[start],
        )
        .await;
    }
    for i in 0..2_i64 {
        let start = NOW - 2 * bucket + i * bucket;
        exec(
            &db,
            "INSERT INTO monitoring_buckets (bucket_start, samples, unknown_samples, \
             first_sampled_at, last_sampled_at, max_gap_ms) VALUES (?, 1, 0, ?, ?, 0)",
            &[start, start, start],
        )
        .await;
    }
    // A resolved incident from last month, an old open one and a recently resolved one.
    exec(
        &db,
        "INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, \
         updated_at, resolved_at) VALUES ('evaluation', 'alert_pending', 'failing', 1, ?, ?, ?)",
        &[NOW - 30 * DAY, NOW - 30 * DAY, NOW - 30 * DAY],
    )
    .await;
    exec(
        &db,
        "INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, \
         updated_at) VALUES ('platform', 'dependency_unavailable', 'failing', 1, ?, ?)",
        &[NOW - 30 * DAY, NOW - 30 * DAY],
    )
    .await;
    exec(
        &db,
        "INSERT INTO monitoring_incidents (component, reason, severity, affected, opened_at, \
         updated_at, resolved_at) VALUES ('delivery', 'delivery_overdue', 'failing', 1, ?, ?, ?)",
        &[NOW - DAY, NOW - DAY, NOW - DAY],
    )
    .await;

    let clock: Arc<dyn Clock> = Arc::new(ManualClock::new(UnixMillis(NOW)));
    let totals = run_once(&db, clock.as_ref(), &settings(), || false)
        .await
        .unwrap();
    assert_eq!(totals.monitoring_buckets, 4);
    assert_eq!(totals.monitoring_incidents, 1);
    assert_eq!(count(&db, "monitoring_buckets").await, 2);
    assert_eq!(count(&db, "monitoring_bucket_series").await, 0);
    assert_eq!(count(&db, "monitoring_incidents").await, 2);
    let open: i64 =
        sqlx::query_scalar("SELECT count(*) FROM monitoring_incidents WHERE resolved_at IS NULL")
            .fetch_one(db.pool())
            .await
            .unwrap();
    assert_eq!(open, 1);
}
