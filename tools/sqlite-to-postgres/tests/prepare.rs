#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Source preparation: private copy, history validation, upgrade and backfill checks.
//! SQLite only; these tests need no PostgreSQL service.

mod common;

use common::{seeded_v10, seeded_v23, sqlite_at, sqlite_exec, sqlite_scalar};
use sqlite_to_postgres::{prepare_source, ImportError, SOURCE_VERSION};

#[tokio::test]
async fn v10_source_is_upgraded_in_a_private_copy_and_backfill_is_checked() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v10(dir.path(), "src.db").await;
    let before = std::fs::read(&source).unwrap();

    let prepared = prepare_source(&source, &dir.path().join("work.db"))
        .await
        .unwrap();

    assert_eq!(prepared.source_version, 10);
    assert_eq!(prepared.source_sha256.len(), 64);
    // The original is never touched.
    assert_eq!(std::fs::read(&source).unwrap(), before);
    assert_eq!(
        sqlite_scalar(&source, "SELECT max(version) FROM _sqlx_migrations").await,
        10
    );
    let w = &prepared.work_path;
    assert_eq!(
        sqlite_scalar(w, "SELECT max(version) FROM _sqlx_migrations").await,
        SOURCE_VERSION
    );
    // v11: one workspace per user, characters follow their user.
    assert_eq!(
        sqlite_scalar(w, "SELECT count(*) FROM accounts_workspaces").await,
        3
    );
    assert_eq!(
        sqlite_scalar(
            w,
            "SELECT count(*) FROM accounts_characters c JOIN accounts_users u
               ON u.workspace_id = c.workspace_id WHERE
               (c.character_id IN (90000001, 90000002) AND u.discord_user_id = 111)
            OR (c.character_id = 90000003 AND u.discord_user_id = 222)"
        )
        .await,
        3
    );
    // v15: evaluated alerts keep their observed time, unevaluated ones get no invented proof.
    assert_eq!(
        sqlite_scalar(
            w,
            "SELECT count(*) FROM market_alerts_alerts WHERE demand_key = 'dk1'
               AND covered_observed_at = 500 AND covered_inputs_valid = 1
               AND covered_baseline_revision IS NULL"
        )
        .await,
        1
    );
    assert_eq!(
        sqlite_scalar(
            w,
            "SELECT count(*) FROM market_alerts_alerts WHERE demand_key = 'dk2'
               AND covered_observed_at IS NULL AND covered_inputs_valid IS NULL"
        )
        .await,
        1
    );
    // v18: the catalog release is cleared so the next sync imports volumes.
    assert_eq!(
        sqlite_scalar(w, "SELECT count(*) FROM market_data_sde_release").await,
        0
    );
}

#[tokio::test]
async fn retry_reuses_the_upgraded_copy_and_its_workspace_ids() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v10(dir.path(), "src.db").await;
    let work = dir.path().join("work.db");
    let ids = "SELECT group_concat(workspace_id) FROM
               (SELECT workspace_id FROM accounts_workspaces ORDER BY workspace_id)";
    let text = |p: std::path::PathBuf| async move {
        let pool = common::sqlite_pool(&p).await;
        let s: String = sqlx::query_scalar(ids).fetch_one(&pool).await.unwrap();
        pool.close().await;
        s
    };

    let first = prepare_source(&source, &work).await.unwrap();
    let a = text(first.work_path.clone()).await;
    let second = prepare_source(&source, &work).await.unwrap();
    let b = text(second.work_path.clone()).await;
    assert_eq!(a, b, "retry must not regenerate workspace ids");
    assert_eq!(first.source_sha256, second.source_sha256);

    let other = prepare_source(&source, &dir.path().join("other.db"))
        .await
        .unwrap();
    assert_ne!(a, text(other.work_path).await, "a fresh copy draws new ids");
}

#[tokio::test]
async fn retained_copy_from_a_different_source_is_refused() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    let work = dir.path().join("work.db");
    prepare_source(&source, &work).await.unwrap();

    sqlite_exec(&source, "UPDATE outbox SET attempts = attempts + 1").await;
    let err = prepare_source(&source, &work).await.unwrap_err();
    assert!(matches!(err, ImportError::WorkCopy(_)), "{err:?}");
}

#[tokio::test]
async fn v23_source_passes_unchanged() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    let before = std::fs::read(&source).unwrap();
    let prepared = prepare_source(&source, &dir.path().join("work.db"))
        .await
        .unwrap();
    assert_eq!(prepared.source_version, 23);
    assert_eq!(std::fs::read(&source).unwrap(), before);
    assert_eq!(
        sqlite_scalar(&prepared.work_path, "SELECT count(*) FROM outbox").await,
        2
    );
}

#[tokio::test]
async fn empty_file_is_treated_as_version_zero_and_fully_migrated() {
    let dir = tempfile::tempdir().unwrap();
    let (source, pool) = sqlite_at(dir.path(), "src.db", 0).await;
    pool.close().await;
    let prepared = prepare_source(&source, &dir.path().join("work.db"))
        .await
        .unwrap();
    assert_eq!(prepared.source_version, 0);
    assert_eq!(
        sqlite_scalar(
            &prepared.work_path,
            "SELECT max(version) FROM _sqlx_migrations"
        )
        .await,
        SOURCE_VERSION
    );
}

#[tokio::test]
async fn unknown_future_version_is_rejected() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    sqlite_exec(
        &source,
        "INSERT INTO _sqlx_migrations (version, description, success, checksum, execution_time)
         VALUES (24, 'future', 1, x'00', 0)",
    )
    .await;
    let err = prepare_source(&source, &dir.path().join("work.db"))
        .await
        .unwrap_err();
    assert!(matches!(err, ImportError::History(_)), "{err:?}");
    assert!(!dir.path().join("work.db").exists(), "no copy is retained");
}

#[tokio::test]
async fn tampered_checksum_is_rejected() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    sqlite_exec(
        &source,
        "UPDATE _sqlx_migrations SET checksum = x'00' WHERE version = 5",
    )
    .await;
    let err = prepare_source(&source, &dir.path().join("work.db"))
        .await
        .unwrap_err();
    assert!(matches!(err, ImportError::History(_)), "{err:?}");
}

#[tokio::test]
async fn half_applied_migration_is_rejected() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    sqlite_exec(
        &source,
        "UPDATE _sqlx_migrations SET success = 0 WHERE version = 23",
    )
    .await;
    let err = prepare_source(&source, &dir.path().join("work.db"))
        .await
        .unwrap_err();
    assert!(matches!(err, ImportError::History(_)), "{err:?}");
}

#[tokio::test]
async fn missing_garbage_and_live_wal_sources_are_rejected() {
    let dir = tempfile::tempdir().unwrap();
    let work = dir.path().join("work.db");

    let err = prepare_source(&dir.path().join("none.db"), &work)
        .await
        .unwrap_err();
    assert!(matches!(err, ImportError::Source(_)), "{err:?}");

    let garbage = dir.path().join("garbage.db");
    std::fs::write(&garbage, b"this is not a database file at all, just text").unwrap();
    let err = prepare_source(&garbage, &work).await.unwrap_err();
    assert!(matches!(err, ImportError::Source(_)), "{err:?}");

    // A WAL sidecar means the file is not a complete snapshot.
    let source = seeded_v23(dir.path(), "wal.db").await;
    std::fs::write(dir.path().join("wal.db-wal"), b"pending frames").unwrap();
    let err = prepare_source(&source, &work).await.unwrap_err();
    assert!(matches!(err, ImportError::Source(_)), "{err:?}");

    let err = prepare_source(&source, &source).await.unwrap_err();
    assert!(
        matches!(err, ImportError::Source(_)),
        "work must differ: {err:?}"
    );
}

#[tokio::test]
async fn rows_that_break_foreign_keys_are_rejected() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    sqlite_exec(
        &source,
        "PRAGMA foreign_keys = OFF;
         INSERT INTO market_data_snapshots (subscription_id, observed_at, fetched_at,
                 order_count, levels_stored) VALUES (999, 1, 1, 0, 0);",
    )
    .await;
    let err = prepare_source(&source, &dir.path().join("work.db"))
        .await
        .unwrap_err();
    assert!(matches!(err, ImportError::SourceData(_)), "{err:?}");
}

#[tokio::test]
async fn work_companion_files_cannot_be_the_source() {
    let dir = tempfile::tempdir().unwrap();
    let work = dir.path().join("work.db");
    for suffix in [".partial", ".source-record"] {
        let source = seeded_v23(dir.path(), &format!("work.db{suffix}")).await;
        let before = std::fs::read(&source).unwrap();
        let err = prepare_source(&source, &work).await.unwrap_err();
        assert!(matches!(err, ImportError::Source(_)), "{suffix}: {err:?}");
        assert_eq!(
            std::fs::read(&source).unwrap(),
            before,
            "{suffix} untouched"
        );
        assert!(!work.exists());
    }
}
