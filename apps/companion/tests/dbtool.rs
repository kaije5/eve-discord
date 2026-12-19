#![allow(clippy::unwrap_used, clippy::expect_used)]

use companion::dbtool;
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePoolOptions};
use tempfile::TempDir;

fn args(parts: &[&str]) -> Vec<String> {
    parts.iter().map(|s| (*s).to_owned()).collect()
}

#[tokio::test]
async fn backup_verify_and_restore_round_trip_through_the_commands() {
    let dir = TempDir::new().unwrap();
    let source = dir.path().join("companion.db");
    // The source is a legacy SQLite file: the runtime store is PostgreSQL, but these commands
    // still verify and restore the frozen snapshot a rollback depends on.
    let db = SqlitePoolOptions::new()
        .max_connections(2)
        .connect_with(
            SqliteConnectOptions::new()
                .filename(&source)
                .create_if_missing(true)
                .journal_mode(SqliteJournalMode::Wal)
                .foreign_keys(true),
        )
        .await
        .unwrap();
    sqlx::migrate!("../../migrations").run(&db).await.unwrap();
    let backup = dir.path().join("b.db");
    let restored = dir.path().join("r.db");
    let (s, b, r) = (
        source.to_str().unwrap(),
        backup.to_str().unwrap(),
        restored.to_str().unwrap(),
    );

    let out = dbtool::run(&args(&["backup", s, b])).await.unwrap();
    let applied = format!(
        "migrations applied: {}",
        platform_storage::backup::known_sqlite_migrations().len()
    );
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
