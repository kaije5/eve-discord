#![allow(dead_code)]
//! Shared setup. Tests that use `migrated()` need `TEST_POSTGRES_URL` and are `#[ignore]`d;
//! run them with `cargo test -p platform-storage -- --include-ignored`.

pub use platform_storage::testing::TestDb;

/// A fresh database with the migration history applied, private to the calling test.
pub async fn migrated() -> TestDb {
    TestDb::migrated().await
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
