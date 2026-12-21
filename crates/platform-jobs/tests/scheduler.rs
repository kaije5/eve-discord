#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::sync::Arc;
use std::time::Duration;

use common::harness::{Harness, START};
use kernel::{Clock, Queue, UnixMillis};
use platform_jobs::{FixedJitter, Scheduler, Streams};
use platform_storage::outbox;
use platform_storage::schedule::{self, ScheduleSpec};

fn spec(key: &str, first_offset_ms: i64, interval_secs: Option<u64>) -> ScheduleSpec {
    ScheduleSpec {
        schedule_key: key.into(),
        queue: Queue::Maintenance,
        job_type: "Cleanup".into(),
        schema_version: 1,
        payload: serde_json::json!({"k": key}),
        interval: interval_secs.map(Duration::from_secs),
        first_run_at: UnixMillis(START + first_offset_ms),
    }
}

fn scheduler(h: &Harness) -> Scheduler {
    Scheduler::new(
        h.db.clone(),
        h.t.pool.clone(),
        h.t.keys.clone(),
        h.t.cfg.clone(),
        h.clock.clone(),
        Arc::new(FixedJitter(0.0)),
    )
}

async fn rows_at(h: &Harness, at: i64) -> Vec<schedule::ScheduledJob> {
    let mut tx = h.db.begin().await.unwrap();
    let rows = schedule::due(&mut tx, UnixMillis(at), 100).await.unwrap();
    tx.rollback().await.unwrap();
    rows
}

#[tokio::test]
async fn due_schedule_creates_one_outbox_row_and_advances() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    assert_eq!(scheduler(&h).tick().await.unwrap(), 1);
    let pending = outbox::claim_batch(&h.db, h.clock.now(), 10).await.unwrap();
    assert_eq!(pending.len(), 1);
    assert_eq!(pending[0].idempotency_key, format!("s1@{START}"));
    assert_eq!(pending[0].queue, Queue::Maintenance);
    assert_eq!(pending[0].event_type, "ScheduledJobDue");
    assert_eq!(pending[0].envelope.job_type, "Cleanup");
    let next = rows_at(&h, i64::MAX).await;
    assert_eq!(next[0].next_run_at, UnixMillis(START + 60_000));
    h.t.cleanup().await;
}

#[tokio::test]
async fn not_yet_due_creates_nothing() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("s1", 5_000, Some(60)), h.clock.now())
        .await
        .unwrap();
    assert_eq!(scheduler(&h).tick().await.unwrap(), 0);
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 0);
    h.t.cleanup().await;
}

#[tokio::test]
async fn recurring_schedule_after_long_downtime_emits_one_job_not_a_burst() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    h.clock.advance(Duration::from_secs(3_600));
    let s = scheduler(&h);
    assert_eq!(s.tick().await.unwrap(), 1);
    assert_eq!(s.tick().await.unwrap(), 0);
    let next = rows_at(&h, i64::MAX).await[0].next_run_at;
    assert!(next > h.clock.now());
    assert!(next.as_i64() - h.clock.now().as_i64() <= 60_000);
    h.t.cleanup().await;
}

#[tokio::test]
async fn one_shot_schedule_is_removed_after_firing() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("once", 0, None), h.clock.now())
        .await
        .unwrap();
    assert_eq!(scheduler(&h).tick().await.unwrap(), 1);
    assert!(rows_at(&h, i64::MAX).await.is_empty());
    h.t.cleanup().await;
}

#[tokio::test]
async fn tick_is_atomic_when_enqueue_fails() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    // Break the outbox so enqueue fails after the schedule was read.
    sqlx_drop_outbox(&h).await;
    assert!(scheduler(&h).tick().await.is_err());
    assert_eq!(
        rows_at(&h, i64::MAX).await[0].next_run_at,
        UnixMillis(START)
    );
    h.t.cleanup().await;
}

async fn sqlx_drop_outbox(h: &Harness) {
    sqlx::query("DROP TABLE outbox")
        .execute(h.db.pool())
        .await
        .unwrap();
}

#[tokio::test]
async fn restart_resumes_from_stored_schedule() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    assert_eq!(scheduler(&h).tick().await.unwrap(), 1);
    assert_eq!(scheduler(&h).tick().await.unwrap(), 0);
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 1);
    h.t.cleanup().await;
}

#[tokio::test]
async fn disabled_schedule_does_not_fire() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    schedule::set_enabled(&h.db, "s1", false, h.clock.now())
        .await
        .unwrap();
    assert_eq!(scheduler(&h).tick().await.unwrap(), 0);
    h.t.cleanup().await;
}

#[tokio::test]
async fn backpressure_keeps_row_due_and_creates_nothing() {
    let h = Harness::new(|cfg| cfg.backpressure_limit = 1).await;
    let env = h.publish(1, "filler").await;
    let _ = env;
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    let s = scheduler(&h);
    assert_eq!(s.tick().await.unwrap(), 0);
    assert_eq!(rows_at(&h, START).await.len(), 1);
    // Drain the stream; the row then fires.
    let d = Streams::read(&h.t.pool, &h.t.keys, Queue::Maintenance, "c", 10)
        .await
        .unwrap();
    Streams::ack(&h.t.pool, &h.t.keys, Queue::Maintenance, &d[0].entry_id)
        .await
        .unwrap();
    assert_eq!(s.tick().await.unwrap(), 1);
    h.t.cleanup().await;
}

#[tokio::test]
async fn same_slot_idempotency_key_is_stable() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    let s = scheduler(&h);
    s.tick().await.unwrap();
    // Re-arm the same slot, as a rolled-back tick would leave it.
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    s.tick().await.unwrap();
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 1);
    h.t.cleanup().await;
}

#[tokio::test]
async fn unreadable_stream_depth_does_not_stop_the_schedule() {
    let h = Harness::new(|_| {}).await;
    // XLEN on a string key fails like a Redis fault would.
    let mut conn = h.t.pool.connection();
    let _: () = redis::cmd("SET")
        .arg(h.t.keys.stream(Queue::Maintenance))
        .arg("not-a-stream")
        .query_async(&mut conn)
        .await
        .unwrap();
    schedule::upsert(&h.db, &spec("s1", 0, Some(60)), h.clock.now())
        .await
        .unwrap();
    assert_eq!(scheduler(&h).tick().await.unwrap(), 1);
    h.t.cleanup().await;
}

#[tokio::test]
async fn a_full_queue_does_not_starve_schedules_for_other_queues() {
    let h = Harness::new(|cfg| cfg.backpressure_limit = 1).await;
    h.publish(1, "filler").await;
    for i in 0..101 {
        schedule::upsert(
            &h.db,
            &spec(&format!("held{i:03}"), -1_000, Some(60)),
            h.clock.now(),
        )
        .await
        .unwrap();
    }
    let mut free = spec("free", 0, Some(60));
    free.queue = Queue::Notifications;
    schedule::upsert(&h.db, &free, h.clock.now()).await.unwrap();
    assert_eq!(scheduler(&h).tick().await.unwrap(), 1);
    let rows = outbox::claim_batch(&h.db, h.clock.now(), 10).await.unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0].queue, Queue::Notifications);
    h.t.cleanup().await;
}

#[tokio::test]
async fn a_schedule_replaced_after_it_was_read_is_not_fired_from_stale_data() {
    let h = Harness::new(|_| {}).await;
    schedule::upsert(&h.db, &spec("once", 0, None), h.clock.now())
        .await
        .unwrap();
    let s = scheduler(&h);
    let planned = s.plan().await.unwrap();
    assert_eq!(planned.len(), 1);
    // A caller replaces the one-shot schedule between the read and the write.
    let mut replacement = spec("once", 5_000, None);
    replacement.payload = serde_json::json!({"replaced": true});
    schedule::upsert(&h.db, &replacement, h.clock.now())
        .await
        .unwrap();
    assert_eq!(s.commit(planned).await.unwrap(), 0);
    assert_eq!(outbox::pending_count(&h.db).await.unwrap(), 0);
    assert_eq!(
        rows_at(&h, i64::MAX).await.len(),
        1,
        "the new schedule must survive"
    );
    h.t.cleanup().await;
}

#[tokio::test]
async fn a_poison_schedule_is_disabled_for_good_by_a_tick() {
    let h = Harness::new(|_| {}).await;
    sqlx::query(
        "INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, next_run_at, updated_at) \
         VALUES ('poison', 'jobs:maintenance', 'T', 1, '{not json', 1, 1)",
    )
    .execute(h.db.pool())
    .await
    .unwrap();
    scheduler(&h).tick().await.unwrap();
    let enabled: i64 =
        sqlx::query_scalar("SELECT enabled FROM scheduled_jobs WHERE schedule_key = 'poison'")
            .fetch_one(h.db.pool())
            .await
            .unwrap();
    assert_eq!(enabled, 0, "the disable must be committed, not rolled back");
    h.t.cleanup().await;
}
