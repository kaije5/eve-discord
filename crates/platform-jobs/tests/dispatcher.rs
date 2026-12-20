#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::sync::Arc;
use std::time::Duration;

use common::harness::{captured_logs, wait_until, Echo, Harness, START};
use kernel::{JobEnvelope, Queue, UnixMillis};
use platform_jobs::{Dispatcher, FixedJitter, Streams};
use platform_storage::executions::{self, ExecutionOutcome};
use platform_storage::outbox;
use uuid::Uuid;

fn dispatcher(h: &Harness) -> Dispatcher {
    Dispatcher::new(
        h.db.clone(),
        h.t.pool.clone(),
        h.t.keys.clone(),
        h.t.cfg.clone(),
        h.clock.clone(),
        Arc::new(FixedJitter(1.0)),
    )
}

fn envelope(key: &str) -> JobEnvelope {
    JobEnvelope::new(
        &Echo { n: 1 },
        key,
        Uuid::new_v4(),
        UnixMillis(START),
        UnixMillis(START),
    )
    .unwrap()
}

async fn enqueue(h: &Harness, key: &str) -> (i64, JobEnvelope) {
    let env = envelope(key);
    let mut tx = h.db.begin().await.unwrap();
    let id = outbox::enqueue(&mut tx, "Evt", Queue::Maintenance, &env, UnixMillis(START))
        .await
        .unwrap();
    tx.commit().await.unwrap();
    (id, env)
}

#[tokio::test]
async fn tick_publishes_pending_rows_and_marks_them_published() {
    let h = Harness::new(|_| {}).await;
    enqueue(&h, "a").await;
    enqueue(&h, "b").await;
    let report = dispatcher(&h).tick().await.unwrap();
    assert_eq!(
        (report.published, report.failed, report.held_back),
        (2, 0, 0)
    );
    assert_eq!(h.depth().await, 2);
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 0);
    h.t.cleanup().await;
}

#[tokio::test]
async fn publishing_logs_the_enqueue_with_correlation_fields() {
    let logs = captured_logs();
    let h = Harness::new(|_| {}).await;
    let (_, env) = enqueue(&h, "a").await;
    dispatcher(&h).tick().await.unwrap();
    let events = logs.events_for(env.job_id);
    let event = events
        .iter()
        .find(|e| e["fields"]["message"] == "job enqueued")
        .unwrap_or_else(|| panic!("no enqueue event\n{}", logs.text()));
    assert_eq!(
        event["fields"]["correlation_id"],
        env.correlation_id.to_string()
    );
    assert_eq!(event["fields"]["worker_type"], env.job_type);
    h.t.cleanup().await;
}

/// Makes every XADD to the queue fail with WRONGTYPE, standing in for a Redis outage.
async fn break_stream(h: &Harness) {
    let mut conn = h.t.pool.connection();
    let key = h.t.keys.stream(Queue::Maintenance);
    let _: i64 = redis::cmd("DEL")
        .arg(&key)
        .query_async(&mut conn)
        .await
        .unwrap();
    let _: () = redis::cmd("SET")
        .arg(&key)
        .arg("not-a-stream")
        .query_async(&mut conn)
        .await
        .unwrap();
}

async fn heal_stream(h: &Harness) {
    let mut conn = h.t.pool.connection();
    let _: i64 = redis::cmd("DEL")
        .arg(h.t.keys.stream(Queue::Maintenance))
        .query_async(&mut conn)
        .await
        .unwrap();
}

#[tokio::test]
async fn publish_failure_keeps_row_pending_with_backoff() {
    let h = Harness::new(|_| {}).await;
    enqueue(&h, "a").await;
    break_stream(&h).await;
    let d = dispatcher(&h);
    let report = d.tick().await.unwrap();
    assert_eq!((report.published, report.failed), (0, 1));
    // Not claimable until the backoff passes.
    assert!(
        outbox::claim_batch(&h.db, kernel::Clock::now(h.clock.as_ref()), 10)
            .await
            .unwrap()
            .is_empty()
    );
    h.clock.advance(Duration::from_secs(3_600));
    let rows = outbox::claim_batch(&h.db, kernel::Clock::now(h.clock.as_ref()), 10)
        .await
        .unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0].attempts, 1);
    h.t.cleanup().await;
}

#[tokio::test]
async fn redis_outage_does_not_stop_run_loop_and_rows_publish_after_recovery() {
    let h = Harness::new(|_| {}).await;
    enqueue(&h, "a").await;
    break_stream(&h).await;
    let d = dispatcher(&h);
    let token = h.shutdown.clone();
    let handle = tokio::spawn(async move { d.run(token).await });
    wait_until("failure recorded", || async {
        // A plain read: claiming would lease the row away from the dispatcher under test.
        let attempts: Option<i64> = sqlx::query_scalar("SELECT max(attempts) FROM outbox")
            .fetch_one(h.db.pool())
            .await
            .unwrap();
        attempts.is_some_and(|n| n >= 1)
    })
    .await;
    assert!(!handle.is_finished());
    heal_stream(&h).await;
    h.clock.advance(Duration::from_secs(3_600));
    wait_until("published after recovery", || async {
        outbox::pending_count(&h.db).await.unwrap() == 0
    })
    .await;
    assert_eq!(h.depth().await, 1);
    h.shutdown.cancel();
    handle.await.unwrap().unwrap();
    h.t.cleanup().await;
}

#[tokio::test]
async fn crash_between_publish_and_mark_causes_duplicate_publish_not_loss() {
    let h = Harness::new(|_| {}).await;
    let (_, env) = enqueue(&h, "dup").await;
    // The crashed dispatcher published but never marked the row.
    Streams::publish(&h.t.pool, &h.t.keys, Queue::Maintenance, &env)
        .await
        .unwrap();
    dispatcher(&h).tick().await.unwrap();
    assert_eq!(h.depth().await, 2);
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 0);
    h.t.cleanup().await;
}

#[tokio::test]
async fn backpressure_leaves_rows_pending_when_stream_is_deep() {
    let h = Harness::new(|cfg| cfg.backpressure_limit = 2).await;
    for i in 0..2 {
        Streams::publish(
            &h.t.pool,
            &h.t.keys,
            Queue::Maintenance,
            &envelope(&format!("x{i}")),
        )
        .await
        .unwrap();
    }
    enqueue(&h, "held").await;
    let report = dispatcher(&h).tick().await.unwrap();
    assert_eq!((report.published, report.held_back), (0, 1));
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 1);
    h.t.cleanup().await;
}

#[tokio::test]
async fn reconcile_republishes_published_rows_whose_job_never_succeeded_after_flush() {
    let h = Harness::new(|_| {}).await;
    let (id, _) = enqueue(&h, "lost").await;
    outbox::mark_published(&h.db, id, UnixMillis(START))
        .await
        .unwrap();
    // Fresh namespace: the epoch key is absent, as after a Redis flush.
    let n = dispatcher(&h).reconcile_after_redis_loss().await.unwrap();
    assert_eq!(n, 1);
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 1);
    h.t.cleanup().await;
}

#[tokio::test]
async fn reconcile_is_a_no_op_when_epoch_key_exists() {
    let h = Harness::new(|_| {}).await;
    let d = dispatcher(&h);
    d.reconcile_after_redis_loss().await.unwrap();
    let (id, _) = enqueue(&h, "k").await;
    outbox::mark_published(&h.db, id, UnixMillis(START))
        .await
        .unwrap();
    assert_eq!(d.reconcile_after_redis_loss().await.unwrap(), 0);
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 0);
    h.t.cleanup().await;
}

#[tokio::test]
async fn reconcile_skips_rows_whose_job_already_succeeded() {
    let h = Harness::new(|_| {}).await;
    let (id, env) = enqueue(&h, "done").await;
    outbox::mark_published(&h.db, id, UnixMillis(START))
        .await
        .unwrap();
    executions::start(&h.db, &env, UnixMillis(START))
        .await
        .unwrap();
    executions::finish(
        &h.db,
        env.job_id,
        0,
        ExecutionOutcome::Succeeded,
        UnixMillis(START),
    )
    .await
    .unwrap();
    assert_eq!(
        dispatcher(&h).reconcile_after_redis_loss().await.unwrap(),
        0
    );
    h.t.cleanup().await;
}

#[tokio::test]
async fn reconcile_recovers_old_unfinished_rows_but_not_dead_lettered_ones() {
    let h = Harness::new(|_| {}).await;
    // Published 40 days ago, far outside the 14-day detail window.
    let long_ago = UnixMillis(START - 40 * 86_400_000);
    let (old_id, _) = enqueue(&h, "old-unfinished").await;
    let (dead_id, dead_env) = enqueue(&h, "old-dead").await;
    for id in [old_id, dead_id] {
        outbox::mark_published(&h.db, id, long_ago).await.unwrap();
    }
    executions::start(&h.db, &dead_env, long_ago).await.unwrap();
    executions::finish(
        &h.db,
        dead_env.job_id,
        0,
        ExecutionOutcome::DeadLettered {
            category: "PermanentInfra".into(),
            message: "x".into(),
        },
        long_ago,
    )
    .await
    .unwrap();
    let d = dispatcher(&h);
    assert_eq!(d.reconcile_after_redis_loss().await.unwrap(), 1);
    let pending = outbox::claim_batch(&h.db, UnixMillis(START), 10)
        .await
        .unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].idempotency_key, "old-unfinished");
    // A second start after the marker is set changes nothing.
    assert_eq!(d.reconcile_after_redis_loss().await.unwrap(), 0);
    h.t.cleanup().await;
}

#[tokio::test]
async fn reconcile_does_not_set_epoch_when_reset_fails() {
    let h = Harness::new(|_| {}).await;
    sqlx::query("DROP TABLE outbox")
        .execute(h.db.pool())
        .await
        .unwrap();
    let d = dispatcher(&h);
    assert!(d.reconcile_after_redis_loss().await.is_err());
    let mut conn = h.t.pool.connection();
    let exists: i64 = redis::cmd("EXISTS")
        .arg(h.t.keys.epoch())
        .query_async(&mut conn)
        .await
        .unwrap();
    assert_eq!(
        exists, 0,
        "the marker must only be set after the reset succeeded"
    );
    h.t.cleanup().await;
}

#[tokio::test]
async fn a_full_queue_does_not_hold_back_rows_for_other_queues() {
    let h = Harness::new(|cfg| {
        cfg.backpressure_limit = 1;
        cfg.outbox_batch = 2;
    })
    .await;
    Streams::publish(
        &h.t.pool,
        &h.t.keys,
        Queue::Maintenance,
        &envelope("filler"),
    )
    .await
    .unwrap();
    // More held rows than one batch, then a row for an empty queue.
    for key in ["held1", "held2", "held3"] {
        enqueue(&h, key).await;
    }
    let mut tx = h.db.begin().await.unwrap();
    outbox::enqueue(
        &mut tx,
        "Evt",
        Queue::Notifications,
        &envelope("free"),
        UnixMillis(START),
    )
    .await
    .unwrap();
    tx.commit().await.unwrap();
    let report = dispatcher(&h).tick().await.unwrap();
    assert_eq!(
        report.published, 1,
        "the row for the empty queue must go out"
    );
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 3);
    h.t.cleanup().await;
}

#[tokio::test]
async fn run_stops_between_batches_once_shutdown_is_requested() {
    let h = Harness::new(|cfg| cfg.outbox_batch = 1).await;
    for i in 0..5 {
        enqueue(&h, &format!("k{i}")).await;
    }
    let token = tokio_util::sync::CancellationToken::new();
    token.cancel();
    dispatcher(&h).run(token).await.unwrap();
    assert_eq!(
        outbox::pending_count(&h.db).await.unwrap(),
        5,
        "no batch may start after shutdown"
    );
    h.t.cleanup().await;
}

#[tokio::test]
async fn two_dispatchers_publish_every_row_exactly_once() {
    let h = Harness::new(|cfg| cfg.outbox_batch = 4).await;
    for n in 0..40 {
        enqueue(&h, &format!("k{n}")).await;
    }
    let mut tasks = Vec::new();
    for _ in 0..2 {
        let d = dispatcher(&h);
        tasks.push(tokio::spawn(async move {
            let mut published = 0;
            for _ in 0..50 {
                let report = d.tick().await.unwrap();
                if report.published == 0 {
                    break;
                }
                published += report.published;
            }
            published
        }));
    }
    let mut total = 0;
    for t in tasks {
        total += t.await.unwrap();
    }
    assert_eq!(total, 40, "each row is published by exactly one dispatcher");
    assert_eq!(h.depth().await, 40, "and reaches the stream once");
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 0);
    h.t.cleanup().await;
}
