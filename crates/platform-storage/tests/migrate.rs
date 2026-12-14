#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use platform_storage::StorageError;
use sqlx::Row;

#[tokio::test]
async fn migrate_on_fresh_database_creates_all_tables() {
    let t = common::migrated().await;
    for table in ["outbox", "job_executions", "scheduled_jobs"] {
        let n: i64 =
            sqlx::query("SELECT count(*) FROM sqlite_master WHERE type='table' AND name = ?")
                .bind(table)
                .fetch_one(t.db.pool())
                .await
                .unwrap()
                .get(0);
        assert_eq!(n, 1, "{table}");
    }
}

#[tokio::test]
async fn migrate_twice_is_a_no_op() {
    let t = common::migrated().await;
    t.db.migrate().await.unwrap();
}

async fn insert_execution(
    t: &common::TestDb,
    job_id: &str,
    status: &str,
) -> Result<(), StorageError> {
    sqlx::query(
        "INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at) \
         VALUES (?, 0, 'T', 'same-key', 'c', ?, 1)",
    )
    .bind(job_id)
    .bind(status)
    .execute(t.db.pool())
    .await?;
    Ok(())
}

#[tokio::test]
async fn success_unique_index_rejects_second_success_for_same_key() {
    let t = common::migrated().await;
    insert_execution(&t, "j1", "succeeded").await.unwrap();
    insert_execution(&t, "j2", "failed").await.unwrap();
    assert!(matches!(
        insert_execution(&t, "j3", "succeeded").await,
        Err(StorageError::Conflict)
    ));
}

#[tokio::test]
async fn outbox_status_check_rejects_unknown_value() {
    let t = common::migrated().await;
    let r = sqlx::query(
        "INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, available_at, created_at) \
         VALUES ('e', 't', 'q', '{}', 'k', 'bogus', 1, 1)",
    )
    .execute(t.db.pool())
    .await;
    assert!(r.is_err());
}
