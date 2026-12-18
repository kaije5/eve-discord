#![allow(dead_code, clippy::unwrap_used, clippy::expect_used)]
//! Synthetic SQLite sources and disposable PostgreSQL databases for the transfer tests.

use std::path::{Path, PathBuf};
use std::str::FromStr;

use sqlx::postgres::{PgConnectOptions, PgPool, PgPoolOptions};
use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePool, SqlitePoolOptions};

pub const SEED: &str = include_str!("../fixtures/v23_seed.sql");
pub const W1: &str = "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1";

pub async fn sqlite_pool(path: &Path) -> SqlitePool {
    // Rollback journal: the fixture is a single self-contained file, like a verified snapshot.
    let options = SqliteConnectOptions::new()
        .filename(path)
        .create_if_missing(true)
        .journal_mode(SqliteJournalMode::Delete)
        .foreign_keys(true);
    SqlitePoolOptions::new()
        .max_connections(1)
        .connect_with(options)
        .await
        .unwrap()
}

/// A SQLite file migrated to `version` (0 = empty file, no history table).
pub async fn sqlite_at(dir: &Path, name: &str, version: i64) -> (PathBuf, SqlitePool) {
    let path = dir.join(name);
    let pool = sqlite_pool(&path).await;
    if version > 0 {
        sqlx::migrate!("../../migrations")
            .run_to(version, &pool)
            .await
            .unwrap();
    }
    (path, pool)
}

/// Version 23 with a synthetic row in every application table.
pub async fn seeded_v23(dir: &Path, name: &str) -> PathBuf {
    let (path, pool) = sqlite_at(dir, name, 23).await;
    sqlx::raw_sql(SEED).execute(&pool).await.unwrap();
    pool.close().await;
    path
}

pub async fn sqlite_scalar(path: &Path, sql: &str) -> i64 {
    let pool = sqlite_pool(path).await;
    let n: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(sql.to_string()))
        .fetch_one(&pool)
        .await
        .unwrap();
    pool.close().await;
    n
}

pub async fn sqlite_exec(path: &Path, sql: &str) {
    let pool = sqlite_pool(path).await;
    sqlx::raw_sql(sqlx::AssertSqlSafe(sql.to_string()))
        .execute(&pool)
        .await
        .unwrap();
    pool.close().await;
}

/// A version 10 source: users and characters before workspaces, alerts that have been
/// evaluated, and a stored catalog release.
pub async fn seeded_v10(dir: &Path, name: &str) -> PathBuf {
    let (path, pool) = sqlite_at(dir, name, 10).await;
    sqlx::raw_sql(
        "INSERT INTO accounts_users (discord_user_id, created_at, consent_at, delivery_state)
             VALUES (111, 10, 20, 'ok'), (222, 11, NULL, 'unknown'), (333, 12, NULL, 'unknown');
         INSERT INTO accounts_characters (character_id, discord_user_id, character_name,
                 is_primary, linked_at) VALUES
             (90000001, 111, 'One', 1, 100), (90000002, 111, 'Two', 0, 101),
             (90000003, 222, 'Three', 1, 102);
         INSERT INTO market_alerts_alerts (demand_key, owner_id, region_id, type_id, scope,
                 location_id, side, kind, direction, price_threshold, percent_threshold,
                 window_days, repeat, cooldown_ms, hysteresis, status, phase, version,
                 last_observed_at, last_evaluated_at, last_trigger_at, created_at, updated_at)
             VALUES
             ('dk1', 111, 1, 34, 'region', NULL, 'sell', 'price', 'below', 1000, NULL, NULL, 1,
                 0, '0', 'active', 'armed', 0, 500, 500, NULL, 100, 100),
             ('dk2', 111, 1, 34, 'region', NULL, 'buy', 'price', 'above', 10, NULL, NULL, 0,
                 0, '0', 'active', 'unknown', 0, NULL, NULL, NULL, 100, 100);
         INSERT INTO market_data_sde_release (id, release_id, fingerprint, imported_at)
             VALUES (1, 'rel', 'fp', 5);",
    )
    .execute(&pool)
    .await
    .unwrap();
    pool.close().await;
    path
}

/// A disposable PostgreSQL database inside the service named by `TEST_POSTGRES_URL`
/// (a superuser URL for a throwaway server). Never point it at a real database.
pub struct TestPg {
    admin: PgPool,
    name: String,
    pub options: PgConnectOptions,
}

impl TestPg {
    pub async fn create() -> TestPg {
        let url = std::env::var("TEST_POSTGRES_URL")
            .expect("TEST_POSTGRES_URL must name a disposable PostgreSQL server");
        let base = PgConnectOptions::from_str(&url).unwrap();
        let admin = PgPoolOptions::new()
            .max_connections(2)
            .connect_with(base.clone())
            .await
            .unwrap();
        let name = format!("t_{}", uuid::Uuid::new_v4().simple());
        sqlx::query(sqlx::AssertSqlSafe(format!("CREATE DATABASE {name}")))
            .execute(&admin)
            .await
            .unwrap();
        let options = base.database(&name);
        TestPg {
            admin,
            name,
            options,
        }
    }

    pub async fn pool(&self) -> PgPool {
        PgPoolOptions::new()
            .max_connections(2)
            .connect_with(self.options.clone())
            .await
            .unwrap()
    }

    pub async fn cleanup(self) {
        sqlx::query(sqlx::AssertSqlSafe(format!(
            "DROP DATABASE {} WITH (FORCE)",
            self.name
        )))
        .execute(&self.admin)
        .await
        .unwrap();
        self.admin.close().await;
    }
}

/// Every application table (not bookkeeping) in the migrated SQLite file.
pub async fn sqlite_tables(path: &Path) -> Vec<String> {
    let pool = sqlite_pool(path).await;
    let names: Vec<String> = sqlx::query_scalar(
        "SELECT name FROM sqlite_master WHERE type = 'table'
           AND name NOT LIKE 'sqlite_%' AND name <> '_sqlx_migrations' ORDER BY name",
    )
    .fetch_all(&pool)
    .await
    .unwrap();
    pool.close().await;
    names
}
