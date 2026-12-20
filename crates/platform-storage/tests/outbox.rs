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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
async fn enqueue_same_idempotency_key_twice_returns_one_row() {
    let t = common::migrated().await;
    let a = put(&t, "same", 1).await;
    let b = put(&t, "same", 2).await;
    assert_eq!(a, b);
    assert_eq!(outbox::pending_count(&t.db).await.unwrap(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
             status, started_at, error_category, retry_at) VALUES ($1, 0, 'Echo', $2, 'c', $3, 11, $4, $5)",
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
     VALUES ($1, 'Evt', $2, $3, $4, 'pending', 1, 1)";

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
    // The poison row is out of the way for good. The good row is leased, so it reappears only
    // when the lease runs out.
    assert!(outbox::claim_batch(&t.db, UnixMillis(10), 10)
        .await
        .unwrap()
        .is_empty());
    let later = UnixMillis(10).plus(outbox::CLAIM_LEASE);
    assert_eq!(
        outbox::claim_batch(&t.db, later, 10).await.unwrap().len(),
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_claimants_never_receive_the_same_row() {
    let t = common::migrated().await;
    let mut tx = t.db.begin().await.unwrap();
    for n in 0..400 {
        outbox::enqueue(
            &mut tx,
            "Evt",
            Queue::Maintenance,
            &common::envelope(&format!("k{n}")),
            UnixMillis(1),
        )
        .await
        .unwrap();
    }
    tx.commit().await.unwrap();
    let mut claimants = Vec::new();
    let start = std::sync::Arc::new(tokio::sync::Barrier::new(6));
    for _ in 0..6 {
        let db = t.another().await;
        let start = start.clone();
        claimants.push(tokio::spawn(async move {
            start.wait().await;
            let mut got = Vec::new();
            // Bounded: a claim that never leased would otherwise return the same rows forever.
            for _ in 0..1000 {
                let rows = outbox::claim_batch(&db, UnixMillis(5), 3).await.unwrap();
                if rows.is_empty() {
                    break;
                }
                got.extend(rows.into_iter().map(|r| r.id));
            }
            got
        }));
    }
    let mut all = Vec::new();
    for c in claimants {
        all.extend(c.await.unwrap());
    }
    let total = all.len();
    all.sort_unstable();
    all.dedup();
    assert_eq!(total, 400, "every row is claimed");
    assert_eq!(all.len(), 400, "and none twice");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_claimed_row_is_redelivered_after_its_lease_and_not_before() {
    let t = common::migrated().await;
    let id = put(&t, "a", 1).await;
    let first = outbox::claim_batch(&t.db, UnixMillis(10), 10)
        .await
        .unwrap();
    assert_eq!(first.len(), 1);
    // The claimant died: nothing marks the row. Others must wait out the lease...
    let almost = UnixMillis(10).plus(outbox::CLAIM_LEASE).as_i64() - 1;
    assert!(outbox::claim_batch(&t.db, UnixMillis(almost), 10)
        .await
        .unwrap()
        .is_empty());
    // ...and then receive the row again, with the attempt count untouched.
    let again = outbox::claim_batch(&t.db, UnixMillis(almost + 1), 10)
        .await
        .unwrap();
    assert_eq!(again.iter().map(|r| r.id).collect::<Vec<_>>(), vec![id]);
    assert_eq!(again[0].attempts, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_released_row_is_claimable_at_once() {
    let t = common::migrated().await;
    let id = put(&t, "a", 1).await;
    assert_eq!(
        outbox::claim_batch(&t.db, UnixMillis(10), 10)
            .await
            .unwrap()
            .len(),
        1
    );
    outbox::release(&t.db, id, UnixMillis(10)).await.unwrap();
    assert_eq!(
        outbox::claim_batch(&t.db, UnixMillis(10), 10)
            .await
            .unwrap()
            .len(),
        1
    );
    // Release never resurrects a published row.
    outbox::mark_published(&t.db, id, UnixMillis(11))
        .await
        .unwrap();
    outbox::release(&t.db, id, UnixMillis(11)).await.unwrap();
    assert!(outbox::claim_batch(&t.db, UnixMillis(99), 10)
        .await
        .unwrap()
        .is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_rolled_back_producer_leaves_no_outbox_row_and_a_retry_publishes_once() {
    let t = common::migrated().await;
    let env = common::envelope("once");
    let mut tx = t.db.begin().await.unwrap();
    outbox::enqueue(&mut tx, "Evt", Queue::Maintenance, &env, UnixMillis(1))
        .await
        .unwrap();
    tx.rollback().await.unwrap();
    assert_eq!(outbox::pending_count(&t.db).await.unwrap(), 0);
    for _ in 0..2 {
        let mut tx = t.db.begin().await.unwrap();
        outbox::enqueue(&mut tx, "Evt", Queue::Maintenance, &env, UnixMillis(1))
            .await
            .unwrap();
        tx.commit().await.unwrap();
    }
    assert_eq!(outbox::pending_count(&t.db).await.unwrap(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn recovery_after_redis_loss_races_a_claimant_without_losing_or_duplicating_rows() {
    let t = common::migrated().await;
    for key in ["a", "b", "c", "d"] {
        published(&t, key, None).await;
    }
    let other = t.another().await;
    let claimant = tokio::spawn(async move {
        let mut seen = Vec::new();
        for _ in 0..20 {
            seen.extend(
                outbox::claim_batch(&other, UnixMillis(i64::MAX / 2), 10)
                    .await
                    .unwrap()
                    .into_iter()
                    .map(|r| r.idempotency_key),
            );
            tokio::task::yield_now().await;
        }
        seen
    });
    let mut recovered = 0;
    for _ in 0..5 {
        recovered += outbox::recover_unfinished(&t.db, 1).await.unwrap();
    }
    let mut seen = claimant.await.unwrap();
    // Whatever the claimant missed while recovery ran is still pending afterwards.
    seen.extend(
        outbox::claim_batch(&t.db, UnixMillis(i64::MAX / 2), 10)
            .await
            .unwrap()
            .into_iter()
            .map(|r| r.idempotency_key),
    );
    seen.sort();
    assert_eq!(recovered, 4);
    assert_eq!(
        seen,
        ["a", "b", "c", "d"],
        "each row is delivered exactly once"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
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

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_row_that_was_claimed_and_published_is_due_again_at_once_after_redis_loss() {
    let t = common::migrated().await;
    let id = put(&t, "lost", 1).await;
    // Claiming leases the row far into the future relative to `now`...
    let claimed = outbox::claim_batch(&t.db, UnixMillis(10), 10)
        .await
        .unwrap();
    assert_eq!(claimed.len(), 1);
    outbox::mark_published(&t.db, id, UnixMillis(11))
        .await
        .unwrap();
    // ...but publishing must not leave that lease behind, or recovery would sit out the lease.
    assert_eq!(outbox::recover_unfinished(&t.db, 10).await.unwrap(), 1);
    let again = outbox::claim_batch(&t.db, UnixMillis(12), 10)
        .await
        .unwrap();
    assert_eq!(again.iter().map(|r| r.id).collect::<Vec<_>>(), vec![id]);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_expired_claim_cannot_touch_a_row_another_claimant_holds() {
    let t = common::migrated().await;
    let id = put(&t, "a", 1).await;
    let stale = outbox::claim_batch(&t.db, UnixMillis(10), 10)
        .await
        .unwrap()
        .remove(0);
    // The lease runs out and a second dispatcher claims the row.
    let later = UnixMillis(10)
        .plus(outbox::CLAIM_LEASE)
        .plus(std::time::Duration::from_secs(1));
    let current = outbox::claim_batch(&t.db, later, 10)
        .await
        .unwrap()
        .remove(0);
    assert_eq!(current.id, id);
    assert_ne!(stale.lease_until, current.lease_until);

    // The slow first dispatcher now finishes: none of its updates may land.
    outbox::release_claimed(&t.db, &stale, later).await.unwrap();
    outbox::mark_attempt_failed_claimed(&t.db, id, stale.lease_until, later, "late", 5)
        .await
        .unwrap();
    outbox::mark_published_claimed(&t.db, &stale, later)
        .await
        .unwrap();
    let (status, attempts): (String, i64) =
        sqlx::query_as("SELECT status, attempts FROM outbox WHERE id = $1")
            .bind(id)
            .fetch_one(t.db.pool())
            .await
            .unwrap();
    assert_eq!((status.as_str(), attempts), ("pending", 0));
    assert!(outbox::claim_batch(&t.db, later, 10)
        .await
        .unwrap()
        .is_empty());

    // The current holder still can, and a later stale failure cannot undo it.
    outbox::mark_published_claimed(&t.db, &current, later)
        .await
        .unwrap();
    outbox::mark_attempt_failed_claimed(&t.db, id, stale.lease_until, later, "late", 5)
        .await
        .unwrap();
    let status: String = sqlx::query_scalar("SELECT status FROM outbox WHERE id = $1")
        .bind(id)
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    assert_eq!(status, "published");
}
