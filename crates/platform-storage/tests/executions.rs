#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use kernel::UnixMillis;
use platform_storage::executions::{self, ExecutionOutcome};
use platform_storage::StorageError;
use sqlx::Row;

async fn status_of(t: &common::TestDb, job_id: uuid::Uuid, attempt: i64) -> (String, Option<i64>) {
    let row = sqlx::query(
        "SELECT status, finished_at FROM job_executions WHERE job_id = $1 AND attempt = $2",
    )
    .bind(job_id.to_string())
    .bind(attempt)
    .fetch_one(t.db.pool())
    .await
    .unwrap();
    (row.get(0), row.get(1))
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn start_then_finish_succeeded_records_times() {
    let t = common::migrated().await;
    let env = common::envelope("k");
    executions::start(&t.db, &env, UnixMillis(10))
        .await
        .unwrap();
    executions::start(&t.db, &env, UnixMillis(10))
        .await
        .unwrap(); // idempotent
    assert_eq!(status_of(&t, env.job_id, 0).await, ("running".into(), None));
    executions::finish(
        &t.db,
        env.job_id,
        0,
        ExecutionOutcome::Succeeded,
        UnixMillis(20),
    )
    .await
    .unwrap();
    assert_eq!(
        status_of(&t, env.job_id, 0).await,
        ("succeeded".into(), Some(20))
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn second_success_for_same_key_conflicts() {
    let t = common::migrated().await;
    let a = common::envelope("same");
    let b = common::envelope("same");
    for e in [&a, &b] {
        executions::start(&t.db, e, UnixMillis(1)).await.unwrap();
    }
    executions::finish(
        &t.db,
        a.job_id,
        0,
        ExecutionOutcome::Succeeded,
        UnixMillis(2),
    )
    .await
    .unwrap();
    let r = executions::finish(
        &t.db,
        b.job_id,
        0,
        ExecutionOutcome::Succeeded,
        UnixMillis(3),
    )
    .await;
    assert_eq!(r, Err(StorageError::Conflict));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn retry_and_failed_rows_do_not_block_a_later_success() {
    let t = common::migrated().await;
    let mut env = common::envelope("k");
    executions::start(&t.db, &env, UnixMillis(1)).await.unwrap();
    let outcome = ExecutionOutcome::Retry {
        category: "TransientInfra".into(),
        message: "x".repeat(900),
        retry_at: UnixMillis(9),
    };
    executions::finish(&t.db, env.job_id, 0, outcome, UnixMillis(2))
        .await
        .unwrap();
    let msg: String = sqlx::query("SELECT error_message FROM job_executions")
        .fetch_one(t.db.pool())
        .await
        .unwrap()
        .get(0);
    assert_eq!(msg.chars().count(), 500);
    env.attempt = 1;
    executions::start(&t.db, &env, UnixMillis(3)).await.unwrap();
    executions::finish(
        &t.db,
        env.job_id,
        1,
        ExecutionOutcome::Succeeded,
        UnixMillis(4),
    )
    .await
    .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn has_succeeded_false_before_and_true_after() {
    let t = common::migrated().await;
    let env = common::envelope("k");
    executions::start(&t.db, &env, UnixMillis(1)).await.unwrap();
    assert!(!executions::has_succeeded(&t.db, "k").await.unwrap());
    executions::finish(
        &t.db,
        env.job_id,
        0,
        ExecutionOutcome::Succeeded,
        UnixMillis(2),
    )
    .await
    .unwrap();
    assert!(executions::has_succeeded(&t.db, "k").await.unwrap());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn delete_finished_before_keeps_running_rows() {
    let t = common::migrated().await;
    let done = common::envelope("done");
    let running = common::envelope("running");
    executions::start(&t.db, &done, UnixMillis(1))
        .await
        .unwrap();
    executions::finish(
        &t.db,
        done.job_id,
        0,
        ExecutionOutcome::SkippedDuplicate,
        UnixMillis(5),
    )
    .await
    .unwrap();
    executions::start(&t.db, &running, UnixMillis(1))
        .await
        .unwrap();
    assert_eq!(
        executions::delete_finished_before(&t.db, UnixMillis(100), 10)
            .await
            .unwrap(),
        1
    );
    assert_eq!(status_of(&t, running.job_id, 0).await.0, "running");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn finish_never_overwrites_a_succeeded_row() {
    let t = common::migrated().await;
    let env = common::envelope("k");
    executions::start(&t.db, &env, UnixMillis(1)).await.unwrap();
    executions::finish(
        &t.db,
        env.job_id,
        0,
        ExecutionOutcome::Succeeded,
        UnixMillis(2),
    )
    .await
    .unwrap();
    // A redelivery of the same envelope must not erase the success.
    executions::start(&t.db, &env, UnixMillis(3)).await.unwrap();
    executions::finish(
        &t.db,
        env.job_id,
        0,
        ExecutionOutcome::SkippedDuplicate,
        UnixMillis(4),
    )
    .await
    .unwrap();
    let dead = ExecutionOutcome::DeadLettered {
        category: "X".into(),
        message: "m".into(),
    };
    executions::finish(&t.db, env.job_id, 0, dead, UnixMillis(5))
        .await
        .unwrap();
    assert!(executions::has_succeeded(&t.db, "k").await.unwrap());
    assert_eq!(
        status_of(&t, env.job_id, 0).await,
        ("succeeded".into(), Some(2))
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn abandon_running_closes_old_running_rows_and_a_new_start_reopens_them() {
    let t = common::migrated().await;
    let orphan = common::envelope("orphan");
    let fresh = common::envelope("fresh");
    executions::start(&t.db, &orphan, UnixMillis(1))
        .await
        .unwrap();
    executions::start(&t.db, &fresh, UnixMillis(500))
        .await
        .unwrap();
    let closed = executions::abandon_running_before(&t.db, UnixMillis(100), UnixMillis(600))
        .await
        .unwrap();
    assert_eq!(closed, 1);
    assert_eq!(
        status_of(&t, orphan.job_id, 0).await,
        ("failed".into(), Some(600))
    );
    assert_eq!(status_of(&t, fresh.job_id, 0).await.0, "running");
    // The message is redelivered: the same attempt runs again and can finish normally.
    executions::start(&t.db, &orphan, UnixMillis(700))
        .await
        .unwrap();
    assert_eq!(status_of(&t, orphan.job_id, 0).await.0, "running");
    executions::finish(
        &t.db,
        orphan.job_id,
        0,
        ExecutionOutcome::Succeeded,
        UnixMillis(800),
    )
    .await
    .unwrap();
    assert!(executions::has_succeeded(&t.db, "orphan").await.unwrap());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_replayed_attempt_after_retry_records_its_success() {
    let t = common::migrated().await;
    let env = common::envelope("replay");
    executions::start(&t.db, &env, UnixMillis(1)).await.unwrap();
    let retry = ExecutionOutcome::Retry {
        category: "TransientInfra".into(),
        message: "boom".into(),
        retry_at: UnixMillis(9),
    };
    executions::finish(&t.db, env.job_id, 0, retry, UnixMillis(2))
        .await
        .unwrap();
    // Redis lost its data: the same envelope and attempt are published and run again.
    executions::start(&t.db, &env, UnixMillis(3)).await.unwrap();
    executions::finish(
        &t.db,
        env.job_id,
        0,
        ExecutionOutcome::Succeeded,
        UnixMillis(4),
    )
    .await
    .unwrap();
    assert!(executions::has_succeeded(&t.db, "replay").await.unwrap());
}
