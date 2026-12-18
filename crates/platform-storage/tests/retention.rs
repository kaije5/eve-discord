#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use kernel::{Queue, UnixMillis};
use platform_storage::{outbox, retention};
use sqlx::Row;

const CUTOFF: i64 = 1_000;

/// A published outbox row for `key`, published at `published_at`, plus one execution row.
async fn job(
    t: &common::TestDb,
    key: &str,
    published_at: i64,
    status: Option<(&str, Option<&str>)>,
) {
    let mut tx = t.db.begin().await.unwrap();
    let id = outbox::enqueue(
        &mut tx,
        "Evt",
        Queue::Maintenance,
        &common::envelope(key),
        UnixMillis(1),
    )
    .await
    .unwrap();
    tx.commit().await.unwrap();
    outbox::mark_published(&t.db, id, UnixMillis(published_at))
        .await
        .unwrap();
    if let Some((status, category)) = status {
        execution(t, key, status, category).await;
    }
}

async fn execution(t: &common::TestDb, key: &str, status: &str, category: Option<&str>) {
    sqlx::query(
        "INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, \
         status, started_at, finished_at, error_category) VALUES ($1, 0, 'Echo', $2, 'c', $3, 1, 2, $4)",
    )
    .bind(format!("job-{key}"))
    .bind(key)
    .bind(status)
    .bind(category)
    .execute(t.db.pool())
    .await
    .unwrap();
}

async fn count(t: &common::TestDb, table: &str) -> i64 {
    sqlx::query(sqlx::AssertSqlSafe(format!("SELECT count(*) FROM {table}")))
        .fetch_one(t.db.pool())
        .await
        .unwrap()
        .get(0)
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn prunes_final_jobs_older_than_the_cutoff_with_their_execution_rows() {
    let t = common::migrated().await;
    job(&t, "ok-old", CUTOFF - 1, Some(("succeeded", None))).await;
    job(
        &t,
        "dead-old",
        CUTOFF - 1,
        Some(("dead_lettered", Some("PermanentInfra"))),
    )
    .await;
    job(&t, "ok-at-cutoff", CUTOFF, Some(("succeeded", None))).await;
    job(&t, "ok-new", CUTOFF + 1, Some(("succeeded", None))).await;

    let n = retention::prune_jobs(&t.db, UnixMillis(CUTOFF), 100)
        .await
        .unwrap();
    assert_eq!(n, 2);
    assert_eq!(
        count(&t, "outbox").await,
        2,
        "cutoff row and newer row stay"
    );
    assert_eq!(count(&t, "job_executions").await, 2);
    // Running again changes nothing.
    assert_eq!(
        retention::prune_jobs(&t.db, UnixMillis(CUTOFF), 100)
            .await
            .unwrap(),
        0
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn never_prunes_work_that_is_not_final() {
    let t = common::migrated().await;
    job(&t, "unstarted", CUTOFF - 1, None).await;
    job(&t, "running", CUTOFF - 1, Some(("running", None))).await;
    job(
        &t,
        "retry",
        CUTOFF - 1,
        Some(("retry", Some("TransientInfra"))),
    )
    .await;
    job(
        &t,
        "abandoned",
        CUTOFF - 1,
        Some(("failed", Some("Abandoned"))),
    )
    .await;
    // A pending row is not published at all.
    let mut tx = t.db.begin().await.unwrap();
    outbox::enqueue(
        &mut tx,
        "Evt",
        Queue::Maintenance,
        &common::envelope("pending"),
        UnixMillis(1),
    )
    .await
    .unwrap();
    tx.commit().await.unwrap();

    assert_eq!(
        retention::prune_jobs(&t.db, UnixMillis(CUTOFF), 100)
            .await
            .unwrap(),
        0
    );
    assert_eq!(count(&t, "outbox").await, 5);
    assert_eq!(count(&t, "job_executions").await, 3);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn prunes_in_bounded_batches_and_protected_rows_do_not_starve_eligible_ones() {
    let t = common::migrated().await;
    // Protected rows come first by id.
    for i in 0..3 {
        job(&t, &format!("keep{i}"), CUTOFF - 1, Some(("retry", None))).await;
    }
    for i in 0..5 {
        job(
            &t,
            &format!("old{i}"),
            CUTOFF - 1,
            Some(("succeeded", None)),
        )
        .await;
    }
    let mut total = Vec::new();
    loop {
        let n = retention::prune_jobs(&t.db, UnixMillis(CUTOFF), 2)
            .await
            .unwrap();
        if n == 0 {
            break;
        }
        total.push(n);
    }
    assert_eq!(total, vec![2, 2, 1]);
    assert_eq!(count(&t, "outbox").await, 3);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn prunes_old_final_execution_rows_that_have_no_outbox_row() {
    let t = common::migrated().await;
    execution(&t, "scheduled-ok", "succeeded", None).await; // finished_at = 2 < cutoff
    execution(&t, "scheduled-retry", "retry", None).await;
    assert_eq!(
        retention::prune_jobs(&t.db, UnixMillis(CUTOFF), 100)
            .await
            .unwrap(),
        1
    );
    assert_eq!(count(&t, "job_executions").await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failing_statement_leaves_nothing_half_deleted() {
    let t = common::migrated().await;
    job(&t, "old", CUTOFF - 1, Some(("succeeded", None))).await;
    // Make the second delete fail: the execution table is gone.
    sqlx::query("ALTER TABLE job_executions RENAME TO job_executions_gone")
        .execute(t.db.pool())
        .await
        .unwrap();
    assert!(retention::prune_jobs(&t.db, UnixMillis(CUTOFF), 10)
        .await
        .is_err());
    assert_eq!(count(&t, "outbox").await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn late_redelivery_still_sees_success_after_retention() {
    let t = common::migrated().await;
    job(&t, "unacked", 1, Some(("succeeded", None))).await;
    execution(&t, "orphan", "succeeded", None).await;
    retention::prune_jobs(&t.db, UnixMillis(CUTOFF), 10)
        .await
        .unwrap();
    assert_eq!(count(&t, "job_executions").await, 0);
    for key in ["unacked", "orphan"] {
        assert!(platform_storage::executions::has_succeeded(&t.db, key)
            .await
            .unwrap());
    }
    assert!(!platform_storage::executions::has_succeeded(&t.db, "other")
        .await
        .unwrap());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn retry_lookup_uses_a_general_key_index() {
    let t = common::migrated().await;
    // On empty tables the planner prefers a sequential scan; forbid it to see which index the
    // lookup can use.
    let mut tx = t.db.begin().await.unwrap();
    sqlx::query("SET LOCAL enable_seqscan = off")
        .execute(&mut *tx)
        .await
        .unwrap();
    let plan: Vec<String> = sqlx::query_scalar(
        "EXPLAIN SELECT retry_at FROM job_executions WHERE idempotency_key = 'key' \
         AND status = 'retry' ORDER BY attempt DESC LIMIT 1",
    )
    .fetch_all(&mut *tx)
    .await
    .unwrap();
    let detail = plan.join("\n");
    assert!(
        detail.contains("ix_job_executions_key_status_attempt"),
        "{detail}"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_pruners_at_once_remove_each_row_once_and_never_fail() {
    let t = common::migrated().await;
    for n in 0..60 {
        job(&t, &format!("k{n}"), 1, Some(("succeeded", None))).await;
    }
    let mut pruners = Vec::new();
    for _ in 0..3 {
        let db = t.another().await;
        pruners.push(tokio::spawn(async move {
            let mut removed = 0;
            loop {
                let n = retention::prune_jobs(&db, UnixMillis(CUTOFF), 7)
                    .await
                    .unwrap();
                if n == 0 {
                    return removed;
                }
                removed += n;
            }
        }));
    }
    let mut total = 0;
    for p in pruners {
        total += p.await.unwrap();
    }
    assert_eq!(total, 60);
    assert_eq!(count(&t, "outbox").await, 0);
    assert_eq!(count(&t, "job_executions").await, 0);
    // The completion guards, written by the trigger, kept every key exactly once.
    assert_eq!(count(&t, "job_completion_guards").await, 60);
}
