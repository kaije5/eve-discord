#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::path::PathBuf;

use platform_storage::backup::{self, BackupError};
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePoolOptions};
use sqlx::SqlitePool;
use tempfile::TempDir;

/// A SQLite database in the legacy shape (the migration history in `migrations/*.sql`), as the
/// source of a transfer or rollback. Runtime code no longer opens SQLite; this stands in for a
/// frozen snapshot.
async fn open_sqlite(path: &std::path::Path) -> SqlitePool {
    let options = SqliteConnectOptions::new()
        .filename(path)
        .create_if_missing(true)
        .journal_mode(SqliteJournalMode::Wal)
        .foreign_keys(true);
    SqlitePoolOptions::new()
        .max_connections(2)
        .connect_with(options)
        .await
        .unwrap()
}

/// A migrated database with committed rows that live only in the WAL (the pool stays open, so
/// no checkpoint has folded them into the main file).
async fn live_database(dir: &TempDir) -> (SqlitePool, PathBuf) {
    let path = dir.path().join("test.db");
    let pool = open_sqlite(&path).await;
    sqlx::migrate!("../../migrations").run(&pool).await.unwrap();
    for key in ["a", "b", "c"] {
        sqlx::query(
            "INSERT INTO outbox (event_id, event_type, queue, envelope, idempotency_key, status, \
             available_at, created_at) VALUES (?, 'Evt', 'jobs:maintenance', '{}', ?, 'pending', 1, 1)",
        )
        .bind(format!("e-{key}"))
        .bind(key)
        .execute(&pool)
        .await
        .unwrap();
    }
    sqlx::query(
        "INSERT INTO job_executions (job_id, attempt, job_type, idempotency_key, correlation_id, \
         status, started_at) VALUES ('j', 0, 'Echo', 'a', 'c', 'running', 1)",
    )
    .execute(&pool)
    .await
    .unwrap();
    (pool, path)
}

fn rows(report: &backup::VerifyReport, table: &str) -> u64 {
    report
        .rows
        .iter()
        .find(|(t, _)| t == table)
        .map_or(0, |(_, n)| *n)
}

#[tokio::test]
async fn backup_of_a_live_database_includes_wal_data_and_verifies() {
    let dir = TempDir::new().unwrap();
    let (db, path) = live_database(&dir).await;
    assert!(
        dir.path().join("test.db-wal").exists(),
        "the rows must still be in the WAL for this test to mean anything"
    );
    let out = dir.path().join("backup.db");
    let report = backup::create(&path, &out).await.unwrap();
    assert_eq!(rows(&report, "outbox"), 3);
    assert_eq!(rows(&report, "job_executions"), 1);
    assert_eq!(report.migrations_pending, 0);
    assert!(!dir.path().join("backup.db.partial").exists());
    assert!(
        !dir.path().join("backup.db-wal").exists(),
        "a backup is standalone: no sidecars"
    );
    // The source keeps working during and after.
    sqlx::query("SELECT 1").execute(&db).await.unwrap();
}

#[tokio::test]
async fn backup_refuses_to_overwrite_and_leaves_the_existing_file_alone() {
    let dir = TempDir::new().unwrap();
    let (_db, path) = live_database(&dir).await;
    let out = dir.path().join("backup.db");
    std::fs::write(&out, b"precious").unwrap();
    let err = backup::create(&path, &out).await.unwrap_err();
    assert!(matches!(err, BackupError::Exists(_)), "{err}");
    assert_eq!(std::fs::read(&out).unwrap(), b"precious");
}

#[tokio::test]
async fn an_interrupted_backup_leaves_no_usable_file_and_the_next_run_succeeds() {
    let dir = TempDir::new().unwrap();
    let (_db, path) = live_database(&dir).await;
    let out = dir.path().join("backup.db");
    // A crash mid-write left a partial file behind.
    let partial = dir.path().join("backup.db.partial");
    std::fs::write(&partial, b"half a database").unwrap();
    assert!(!out.exists(), "nothing is published until verified");
    backup::create(&path, &out).await.unwrap();
    assert!(out.exists());
    assert!(
        !partial.exists(),
        "the stale partial file is replaced and renamed away"
    );
}

#[tokio::test]
async fn backup_to_an_unwritable_place_leaves_nothing_behind() {
    let dir = TempDir::new().unwrap();
    let (_db, path) = live_database(&dir).await;
    let out = dir.path().join("no-such-dir").join("backup.db");
    assert!(backup::create(&path, &out).await.is_err());
    assert!(!out.exists());
}

#[tokio::test]
async fn corrupt_and_missing_inputs_are_rejected_without_output() {
    let dir = TempDir::new().unwrap();
    let garbage = dir.path().join("garbage.db");
    std::fs::write(
        &garbage,
        b"this is not a database at all, just text padding",
    )
    .unwrap();
    let out = dir.path().join("backup.db");
    assert!(backup::create(&garbage, &out).await.is_err());
    assert!(!out.exists());
    assert!(!dir.path().join("backup.db.partial").exists());
    assert!(matches!(
        backup::create(&dir.path().join("nope.db"), &out).await,
        Err(BackupError::Missing(_))
    ));
    assert!(backup::verify(&garbage).await.is_err());
}

#[tokio::test]
async fn a_damaged_backup_fails_verification() {
    let dir = TempDir::new().unwrap();
    let (_db, path) = live_database(&dir).await;
    let out = dir.path().join("backup.db");
    backup::create(&path, &out).await.unwrap();
    let mut bytes = std::fs::read(&out).unwrap();
    // Flip bytes in the middle of the file, past the header.
    for b in bytes.iter_mut().skip(4096).take(2048) {
        *b ^= 0xFF;
    }
    std::fs::write(&out, bytes).unwrap();
    assert!(backup::verify(&out).await.is_err());
}

#[tokio::test]
async fn a_database_from_a_newer_build_is_refused() {
    let dir = TempDir::new().unwrap();
    let (db, path) = live_database(&dir).await;
    sqlx::query(
        "INSERT INTO _sqlx_migrations (version, description, success, checksum, execution_time) \
         VALUES (9999, 'future', 1, x'00', 0)",
    )
    .execute(&db)
    .await
    .unwrap();
    let out = dir.path().join("backup.db");
    let err = backup::create(&path, &out).await.unwrap_err();
    assert!(matches!(err, BackupError::NewerSchema(9999)), "{err}");
    assert!(!out.exists());
}

#[tokio::test]
async fn restore_into_a_fresh_place_gives_a_database_the_application_can_open() {
    let dir = TempDir::new().unwrap();
    let (db, path) = live_database(&dir).await;
    let out = dir.path().join("backup.db");
    backup::create(&path, &out).await.unwrap();
    db.close().await;

    let fresh = TempDir::new().unwrap();
    let target = fresh.path().join("data").join("companion.db");
    std::fs::create_dir_all(target.parent().unwrap()).unwrap();
    let report = backup::restore(&out, &target).await.unwrap();
    assert_eq!(rows(&report, "outbox"), 3);

    use std::os::unix::fs::PermissionsExt;
    let mode = std::fs::metadata(&target).unwrap().permissions().mode() & 0o777;
    assert_eq!(mode, 0o600);
    // The restored file opens as a SQLite database with its rows and full history.
    let restored = open_sqlite(&target).await;
    let pending: i64 = sqlx::query_scalar("SELECT count(*) FROM outbox WHERE status = 'pending'")
        .fetch_one(&restored)
        .await
        .unwrap();
    assert_eq!(pending, 3);
    assert_eq!(report.migrations_pending, 0);
}

#[tokio::test]
async fn restore_refuses_a_live_target_and_stale_sidecars() {
    let dir = TempDir::new().unwrap();
    let (_db, path) = live_database(&dir).await;
    let out = dir.path().join("backup.db");
    backup::create(&path, &out).await.unwrap();

    // Onto the live database itself.
    let err = backup::restore(&out, &path).await.unwrap_err();
    assert!(matches!(err, BackupError::Exists(_)), "{err}");

    // Onto a fresh name that has leftovers from an old run.
    let other = TempDir::new().unwrap();
    let target = other.path().join("companion.db");
    std::fs::write(other.path().join("companion.db-wal"), b"stale").unwrap();
    let err = backup::restore(&out, &target).await.unwrap_err();
    assert!(matches!(err, BackupError::Sidecars(_)), "{err}");
    assert!(!target.exists());
}

#[tokio::test]
async fn restore_of_a_corrupt_backup_publishes_nothing() {
    let dir = TempDir::new().unwrap();
    let bad = dir.path().join("bad.db");
    std::fs::write(&bad, b"not a database, not a database, not a database").unwrap();
    let target = dir.path().join("companion.db");
    assert!(backup::restore(&bad, &target).await.is_err());
    assert!(!target.exists());
    assert!(!dir.path().join("companion.db.partial").exists());
}
