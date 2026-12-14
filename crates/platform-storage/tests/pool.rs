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
