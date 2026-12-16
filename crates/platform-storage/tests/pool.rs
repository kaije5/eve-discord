#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use platform_storage::{Database, StorageConfig};
use sqlx::Row;
use tempfile::TempDir;

#[tokio::test]
async fn connect_enables_wal_and_foreign_keys() {
    let dir = TempDir::new().unwrap();
    let db = Database::connect(&common::config(&dir)).await.unwrap();
    let mode: String = sqlx::query("PRAGMA journal_mode")
        .fetch_one(db.pool())
        .await
        .unwrap()
        .get(0);
    assert_eq!(mode, "wal");
    let fk: i64 = sqlx::query("PRAGMA foreign_keys")
        .fetch_one(db.pool())
        .await
        .unwrap()
        .get(0);
    assert_eq!(fk, 1);
}

#[tokio::test]
async fn connect_creates_missing_parent_directory() {
    let dir = TempDir::new().unwrap();
    let config = StorageConfig {
        path: dir.path().join("a/b/c.db"),
        ..common::config(&dir)
    };
    Database::connect(&config).await.unwrap();
    assert!(dir.path().join("a/b/c.db").exists());
}

const INSERT_SCHEDULE: &str = "INSERT INTO scheduled_jobs (schedule_key, queue, job_type, schema_version, payload, next_run_at, updated_at) VALUES (?, 'jobs:maintenance', 'T', 1, '{}', 1, 1)";

#[tokio::test]
async fn transactions_begin_immediate_so_read_then_write_survives_a_concurrent_writer() {
    let t = common::migrated().await;
    let mut tx = t.db.begin().await.unwrap();
    let _: (i64,) = sqlx::query_as("SELECT count(*) FROM outbox")
        .fetch_one(&mut *tx)
        .await
        .unwrap();
    let other_db = t.db.clone();
    let other = tokio::spawn(async move {
        sqlx::query(INSERT_SCHEDULE)
            .bind("other")
            .execute(other_db.pool())
            .await
            .map(|_| ())
    });
    tokio::time::sleep(std::time::Duration::from_millis(150)).await;
    let result = sqlx::query(INSERT_SCHEDULE)
        .bind("mine")
        .execute(&mut *tx)
        .await;
    assert!(
        result.is_ok(),
        "read-then-write in a transaction failed: {result:?}"
    );
    tx.commit().await.unwrap();
    other.await.unwrap().unwrap();
}

#[tokio::test]
async fn ping_fails_before_migration_and_passes_after() {
    let dir = TempDir::new().unwrap();
    let db = Database::connect(&common::config(&dir)).await.unwrap();
    assert!(db.ping().await.is_err());
    db.migrate().await.unwrap();
    db.ping().await.unwrap();
}

#[tokio::test]
async fn begin_records_write_lock_wait() {
    let dir = TempDir::new().unwrap();
    let db = Database::connect(&common::config(&dir)).await.unwrap();
    db.migrate().await.unwrap();
    assert_eq!(db.write_wait().count(), 0);
    db.begin().await.unwrap().commit().await.unwrap();
    assert_eq!(db.write_wait().count(), 1);
}
