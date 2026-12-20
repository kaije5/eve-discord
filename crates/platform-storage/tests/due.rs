#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use kernel::{Queue, UnixMillis};
use platform_storage::schedule::{self, ScheduleSpec};
use platform_storage::{due, outbox};

async fn outbox_row(t: &common::TestDb, key: &str, created: i64, available: i64) {
    let mut tx = t.db.begin().await.unwrap();
    outbox::enqueue_at(
        &mut tx,
        "Evt",
        Queue::Maintenance,
        &common::envelope(key),
        UnixMillis(created),
        UnixMillis(available),
    )
    .await
    .unwrap();
    tx.commit().await.unwrap();
}

async fn schedule_row(t: &common::TestDb, key: &str, next_run: i64) {
    schedule::upsert(
        &t.db,
        &ScheduleSpec {
            schedule_key: key.into(),
            queue: Queue::Maintenance,
            job_type: "Tick".into(),
            schema_version: 1,
            payload: serde_json::json!({}),
            interval: Some(Duration::from_secs(60)),
            first_run_at: UnixMillis(next_run),
        },
        UnixMillis(0),
    )
    .await
    .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn nothing_pending_is_not_due() {
    let t = common::migrated().await;
    assert_eq!(
        due::oldest_due(&t.db, UnixMillis(1_000)).await.unwrap(),
        None
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_oldest_due_outbox_row_wins() {
    let t = common::migrated().await;
    outbox_row(&t, "a", 100, 500).await;
    outbox_row(&t, "b", 100, 300).await;
    assert_eq!(
        due::oldest_due(&t.db, UnixMillis(1_000)).await.unwrap(),
        Some(UnixMillis(300))
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn delayed_retries_and_future_schedules_are_not_due() {
    let t = common::migrated().await;
    outbox_row(&t, "retry", 100, 5_000).await;
    schedule_row(&t, "later", 6_000).await;
    assert_eq!(
        due::oldest_due(&t.db, UnixMillis(1_000)).await.unwrap(),
        None
    );
    // Exactly at the due time counts as due.
    assert_eq!(
        due::oldest_due(&t.db, UnixMillis(5_000)).await.unwrap(),
        Some(UnixMillis(5_000))
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_overdue_schedule_counts_and_a_disabled_one_does_not() {
    let t = common::migrated().await;
    schedule_row(&t, "tick", 400).await;
    schedule_row(&t, "off", 100).await;
    schedule::set_enabled(&t.db, "off", false, UnixMillis(0))
        .await
        .unwrap();
    assert_eq!(
        due::oldest_due(&t.db, UnixMillis(1_000)).await.unwrap(),
        Some(UnixMillis(400))
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn published_and_failed_outbox_rows_are_not_work_in_flight() {
    let t = common::migrated().await;
    outbox_row(&t, "done", 100, 100).await;
    outbox_row(&t, "poison", 100, 100).await;
    sqlx::query("UPDATE outbox SET status = 'published' WHERE idempotency_key = 'done'")
        .execute(t.db.pool())
        .await
        .unwrap();
    sqlx::query("UPDATE outbox SET status = 'failed' WHERE idempotency_key = 'poison'")
        .execute(t.db.pool())
        .await
        .unwrap();
    assert_eq!(
        due::oldest_due(&t.db, UnixMillis(1_000)).await.unwrap(),
        None
    );
}
