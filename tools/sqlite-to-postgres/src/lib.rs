//! SQLite to PostgreSQL transfer for ADR 0033. Offline tool: never linked into the companion.
//!
//! Flow of [`import`]:
//! 1. [`prepare_source`]: private copy, history and checksum validation, upgrade, backfill checks.
//! 2. Target must be empty, or hold only the baseline with every table empty (a retry).
//! 3. One transaction: structural parity, parents-before-children load, per-table content
//!    digests compared against SQLite, identity sequences restored, then commit.
//!
//! Nothing here reads or prints row values in messages; reports carry counts and digests.

mod error;
mod model;
mod source;
mod transfer;

use std::collections::BTreeSet;
use std::path::{Path, PathBuf};

pub use error::ImportError;
use model::{check_ident, diff, load_order, pg_model, quote, sqlite_model, SchemaModel};
pub use source::prepare_source;
use sqlx::migrate::Migrator;
use sqlx::postgres::{PgConnectOptions, PgPoolOptions};
use sqlx::{AssertSqlSafe, PgConnection, PgPool, Row, SqlitePool};
use transfer::{
    load_table, pg_digest, pg_sequence_position, restore_sequence, sqlite_digest, sqlite_high_water,
};

static POSTGRES_MIGRATIONS: Migrator = sqlx::migrate!("../../migrations/postgres");

/// Highest SQLite migration this build can import.
pub const SOURCE_VERSION: i64 = 23;

/// A source that has been copied, upgraded to the shipped history and checked.
#[derive(Debug)]
pub struct PreparedSource {
    pub work_path: PathBuf,
    pub source_sha256: String,
    /// Version the source was at before the private copy was upgraded.
    pub source_version: i64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TableReport {
    pub table: String,
    pub rows: u64,
    /// SHA-256 over every row's typed values in primary-key order.
    pub digest: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SequenceReport {
    pub table: String,
    pub column: String,
    pub high_water: i64,
}

#[derive(Debug)]
pub struct Report {
    pub source_sha256: String,
    pub source_version: i64,
    /// In load order: parents before children.
    pub tables: Vec<TableReport>,
    pub sequences: Vec<SequenceReport>,
}

pub struct ImportConfig {
    pub source: PathBuf,
    pub work: PathBuf,
    pub target: PgConnectOptions,
}

async fn connect(target: &PgConnectOptions) -> Result<PgPool, ImportError> {
    Ok(PgPoolOptions::new()
        .max_connections(2)
        .acquire_timeout(std::time::Duration::from_secs(15))
        .connect_with(target.clone())
        .await?)
}

#[derive(Debug, PartialEq, Eq)]
enum TargetState {
    /// No tables at all.
    Empty,
    /// The expected migration history and no data beyond the seeded singleton rows.
    MigratedEmpty,
}

fn target_err(msg: impl Into<String>) -> ImportError {
    ImportError::Target(msg.into())
}

async fn inspect_target(
    conn: &mut PgConnection,
    expected_tables: &BTreeSet<String>,
) -> Result<TargetState, ImportError> {
    let present: BTreeSet<String> = sqlx::query_scalar::<_, String>(
        "SELECT table_name::text FROM information_schema.tables
          WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'",
    )
    .fetch_all(&mut *conn)
    .await?
    .into_iter()
    .collect();
    if present.is_empty() {
        return Ok(TargetState::Empty);
    }
    let mut expected = expected_tables.clone();
    expected.insert("_sqlx_migrations".into());
    if present != expected {
        return Err(target_err(
            "the target holds tables other than an unmodified baseline; use an empty database",
        ));
    }

    let history =
        sqlx::query("SELECT version, checksum, success FROM _sqlx_migrations ORDER BY version")
            .fetch_all(&mut *conn)
            .await?;
    let applied: Vec<(i64, Vec<u8>, bool)> = history
        .iter()
        .map(|r| Ok((r.try_get(0)?, r.try_get(1)?, r.try_get(2)?)))
        .collect::<Result<_, sqlx::Error>>()?;
    let shipped: Vec<(i64, Vec<u8>, bool)> = POSTGRES_MIGRATIONS
        .iter()
        .map(|m| (m.version, m.checksum.to_vec(), true))
        .collect();
    if applied != shipped {
        return Err(target_err(
            "the target's migration history differs from this build (version, checksum or completion)",
        ));
    }

    for table in expected_tables {
        check_ident(table)?;
        let sql = format!("SELECT count(*) FROM {}", quote(table));
        let n: i64 = sqlx::query_scalar(AssertSqlSafe(sql))
            .fetch_one(&mut *conn)
            .await?;
        // The baseline seeds one counter row; everything else must be empty.
        let allowed = i64::from(table == "grants_purge_seq");
        if n > allowed {
            return Err(target_err(format!(
                "the target already holds data in {table}"
            )));
        }
    }
    let seed: Vec<(i64, i64)> = sqlx::query("SELECT id, next FROM grants_purge_seq")
        .fetch_all(&mut *conn)
        .await?
        .iter()
        .map(|r| Ok((r.try_get(0)?, r.try_get(1)?)))
        .collect::<Result<_, sqlx::Error>>()?;
    if seed != [(1, 0)] {
        return Err(target_err("the seeded purge counter was modified"));
    }
    Ok(TargetState::MigratedEmpty)
}

fn parity_error(differences: &[String]) -> ImportError {
    let shown: Vec<&str> = differences.iter().take(10).map(String::as_str).collect();
    ImportError::Schema(format!(
        "{} difference(s): {}{}",
        differences.len(),
        shown.join("; "),
        if differences.len() > 10 { "; ..." } else { "" }
    ))
}

async fn check_parity(
    sqlite: &SqlitePool,
    conn: &mut PgConnection,
) -> Result<SchemaModel, ImportError> {
    let s = sqlite_model(sqlite).await?;
    let p = pg_model(conn).await?;
    let differences = diff(&s, &p);
    if differences.is_empty() {
        Ok(s)
    } else {
        Err(parity_error(&differences))
    }
}

/// Imports a SQLite snapshot into an empty PostgreSQL database and proves the copy.
pub async fn import(config: &ImportConfig) -> Result<Report, ImportError> {
    let prepared = prepare_source(&config.source, &config.work).await?;
    let sqlite = source::open_work(&prepared.work_path).await?;
    let result = async {
        let pool = connect(&config.target).await?;
        let result = import_into(&sqlite, &prepared, &pool).await;
        pool.close().await;
        result
    }
    .await;
    sqlite.close().await;
    result
}

async fn import_into(
    sqlite: &SqlitePool,
    prepared: &PreparedSource,
    pool: &PgPool,
) -> Result<Report, ImportError> {
    let source_model = sqlite_model(sqlite).await?;
    let expected: BTreeSet<String> = source_model.tables.keys().cloned().collect();

    // Decide before touching anything: a populated target is never migrated or written.
    let state = {
        let mut conn = pool.acquire().await?;
        inspect_target(&mut conn, &expected).await?
    };
    if state == TargetState::Empty {
        POSTGRES_MIGRATIONS.run(pool).await?;
    }

    let mut tx = pool.begin().await?;
    // Re-check inside the transaction that will write.
    if inspect_target(&mut tx, &expected).await? != TargetState::MigratedEmpty {
        return Err(target_err("the baseline was not applied"));
    }
    let model = check_parity(sqlite, &mut tx).await?;
    let order = load_order(&model)?;

    // The baseline's seeded counter is replaced by the source's value.
    sqlx::query("DELETE FROM grants_purge_seq")
        .execute(&mut *tx)
        .await?;

    let mut loaded = Vec::with_capacity(order.len());
    for name in &order {
        let table = &model.tables[name];
        let rows = load_table(sqlite, &mut tx, table).await?;
        loaded.push((name.clone(), rows));
    }

    // Prove every table by value before anything becomes visible.
    let mut tables = Vec::with_capacity(order.len());
    for (name, rows) in &loaded {
        let table = &model.tables[name];
        let expected = sqlite_digest(sqlite, table).await?;
        let actual = pg_digest(&mut tx, table).await?;
        if expected != actual || expected.rows != *rows {
            return Err(ImportError::Verify {
                table: name.clone(),
                detail: format!(
                    "{} source rows, {} loaded, {} read back; content differs",
                    expected.rows, rows, actual.rows
                ),
            });
        }
        tables.push(expected);
    }
    if !tables
        .iter()
        .any(|t| t.table == "grants_purge_seq" && t.rows == 1)
    {
        return Err(ImportError::SourceData(
            "grants_purge_seq must hold exactly one row".into(),
        ));
    }

    let mut sequences = Vec::new();
    for (table, column) in &model.identity {
        let high_water = sqlite_high_water(sqlite, table, column).await?;
        sequences.push(restore_sequence(&mut tx, table, column, high_water).await?);
    }
    tx.commit().await?;

    Ok(Report {
        source_sha256: prepared.source_sha256.clone(),
        source_version: prepared.source_version,
        tables,
        sequences,
    })
}

/// Re-reads both sides and compares structure, every table by value, and the sequences.
/// Use it on the frozen import, before writes resume: later writes are differences.
pub async fn verify(work: &Path, target: &PgConnectOptions) -> Result<Report, ImportError> {
    let sqlite = source::open_work(work).await?;
    let (source_sha256, source_version) = match source::read_record(work) {
        Ok(record) => record,
        Err(e) => {
            sqlite.close().await;
            return Err(e);
        }
    };
    let result = async {
        let pool = connect(target).await?;
        let result = verify_pool(&sqlite, &pool, source_sha256, source_version).await;
        pool.close().await;
        result
    }
    .await;
    sqlite.close().await;
    result
}

async fn verify_pool(
    sqlite: &SqlitePool,
    pool: &PgPool,
    source_sha256: String,
    source_version: i64,
) -> Result<Report, ImportError> {
    let mut conn = pool.acquire().await?;
    let model = check_parity(sqlite, &mut conn).await?;
    let mut tables = Vec::new();
    for name in load_order(&model)? {
        let table = &model.tables[&name];
        let expected = sqlite_digest(sqlite, table).await?;
        let actual = pg_digest(&mut conn, table).await?;
        if expected != actual {
            return Err(ImportError::Verify {
                table: name,
                detail: format!(
                    "{} source rows, {} in PostgreSQL; content differs",
                    expected.rows, actual.rows
                ),
            });
        }
        tables.push(expected);
    }
    let mut sequences = Vec::new();
    for (table, column) in &model.identity {
        let high_water = sqlite_high_water(sqlite, table, column).await?;
        let position = pg_sequence_position(&mut conn, table, column).await?;
        if position < high_water {
            return Err(ImportError::Verify {
                table: table.clone(),
                detail: format!(
                    "identity sequence for {column} is behind the source high-water mark"
                ),
            });
        }
        sequences.push(SequenceReport {
            table: table.clone(),
            column: column.clone(),
            high_water,
        });
    }
    Ok(Report {
        source_sha256,
        source_version,
        tables,
        sequences,
    })
}

/// Structural comparison only: tables, columns, keys, indexes, identity columns, triggers.
pub async fn check_schema_parity(
    work: &Path,
    target: &PgConnectOptions,
) -> Result<(), ImportError> {
    let sqlite = source::open_work(work).await?;
    let result = async {
        let pool = connect(target).await?;
        let result = async {
            let mut conn = pool.acquire().await?;
            check_parity(&sqlite, &mut conn).await.map(|_| ())
        }
        .await;
        pool.close().await;
        result
    }
    .await;
    sqlite.close().await;
    result
}
