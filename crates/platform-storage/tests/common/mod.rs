#![allow(dead_code)]
use std::time::Duration;

use platform_storage::{Database, StorageConfig};
use tempfile::TempDir;

pub struct TestDb {
    pub db: Database,
    _dir: TempDir,
}

pub fn config(dir: &TempDir) -> StorageConfig {
    StorageConfig {
        path: dir.path().join("test.db"),
        max_connections: 4,
        busy_timeout: Duration::from_secs(5),
    }
}

/// A fresh, migrated database in a temp directory.
pub async fn migrated() -> TestDb {
    let dir = TempDir::new().unwrap();
    let db = Database::connect(&config(&dir)).await.unwrap();
    db.migrate().await.unwrap();
    TestDb { db, _dir: dir }
}
