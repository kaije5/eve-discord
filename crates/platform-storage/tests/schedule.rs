#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use kernel::{Queue, UnixMillis};
use platform_storage::schedule::{self, ScheduleSpec};

fn spec(key: &str, first: i64, interval: Option<u64>) -> ScheduleSpec {
    ScheduleSpec {
        schedule_key: key.into(),
        queue: Queue::Maintenance,
        job_type: "Cleanup".into(),
        schema_version: 1,
        payload: serde_json::json!({"k": key}),
        interval: interval.map(Duration::from_secs),
        first_run_at: UnixMillis(first),
    }
}

async fn due(t: &common::TestDb, now: i64) -> Vec<platform_storage::schedule::ScheduledJob> {
    let mut tx = t.db.begin().await.unwrap();
    let rows = schedule::due(&mut tx, UnixMillis(now), 100).await.unwrap();
    tx.commit().await.unwrap();
    rows
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn upsert_replaces_payload_and_interval() {
    let t = common::migrated().await;
    schedule::upsert(&t.db, &spec("a", 100, Some(60)), UnixMillis(1))
        .await
        .unwrap();
    let mut changed = spec("a", 100, Some(120));
    changed.payload = serde_json::json!({"new": true});
    schedule::upsert(&t.db, &changed, UnixMillis(2))
        .await
        .unwrap();
    let rows = due(&t, 100).await;
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0].interval, Some(Duration::from_secs(120)));
    assert_eq!(rows[0].payload, serde_json::json!({"new": true}));
    assert_eq!(rows[0].queue, Queue::Maintenance);
    assert_eq!(rows[0].schema_version, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn due_returns_only_enabled_rows_at_or_before_now() {
    let t = common::migrated().await;
    schedule::upsert(&t.db, &spec("now", 100, None), UnixMillis(1))
        .await
        .unwrap();
    schedule::upsert(&t.db, &spec("later", 101, None), UnixMillis(1))
        .await
        .unwrap();
    let keys: Vec<_> = due(&t, 100)
        .await
        .into_iter()
        .map(|r| r.schedule_key)
        .collect();
    assert_eq!(keys, ["now"]);
    assert_eq!(schedule::count_enabled(&t.db).await.unwrap(), 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn disabled_schedule_is_never_due() {
    let t = common::migrated().await;
    schedule::upsert(&t.db, &spec("a", 1, Some(10)), UnixMillis(1))
        .await
        .unwrap();
    schedule::set_enabled(&t.db, "a", false, UnixMillis(2))
        .await
        .unwrap();
    assert!(due(&t, 1_000).await.is_empty());
    assert_eq!(schedule::count_enabled(&t.db).await.unwrap(), 0);
    schedule::set_enabled(&t.db, "a", true, UnixMillis(3))
        .await
        .unwrap();
    assert_eq!(due(&t, 1_000).await.len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn advance_moves_next_run_and_one_shot_is_removed_in_tx() {
    let t = common::migrated().await;
    schedule::upsert(&t.db, &spec("rec", 1, Some(10)), UnixMillis(1))
        .await
        .unwrap();
    schedule::upsert(&t.db, &spec("once", 1, None), UnixMillis(1))
        .await
        .unwrap();
    let mut tx = t.db.begin().await.unwrap();
    schedule::advance(&mut tx, "rec", UnixMillis(5_000))
        .await
        .unwrap();
    schedule::remove_in_tx(&mut tx, "once").await.unwrap();
    tx.commit().await.unwrap();
    assert!(due(&t, 4_999).await.is_empty());
    assert_eq!(due(&t, 5_000).await.len(), 1);
    schedule::remove(&t.db, "rec").await.unwrap();
    assert!(due(&t, 9_999).await.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn due_disables_an_undecodable_row_and_still_returns_the_good_ones() {
    let t = common::migrated().await;
    sqlx::query(
        "INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, next_run_at, updated_at) \
         VALUES ('poison', 'jobs:maintenance', 'T', 1, '{not json', 1, 1)",
    )
    .execute(t.db.pool())
    .await
    .unwrap();
    schedule::upsert(&t.db, &spec("good", 1, None), UnixMillis(1))
        .await
        .unwrap();
    let rows = due(&t, 100).await;
    assert_eq!(
        rows.iter()
            .map(|r| r.schedule_key.as_str())
            .collect::<Vec<_>>(),
        vec!["good"]
    );
    let enabled: i64 =
        sqlx::query_scalar("SELECT enabled FROM scheduled_jobs WHERE schedule_key = 'poison'")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
    assert_eq!(
        enabled, 0,
        "a poison schedule must be disabled, not retried every tick"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn due_in_only_returns_rows_of_the_given_queues() {
    let t = common::migrated().await;
    schedule::upsert(&t.db, &spec("maint", 1, None), UnixMillis(1))
        .await
        .unwrap();
    let mut other = spec("note", 1, None);
    other.queue = Queue::Notifications;
    schedule::upsert(&t.db, &other, UnixMillis(1))
        .await
        .unwrap();
    let mut tx = t.db.begin().await.unwrap();
    let rows = schedule::due_in(&mut tx, UnixMillis(100), 100, &[Queue::Notifications])
        .await
        .unwrap();
    tx.commit().await.unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0].schedule_key, "note");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn upsert_in_and_insert_if_absent_in_run_in_the_callers_transaction() {
    let t = common::migrated().await;
    let mut tx = t.db.begin().await.unwrap();
    schedule::upsert_in(&mut tx, &spec("a", 100, Some(60)), UnixMillis(1))
        .await
        .unwrap();
    // Not visible to other connections before commit; rolled back with the transaction.
    tx.rollback().await.unwrap();
    assert_eq!(schedule::count_enabled(&t.db).await.unwrap(), 0);

    let mut tx = t.db.begin().await.unwrap();
    assert!(
        schedule::insert_if_absent_in(&mut tx, &spec("a", 100, Some(60)), UnixMillis(1))
            .await
            .unwrap()
    );
    // A second insert keeps the stored row, including its next run time.
    assert!(
        !schedule::insert_if_absent_in(&mut tx, &spec("a", 999, Some(60)), UnixMillis(2))
            .await
            .unwrap()
    );
    tx.commit().await.unwrap();
    let rows = due(&t, 100).await;
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0].next_run_at, UnixMillis(100));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn keys_with_prefix_lists_only_matching_keys_and_treats_wildcards_literally() {
    let t = common::migrated().await;
    for key in ["m-orders:1:2", "m-orders:3:4", "m-history:1:2", "m%orders"] {
        schedule::upsert(&t.db, &spec(key, 100, None), UnixMillis(1))
            .await
            .unwrap();
    }
    let mut tx = t.db.begin().await.unwrap();
    let keys = schedule::keys_with_prefix_in(&mut tx, "m-orders:")
        .await
        .unwrap();
    assert_eq!(
        keys,
        vec!["m-orders:1:2".to_owned(), "m-orders:3:4".to_owned()]
    );
    let none = schedule::keys_with_prefix_in(&mut tx, "m%").await.unwrap();
    assert_eq!(none, vec!["m%orders".to_owned()]);
    tx.commit().await.unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_second_scheduler_waits_for_the_first_and_then_sees_the_advanced_row() {
    let t = common::migrated().await;
    schedule::upsert(&t.db, &spec("a", 100, Some(60)), UnixMillis(1))
        .await
        .unwrap();
    // Both plan the same due row.
    let planned = due(&t, 100).await.remove(0);

    let mut first = t.db.begin().await.unwrap();
    assert_eq!(
        schedule::get_enabled(&mut first, "a")
            .await
            .unwrap()
            .as_ref(),
        Some(&planned)
    );
    let other = t.another().await;
    let expected = planned.clone();
    let second = tokio::spawn(async move {
        let mut tx = other.begin().await.unwrap();
        let seen = schedule::get_enabled(&mut tx, "a").await.unwrap();
        tx.commit().await.unwrap();
        (seen, expected)
    });
    // The second scheduler is blocked on the row lock, not finished.
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert!(!second.is_finished(), "the re-read must wait for the lock");
    schedule::advance(&mut first, "a", UnixMillis(160_000))
        .await
        .unwrap();
    first.commit().await.unwrap();

    let (seen, expected) = second.await.unwrap();
    let seen = seen.expect("the schedule is still enabled");
    assert_eq!(seen.next_run_at, UnixMillis(160_000));
    assert_ne!(
        Some(&seen),
        Some(&expected),
        "the planned copy is stale, so the commit skips it"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn due_orders_equal_times_by_key_bytes_whatever_the_database_collation() {
    let t = common::migrated().await;
    for key in ["b", "B", "a", "_x", "Z"] {
        schedule::upsert(&t.db, &spec(key, 100, None), UnixMillis(1))
            .await
            .unwrap();
    }
    let keys: Vec<String> = due(&t, 100)
        .await
        .into_iter()
        .map(|j| j.schedule_key)
        .collect();
    assert_eq!(keys, ["B", "Z", "_x", "a", "b"]);
    let mut tx = t.db.begin().await.unwrap();
    let all = schedule::keys_with_prefix_in(&mut tx, "").await.unwrap();
    assert_eq!(all, ["B", "Z", "_x", "a", "b"]);
    let one = schedule::keys_with_prefix_in(&mut tx, "_").await.unwrap();
    assert_eq!(
        one,
        ["_x"],
        "an underscore in a prefix is literal, not a wildcard"
    );
}
