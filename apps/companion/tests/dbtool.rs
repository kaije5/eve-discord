#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::time::Duration;

use companion::dbtool;
use platform_storage::{Database, StorageConfig};
use tempfile::TempDir;

fn args(parts: &[&str]) -> Vec<String> {
    parts.iter().map(|s| (*s).to_owned()).collect()
}

#[tokio::test]
async fn backup_verify_and_restore_round_trip_through_the_commands() {
    let dir = TempDir::new().unwrap();
    let source = dir.path().join("companion.db");
    let db = Database::connect(&StorageConfig {
        path: source.clone(),
        max_connections: 2,
        busy_timeout: Duration::from_secs(5),
    })
    .await
    .unwrap();
    db.migrate().await.unwrap();
    let backup = dir.path().join("b.db");
    let restored = dir.path().join("r.db");
    let (s, b, r) = (
        source.to_str().unwrap(),
        backup.to_str().unwrap(),
        restored.to_str().unwrap(),
    );

    let out = dbtool::run(&args(&["backup", s, b])).await.unwrap();
    let applied = format!("migrations applied: {}", Database::known_migrations().len());
    assert!(out.contains(&applied), "{out}");
    assert!(dbtool::run(&args(&["verify", b]))
        .await
        .unwrap()
        .contains("is sound"));
    assert!(dbtool::run(&args(&["restore", b, r])).await.is_ok());
    // A second restore onto the same path is refused.
    let err = dbtool::run(&args(&["restore", b, r])).await.unwrap_err();
    assert!(err.contains("refusing to overwrite"), "{err}");
    // Wrong arguments print the usage.
    let err = dbtool::run(&args(&["backup", s])).await.unwrap_err();
    assert!(err.contains("usage:"), "{err}");
}
