#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use platform_storage::testing::TestDb;
use platform_storage::{Database, StorageError};

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn migrate_on_fresh_database_creates_the_baseline_tables() {
    let t = common::migrated().await;
    let tables: i64 = sqlx::query_scalar(
        "SELECT count(*) FROM information_schema.tables \
         WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name <> '_sqlx_migrations'",
    )
    .fetch_one(t.db.pool())
    .await
    .unwrap();
    // The baseline holds 50 tables (SQLite migrations 1 to 23); later migrations only add more.
    assert!(
        tables >= 50,
        "the baseline reproduces SQLite migrations 1 to 23, found {tables} tables"
    );
    for table in ["outbox", "job_executions", "scheduled_jobs"] {
        let n: i64 = sqlx::query_scalar(
            "SELECT count(*) FROM information_schema.tables WHERE table_name = $1",
        )
        .bind(table)
        .fetch_one(t.db.pool())
        .await
        .unwrap();
        assert_eq!(n, 1, "{table}");
    }
}

#[test]
fn the_postgres_history_starts_at_one_and_only_grows() {
    let known = Database::known_migrations();
    assert_eq!(known.first(), Some(&1));
    assert!(known.windows(2).all(|w| w[0] < w[1]), "{known:?}");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn migrate_twice_is_a_no_op() {
    let t = common::migrated().await;
    t.db.migrate().await.unwrap();
    let applied: i64 = sqlx::query_scalar("SELECT count(*) FROM _sqlx_migrations")
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    let known = i64::try_from(Database::known_migrations().len()).unwrap();
    assert_eq!(applied, known);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_processes_migrating_at_once_leave_one_consistent_history() {
    let t = TestDb::empty().await;
    let other = t.another().await;
    let (a, b) = tokio::join!(t.db.migrate(), other.migrate());
    a.unwrap();
    b.unwrap();
    t.db.ping().await.unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn migrate_refuses_a_changed_migration_and_failure_text_has_no_sql() {
    let t = common::migrated().await;
    sqlx::query("UPDATE _sqlx_migrations SET checksum = '\\x01' WHERE version = 1")
        .execute(t.db.pool())
        .await
        .unwrap();
    let error = t.db.migrate().await.unwrap_err();
    assert!(matches!(error, StorageError::Migrate(_)));
    assert!(!error.to_string().to_lowercase().contains("create table"));
}

async fn insert_execution(t: &TestDb, job_id: &str, status: &str) -> Result<(), StorageError> {
    sqlx::query(
        "INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, status, started_at) \
         VALUES ($1, 0, 'T', 'same-key', 'c', $2, 1)",
    )
    .bind(job_id)
    .bind(status)
    .execute(t.db.pool())
    .await?;
    Ok(())
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
