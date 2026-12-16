#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use kernel::{Queue, UnixMillis};
use platform_storage::outbox;

async fn put(t: &common::TestDb, key: &str, now: i64) -> i64 {
    let mut tx = t.db.begin().await.unwrap();
    let id = outbox::enqueue(
        &mut tx,
        "Evt",
        Queue::Maintenance,
        &common::envelope(key),
        UnixMillis(now),
    )
    .await
    .unwrap();
    tx.commit().await.unwrap();
    id
}

#[tokio::test]
async fn enqueue_is_visible_only_after_commit() {
    let t = common::migrated().await;
    let mut tx = t.db.begin().await.unwrap();
    outbox::enqueue(
        &mut tx,
        "Evt",
        Queue::Maintenance,
        &common::envelope("k"),
        UnixMillis(1),
    )
    .await
    .unwrap();
    tx.rollback().await.unwrap();
    assert_eq!(outbox::pending_count(&t.db).await.unwrap(), 0);
}

#[tokio::test]
async fn enqueue_same_idempotency_key_twice_returns_one_row() {
    let t = common::migrated().await;
    let a = put(&t, "same", 1).await;
    let b = put(&t, "same", 2).await;
    assert_eq!(a, b);
    assert_eq!(outbox::pending_count(&t.db).await.unwrap(), 1);
}

#[tokio::test]
async fn claim_batch_skips_rows_not_yet_available() {
    let t = common::migrated().await;
    put(&t, "a", 100).await;
    // available_at equals the enqueue time passed in; claim before it.
    assert!(outbox::claim_batch(&t.db, UnixMillis(99), 10)
        .await
        .unwrap()
        .is_empty());
    assert_eq!(
        outbox::claim_batch(&t.db, UnixMillis(100), 10)
            .await
            .unwrap()
            .len(),
        1
    );
}

#[tokio::test]
async fn claim_batch_orders_by_id_and_respects_limit() {
    let t = common::migrated().await;
    for k in ["a", "b", "c"] {
        put(&t, k, 1).await;
    }
    let rows = outbox::claim_batch(&t.db, UnixMillis(1), 2).await.unwrap();
    let keys: Vec<_> = rows.iter().map(|r| r.idempotency_key.as_str()).collect();
    assert_eq!(keys, ["a", "b"]);
    assert_eq!(rows[0].queue, Queue::Maintenance);
    assert_eq!(rows[0].envelope.idempotency_key, "a");
}

#[tokio::test]
async fn mark_published_removes_from_claims() {
    let t = common::migrated().await;
    let id = put(&t, "a", 1).await;
    outbox::mark_published(&t.db, id, UnixMillis(5))
        .await
        .unwrap();
    assert!(outbox::claim_batch(&t.db, UnixMillis(10), 10)
        .await
        .unwrap()
        .is_empty());
}

#[tokio::test]
async fn mark_attempt_failed_sets_failed_after_max_attempts() {
    let t = common::migrated().await;
    let id = put(&t, "a", 1).await;
    outbox::mark_attempt_failed(&t.db, id, UnixMillis(50), "boom", 2)
        .await
        .unwrap();
    assert!(outbox::claim_batch(&t.db, UnixMillis(49), 10)
        .await
        .unwrap()
        .is_empty());
    let rows = outbox::claim_batch(&t.db, UnixMillis(50), 10)
        .await
        .unwrap();
    assert_eq!(rows[0].attempts, 1);
    outbox::mark_attempt_failed(&t.db, id, UnixMillis(60), "boom", 2)
        .await
        .unwrap();
    assert!(outbox::claim_batch(&t.db, UnixMillis(1_000), 10)
        .await
        .unwrap()
        .is_empty());
}

/// Seeds a published row for `key` plus one execution row in `status`.
async fn published(t: &common::TestDb, key: &str, status: Option<(&str, &str, Option<i64>)>) {
    let id = put(t, key, 1).await;
    outbox::mark_published(&t.db, id, UnixMillis(10))
        .await
        .unwrap();
    if let Some((status, category, retry_at)) = status {
        sqlx::query(
            "INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, \
             status, started_at, error_category, retry_at) VALUES (?, 0, 'Echo', ?, 'c', ?, 11, ?, ?)",
        )
        .bind(format!("job-{key}"))
        .bind(key)
        .bind(status)
        .bind(category)
        .bind(retry_at)
        .execute(t.db.pool())
        .await
        .unwrap();
    }
}

async fn pending_keys(t: &common::TestDb) -> Vec<String> {
    let rows = outbox::claim_batch(&t.db, UnixMillis(i64::MAX / 2), 100)
        .await
        .unwrap();
    let mut keys: Vec<String> = rows.into_iter().map(|r| r.idempotency_key).collect();
    keys.sort();
    keys
}

#[tokio::test]
async fn recovery_requeues_unfinished_work_of_any_age_and_skips_terminal_jobs() {
    let t = common::migrated().await;
    published(&t, "never-started", None).await;
    published(&t, "running", Some(("running", "", None))).await;
    published(&t, "abandoned", Some(("failed", "Abandoned", None))).await;
    published(&t, "succeeded", Some(("succeeded", "", None))).await;
    published(&t, "dead", Some(("dead_lettered", "PermanentInfra", None))).await;
    published(&t, "failed", Some(("failed", "PermanentInfra", None))).await;
    // Published long ago: the age of the row must not decide whether it is recovered.
    sqlx::query("UPDATE outbox SET published_at = 1")
        .execute(t.db.pool())
        .await
        .unwrap();

    let n = outbox::recover_unfinished(&t.db, 100).await.unwrap();
    assert_eq!(n, 3);
    assert_eq!(
        pending_keys(&t).await,
        vec!["abandoned", "never-started", "running"]
    );
}

#[tokio::test]
async fn recovery_keeps_the_attempt_count_and_retry_deadline() {
    let t = common::migrated().await;
    published(
        &t,
        "waiting",
        Some(("retry", "TransientInfra", Some(5_000))),
    )
    .await;
    assert_eq!(outbox::recover_unfinished(&t.db, 100).await.unwrap(), 1);
    // Not claimable before its deadline.
    assert!(outbox::claim_batch(&t.db, UnixMillis(4_999), 10)
        .await
        .unwrap()
        .is_empty());
    let rows = outbox::claim_batch(&t.db, UnixMillis(5_000), 10)
        .await
        .unwrap();
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0].envelope.attempt, 1, "attempt 0 already ran");
}

#[tokio::test]
async fn recovery_works_in_bounded_batches_and_resumes_after_interruption() {
    let t = common::migrated().await;
    for i in 0..5 {
        published(&t, &format!("k{i}"), None).await;
    }
    assert_eq!(outbox::recover_unfinished(&t.db, 2).await.unwrap(), 2);
    // "Crash": the next start runs recovery again and finishes the rest, never repeating rows.
    assert_eq!(outbox::recover_unfinished(&t.db, 2).await.unwrap(), 2);
    assert_eq!(outbox::recover_unfinished(&t.db, 2).await.unwrap(), 1);
    assert_eq!(outbox::recover_unfinished(&t.db, 2).await.unwrap(), 0);
    assert_eq!(outbox::pending_count(&t.db).await.unwrap(), 5);
}

#[tokio::test]
async fn delete_published_before_deletes_in_bounded_batches() {
    let t = common::migrated().await;
    for k in ["a", "b", "c"] {
        let id = put(&t, k, 1).await;
        outbox::mark_published(&t.db, id, UnixMillis(10))
            .await
            .unwrap();
    }
    let still_pending = put(&t, "p", 1).await;
    assert_eq!(
        outbox::delete_published_before(&t.db, UnixMillis(20), 2)
            .await
            .unwrap(),
        2
    );
    assert_eq!(
        outbox::delete_published_before(&t.db, UnixMillis(20), 2)
            .await
            .unwrap(),
        1
    );
    assert_eq!(
        outbox::delete_published_before(&t.db, UnixMillis(20), 2)
            .await
            .unwrap(),
        0
    );
    assert_eq!(outbox::pending_count(&t.db).await.unwrap(), 1);
    let _ = still_pending;
}

const RAW_ROW: &str = "INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at) \
     VALUES (?, 'Evt', ?, ?, ?, 'pending', 1, 1)";

#[tokio::test]
async fn database_rejects_a_second_row_for_the_same_queue_and_key() {
    let t = common::migrated().await;
    let json = serde_json::to_string(&common::envelope("dup")).unwrap();
    for (n, expect_ok) in [(1, true), (2, false)] {
        let result = sqlx::query(RAW_ROW)
            .bind(format!("event-{n}"))
            .bind("jobs:maintenance")
            .bind(&json)
            .bind("dup")
            .execute(t.db.pool())
            .await;
        assert_eq!(result.is_ok(), expect_ok, "row {n}: {result:?}");
    }
}

#[tokio::test]
async fn claim_batch_fails_an_undecodable_row_and_still_returns_the_good_ones() {
    let t = common::migrated().await;
    sqlx::query(RAW_ROW)
        .bind("bad-event")
        .bind("jobs:maintenance")
        .bind("{not json")
        .bind("bad")
        .execute(t.db.pool())
        .await
        .unwrap();
    let good = put(&t, "good", 1).await;
    let rows = outbox::claim_batch(&t.db, UnixMillis(10), 10)
        .await
        .unwrap();
    assert_eq!(rows.iter().map(|r| r.id).collect::<Vec<_>>(), vec![good]);
    let (status, error): (String, Option<String>) =
        sqlx::query_as("SELECT status, last_error FROM outbox WHERE event_id = 'bad-event'")
            .fetch_one(t.db.pool())
            .await
            .unwrap();
    assert_eq!(status, "failed");
    assert!(error.unwrap().contains("bad envelope"));
    // The poison row is out of the way for good.
    assert_eq!(
        outbox::claim_batch(&t.db, UnixMillis(10), 10)
            .await
            .unwrap()
            .len(),
        1
    );
}

#[tokio::test]
async fn claim_batch_in_only_returns_rows_of_the_given_queues() {
    let t = common::migrated().await;
    for key in ["m1", "m2", "m3"] {
        put(&t, key, 1).await;
    }
    let mut tx = t.db.begin().await.unwrap();
    let note = outbox::enqueue(
        &mut tx,
        "Evt",
        Queue::Notifications,
        &common::envelope("n1"),
        UnixMillis(1),
    )
    .await
    .unwrap();
    tx.commit().await.unwrap();
    let rows = outbox::claim_batch_in(&t.db, UnixMillis(10), 3, &[Queue::Notifications])
        .await
        .unwrap();
    assert_eq!(rows.iter().map(|r| r.id).collect::<Vec<_>>(), vec![note]);
    assert!(outbox::claim_batch_in(&t.db, UnixMillis(10), 3, &[])
        .await
        .unwrap()
        .is_empty());
}
