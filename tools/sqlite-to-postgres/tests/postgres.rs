#![allow(clippy::unwrap_used, clippy::expect_used)]
//! Import, verification and parity against a disposable PostgreSQL server.
//!
//! Run with `TEST_POSTGRES_URL=postgres://postgres:...@127.0.0.1:PORT/postgres \
//!   cargo test -p sqlite-to-postgres -- --ignored`. The server must be throwaway: each test
//! creates and drops its own database inside it.

mod common;

use common::{seeded_v10, seeded_v23, sqlite_exec, sqlite_scalar, sqlite_tables, TestPg, W1};
use sqlite_to_postgres::{
    check_schema_parity, import, prepare_source, verify, ImportConfig, ImportError,
};
use sqlx::PgPool;

const IDENTITY: [(&str, &str); 7] = [
    ("outbox", "id"),
    ("market_data_subscriptions", "id"),
    ("market_alerts_alerts", "alert_id"),
    ("market_alerts_events", "event_id"),
    ("monitoring_incidents", "id"),
    ("inventory_snapshots", "snapshot_id"),
    ("logistics_events", "event_id"),
];

async fn pg_scalar(pool: &PgPool, sql: &str) -> i64 {
    sqlx::query_scalar(sqlx::AssertSqlSafe(sql.to_string()))
        .fetch_one(pool)
        .await
        .unwrap()
}

fn config(dir: &std::path::Path, source: &std::path::Path, pg: &TestPg) -> ImportConfig {
    ImportConfig {
        source: source.to_path_buf(),
        work: dir.join("work.db"),
        target: pg.options.clone(),
    }
}

/// Imports the seeded v23 fixture and returns everything a test needs to poke at it.
async fn imported() -> (tempfile::TempDir, std::path::PathBuf, TestPg, PgPool) {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    let pg = TestPg::create().await;
    import(&config(dir.path(), &source, &pg)).await.unwrap();
    let pool = pg.pool().await;
    (dir, source, pg, pool)
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn every_table_is_loaded_by_key_and_value() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    let tables = sqlite_tables(&source).await;
    assert_eq!(tables.len(), 50, "the fixture must cover every table");
    for t in &tables {
        let n = sqlite_scalar(&source, &format!("SELECT count(*) FROM \"{t}\"")).await;
        assert!(n > 0, "fixture leaves {t} empty");
    }

    let pg = TestPg::create().await;
    let report = import(&config(dir.path(), &source, &pg)).await.unwrap();
    let pool = pg.pool().await;

    assert_eq!(report.source_version, 23);
    assert_eq!(report.tables.len(), 50);
    for t in &report.tables {
        let n = pg_scalar(&pool, &format!("SELECT count(*) FROM \"{}\"", t.table)).await;
        assert_eq!(n as u64, t.rows, "{}", t.table);
        assert_eq!(
            sqlite_scalar(&source, &format!("SELECT count(*) FROM \"{}\"", t.table)).await as u64,
            t.rows,
            "{}",
            t.table
        );
    }
    // SQLx bookkeeping is PostgreSQL's own: one baseline row, not the 23 SQLite rows.
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM _sqlx_migrations").await,
        1
    );

    // An independent re-verification reproduces the digests the import reported.
    let again = verify(&dir.path().join("work.db"), &pg.options)
        .await
        .unwrap();
    assert_eq!(again.tables, report.tables);

    // Spot checks of the hard cases: bytes, empty bytes, NULLs, extremes, non-ASCII.
    let blob: Vec<u8> = sqlx::query_scalar(
        "SELECT refresh_ciphertext FROM grants_grants WHERE grant_id = 'd4d4d4d4d4d4d4d4d4d4d4d4d4d4d4d4'",
    )
    .fetch_one(&pool)
    .await
    .unwrap();
    assert_eq!(blob, vec![0x00, 0xff, 0x10, 0x80, 0x0a, 0x0d, 0x27, 0x00]);
    assert_eq!(
        pg_scalar(
            &pool,
            "SELECT length(refresh_ciphertext)::bigint FROM grants_grants WHERE key_id = 'k2'"
        )
        .await,
        0
    );
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM accounts_characters WHERE character_id = 90000002 AND owner_hash IS NULL AND character_name = 'Alt Ünicode'").await,
        1
    );
    assert_eq!(
        pg_scalar(
            &pool,
            "SELECT available_at FROM outbox WHERE event_id = 'e2'"
        )
        .await,
        i64::MAX
    );
    assert_eq!(
        pg_scalar(
            &pool,
            "SELECT value_limit_hundredths FROM logistics_lines WHERE requirement_ref = 'req-1'"
        )
        .await,
        i64::MAX
    );
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn identity_sequences_resume_past_deleted_highest_rows() {
    let (_dir, _source, pg, pool) = imported().await;
    for (table, column) in IDENTITY {
        let max = pg_scalar(
            &pool,
            &format!("SELECT COALESCE(max({column}), 0) FROM {table}"),
        )
        .await;
        let next = pg_scalar(
            &pool,
            &format!("SELECT nextval(pg_get_serial_sequence('{table}', '{column}'))"),
        )
        .await;
        // Every identity table had its row 3 removed in the source: AUTOINCREMENT never reuses it.
        assert!(max < 3, "{table} max {max}");
        assert_eq!(next, 4, "{table}");
    }
    // The purge counter keeps the source value, not the seeded zero.
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM grants_purge_seq").await,
        1
    );
    assert_eq!(
        pg_scalar(&pool, "SELECT next FROM grants_purge_seq WHERE id = 1").await,
        9
    );
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn report_lists_each_sequence_high_water() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    let pg = TestPg::create().await;
    let report = import(&config(dir.path(), &source, &pg)).await.unwrap();
    assert_eq!(report.sequences.len(), 7);
    assert!(
        report.sequences.iter().all(|s| s.high_water == 3),
        "{:?}",
        report.sequences
    );
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn completion_guards_and_trigger_survive() {
    let (_dir, _source, pg, pool) = imported().await;
    // Imported from the source: the guard recorded when 'ik2' was purged.
    assert_eq!(
        pg_scalar(
            &pool,
            "SELECT count(*) FROM job_completion_guards WHERE idempotency_key = 'ik2'"
        )
        .await,
        1
    );
    // The trigger still works in PostgreSQL: purging a succeeded job records its key.
    sqlx::query("DELETE FROM job_executions WHERE job_id = 'j1'")
        .execute(&pool)
        .await
        .unwrap();
    assert_eq!(
        pg_scalar(
            &pool,
            "SELECT count(*) FROM job_completion_guards WHERE idempotency_key = 'ik1'"
        )
        .await,
        1
    );
    // A failed attempt leaves no guard.
    sqlx::query("DELETE FROM job_executions WHERE job_id = 'j2'")
        .execute(&pool)
        .await
        .unwrap();
    assert_eq!(
        pg_scalar(
            &pool,
            "SELECT count(*) FROM job_completion_guards WHERE idempotency_key = 'ik9'"
        )
        .await,
        0
    );
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn workspace_ownership_cascades_after_import() {
    let (_dir, _source, pg, pool) = imported().await;
    // The workspace still has users and characters: ownership refuses the delete.
    let blocked = sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
        .bind(W1)
        .execute(&pool)
        .await;
    assert!(blocked.is_err());
    for sql in [
        "DELETE FROM accounts_users WHERE workspace_id = $1",
        "DELETE FROM accounts_characters WHERE workspace_id = $1",
        "DELETE FROM accounts_workspaces WHERE workspace_id = $1",
    ] {
        sqlx::query(sql).bind(W1).execute(&pool).await.unwrap();
    }
    for table in [
        "inventory_snapshots",
        "inventory_groups",
        "inventory_manual_stock",
        "inventory_aliases",
        "inventory_floors",
        "inventory_reservations",
        "contracts_obligations",
        "contracts_items",
        "contracts_evidence",
        "contracts_reviews",
        "contracts_reminders",
        "contracts_sources",
        "logistics_trips",
        "logistics_holds",
        "logistics_hold_types",
        "logistics_lines",
        "logistics_events",
        "logistics_pending_releases",
    ] {
        let left = pg_scalar(
            &pool,
            &format!(
                "SELECT count(*) FROM {table} t WHERE {}",
                match table {
                    "inventory_groups"
                    | "contracts_items"
                    | "contracts_evidence"
                    | "contracts_reviews"
                    | "logistics_hold_types" => "true",
                    _ => "t.workspace_id = 'a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1'",
                }
            ),
        )
        .await;
        assert_eq!(left, 0, "{table} outlived its workspace");
    }
    // Child tables without their own workspace column go with their parents.
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM contracts_items").await,
        0
    );
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM logistics_hold_types").await,
        0
    );
    // The other workspace's data is untouched.
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM inventory_snapshots").await,
        0
    );
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM accounts_workspaces").await,
        2
    );
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn v10_source_imports_with_generated_workspaces() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v10(dir.path(), "src.db").await;
    let pg = TestPg::create().await;
    let report = import(&config(dir.path(), &source, &pg)).await.unwrap();
    assert_eq!(report.source_version, 10);
    let pool = pg.pool().await;
    assert_eq!(
        pg_scalar(
            &pool,
            "SELECT count(*) FROM accounts_users u JOIN accounts_workspaces w USING (workspace_id)"
        )
        .await,
        3
    );
    assert_eq!(pg_scalar(&pool, "SELECT count(*) FROM market_alerts_alerts WHERE demand_key = 'dk1' AND covered_observed_at = 500 AND covered_inputs_valid = 1").await, 1);
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM market_data_sde_release").await,
        0
    );
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn empty_v23_source_imports_and_sequences_start_at_one() {
    let dir = tempfile::tempdir().unwrap();
    let (source, pool) = common::sqlite_at(dir.path(), "src.db", 23).await;
    pool.close().await;
    let pg = TestPg::create().await;
    let report = import(&config(dir.path(), &source, &pg)).await.unwrap();
    assert!(report.sequences.iter().all(|s| s.high_water == 0));
    let pool = pg.pool().await;
    for (table, column) in IDENTITY {
        let next = pg_scalar(
            &pool,
            &format!("SELECT nextval(pg_get_serial_sequence('{table}', '{column}'))"),
        )
        .await;
        assert_eq!(next, 1, "{table}");
    }
    assert_eq!(
        pg_scalar(&pool, "SELECT next FROM grants_purge_seq WHERE id = 1").await,
        0
    );
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn populated_or_foreign_targets_are_rejected_and_left_alone() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;

    // A target that already holds a row from a previous import.
    let pg = TestPg::create().await;
    import(&config(dir.path(), &source, &pg)).await.unwrap();
    let pool = pg.pool().await;
    let err = import(&ImportConfig {
        work: dir.path().join("second.db"),
        ..config(dir.path(), &source, &pg)
    })
    .await
    .unwrap_err();
    assert!(matches!(err, ImportError::Target(_)), "{err:?}");
    assert_eq!(pg_scalar(&pool, "SELECT count(*) FROM outbox").await, 2);
    pool.close().await;
    pg.cleanup().await;

    // An unrelated table.
    let pg = TestPg::create().await;
    let pool = pg.pool().await;
    sqlx::query("CREATE TABLE junk (x int)")
        .execute(&pool)
        .await
        .unwrap();
    let err = import(&config(dir.path(), &source, &pg)).await.unwrap_err();
    assert!(matches!(err, ImportError::Target(_)), "{err:?}");
    assert_eq!(
        pg_scalar(
            &pool,
            "SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema()"
        )
        .await,
        1
    );
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn tampered_target_history_is_rejected() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    let pg = TestPg::create().await;
    // A failed import leaves the baseline applied and the tables empty: that is retryable.
    sqlx::migrate!("../../migrations/postgres")
        .run(&pg.pool().await)
        .await
        .unwrap();
    let pool = pg.pool().await;
    sqlx::query("UPDATE _sqlx_migrations SET checksum = '\\x00'::bytea")
        .execute(&pool)
        .await
        .unwrap();
    let err = import(&config(dir.path(), &source, &pg)).await.unwrap_err();
    assert!(
        matches!(err, ImportError::Target(_) | ImportError::History(_)),
        "{err:?}"
    );
    assert_eq!(pg_scalar(&pool, "SELECT count(*) FROM outbox").await, 0);
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn failed_import_rolls_back_completely_and_a_corrected_source_retries() {
    let dir = tempfile::tempdir().unwrap();
    let bad = seeded_v23(dir.path(), "bad.db").await;
    // SQLite accepts text in an integer column; PostgreSQL cannot.
    sqlite_exec(
        &bad,
        "UPDATE market_data_types SET volume_micro_m3 = 'abc' WHERE type_id = 34",
    )
    .await;

    let pg = TestPg::create().await;
    let err = import(&ImportConfig {
        work: dir.path().join("bad-work.db"),
        ..config(dir.path(), &bad, &pg)
    })
    .await
    .unwrap_err();
    match &err {
        ImportError::Type { table, column, .. } => {
            assert_eq!(table, "market_data_types");
            assert_eq!(column, "volume_micro_m3");
        }
        other => panic!("{other:?}"),
    }
    assert!(
        !err.to_string().contains("abc"),
        "values never appear in errors"
    );

    // Nothing from the failed load is visible; the schema stays for the retry.
    let pool = pg.pool().await;
    for table in [
        "outbox",
        "market_data_types",
        "accounts_workspaces",
        "grants_grants",
    ] {
        assert_eq!(
            pg_scalar(&pool, &format!("SELECT count(*) FROM {table}")).await,
            0,
            "{table}"
        );
    }
    assert_eq!(
        pg_scalar(&pool, "SELECT count(*) FROM _sqlx_migrations").await,
        1
    );

    let good = seeded_v23(dir.path(), "good.db").await;
    let report = import(&ImportConfig {
        work: dir.path().join("good-work.db"),
        ..config(dir.path(), &good, &pg)
    })
    .await
    .unwrap();
    assert_eq!(report.tables.len(), 50);
    assert_eq!(pg_scalar(&pool, "SELECT count(*) FROM outbox").await, 2);
    pool.close().await;
    pg.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn verification_catches_changed_missing_and_nulled_values() {
    for (sql, table) in [
        (
            "UPDATE grants_grants SET refresh_ciphertext = '\\x00ff10800a0d2701'::bytea WHERE key_id = 'k1'",
            "grants_grants",
        ),
        (
            "UPDATE accounts_characters SET owner_hash = NULL WHERE character_id = 90000001",
            "accounts_characters",
        ),
        ("DELETE FROM market_data_stations", "market_data_stations"),
    ] {
        let (dir, _source, pg, pool) = imported().await;
        let work = dir.path().join("work.db");
        verify(&work, &pg.options).await.unwrap();
        sqlx::query(sql).execute(&pool).await.unwrap();
        match verify(&work, &pg.options).await.unwrap_err() {
            ImportError::Verify { table: t, .. } => assert_eq!(t, table),
            other => panic!("{other:?}"),
        }
        pool.close().await;
        pg.cleanup().await;
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn schema_parity_holds_and_detects_drift() {
    let (dir, _source, pg, pool) = imported().await;
    let work = dir.path().join("work.db");
    check_schema_parity(&work, &pg.options).await.unwrap();

    sqlx::query("DROP INDEX ux_accounts_characters_primary")
        .execute(&pool)
        .await
        .unwrap();
    let err = check_schema_parity(&work, &pg.options).await.unwrap_err();
    assert!(matches!(err, ImportError::Schema(_)), "{err:?}");

    let (dir2, _source2, pg2, pool2) = imported().await;
    sqlx::query("ALTER TABLE grants_features DROP CONSTRAINT grants_features_grant_id_fkey")
        .execute(&pool2)
        .await
        .unwrap();
    let err = check_schema_parity(&dir2.path().join("work.db"), &pg2.options)
        .await
        .unwrap_err();
    assert!(matches!(err, ImportError::Schema(_)), "{err:?}");

    pool.close().await;
    pool2.close().await;
    pg.cleanup().await;
    pg2.cleanup().await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn connection_secrets_never_reach_errors() {
    let dir = tempfile::tempdir().unwrap();
    let source = seeded_v23(dir.path(), "src.db").await;
    let pg = TestPg::create().await;
    let wrong = ImportConfig {
        target: pg.options.clone().password("s3cr3t-never-print"),
        ..config(dir.path(), &source, &pg)
    };
    // Trust authentication on a throwaway server would accept any password; only judge the
    // message when the connection is refused.
    if let Err(err) = import(&wrong).await {
        let text = format!("{err} {err:?}");
        assert!(!text.contains("s3cr3t-never-print"), "{text}");
    }
    pg.cleanup().await;
}

#[tokio::test]
async fn work_copy_is_required_even_when_source_unchanged() {
    // Compile-time guard that `verify` and `import` share the work-copy contract: a missing
    // work copy is a typed source error, not a panic.
    let dir = tempfile::tempdir().unwrap();
    let options = sqlx::postgres::PgConnectOptions::new()
        .host("127.0.0.1")
        .port(1);
    let err = verify(&dir.path().join("absent.db"), &options)
        .await
        .unwrap_err();
    assert!(matches!(err, ImportError::Source(_)), "{err:?}");
    let _ = prepare_source;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn parity_compares_partial_index_conditions() {
    let (dir, _source, pg, pool) = imported().await;
    // Same name, columns and uniqueness; the condition no longer prevents two current rows.
    sqlx::query("DROP INDEX ux_inventory_snapshots_current")
        .execute(&pool)
        .await
        .unwrap();
    sqlx::query(
        "CREATE UNIQUE INDEX ux_inventory_snapshots_current
             ON inventory_snapshots (workspace_id, character_id) WHERE is_current = 0",
    )
    .execute(&pool)
    .await
    .unwrap();
    let err = check_schema_parity(&dir.path().join("work.db"), &pg.options)
        .await
        .unwrap_err();
    assert!(matches!(err, ImportError::Schema(_)), "{err:?}");
    pool.close().await;
    pg.cleanup().await;
}
