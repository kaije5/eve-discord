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

use kernel::{JobEnvelope, UnixMillis};
use uuid::Uuid;

pub fn envelope(key: &str) -> JobEnvelope {
    JobEnvelope {
        job_id: Uuid::new_v4(),
        job_type: "Echo".into(),
        schema_version: 1,
        created_at: UnixMillis(1),
        scheduled_for: UnixMillis(1),
        attempt: 0,
        correlation_id: Uuid::new_v4(),
        idempotency_key: key.into(),
        payload: serde_json::json!({"n": 1}),
    }
}
