//! Consistent backups, integrity checks and restores of a SQLite database file.
//!
//! SQLite is no longer the runtime store (ADR 0033). These functions stay for the source side
//! of the migration: verifying a frozen snapshot before import and rolling back to it.
//!
//! A backup is `VACUUM INTO` from a read-only connection: a single consistent snapshot that
//! includes everything committed to the WAL, written as a standalone file with no `-wal` or
//! `-shm` sidecars. Nothing here stops the application. Every function works on whole files and
//! leaves either a complete, verified result or nothing: output goes to `<name>.partial`, is
//! verified, then renamed into place. No function overwrites an existing database.

use std::path::{Path, PathBuf};

use sqlx::sqlite::SqliteConnectOptions;
use sqlx::{ConnectOptions, Connection, Row};

#[derive(Debug, thiserror::Error)]
pub enum BackupError {
    #[error("the file {0} does not exist")]
    Missing(PathBuf),
    #[error("{0} already exists; refusing to overwrite it")]
    Exists(PathBuf),
    #[error("{0} has WAL or SHM files next to it; it may be a live database. Remove them only if no process uses it")]
    Sidecars(PathBuf),
    #[error("the database failed its integrity check: {0}")]
    Integrity(String),
    #[error("the database has {0} foreign key violation(s)")]
    ForeignKeys(u64),
    #[error("the database has a migration (version {0}) this build does not know; use the build that wrote it")]
    NewerSchema(i64),
    #[error("migration {0} is recorded as failed")]
    FailedMigration(i64),
    #[error("not a usable SQLite database: {0}")]
    Unreadable(String),
    #[error("file operation failed: {0}")]
    Io(String),
}

impl From<std::io::Error> for BackupError {
    fn from(e: std::io::Error) -> Self {
        Self::Io(e.to_string())
    }
}

/// What a verification found.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VerifyReport {
    /// Migrations recorded as applied.
    pub migrations_applied: u64,
    /// Migrations this build has that the database lacks (applied at the next start).
    pub migrations_pending: u64,
    /// Row counts of representative tables that exist, for the operator to compare.
    pub rows: Vec<(String, u64)>,
}

const SAMPLE_TABLES: [&str; 6] = [
    "outbox",
    "job_executions",
    "scheduled_jobs",
    "accounts_users",
    "market_alerts_alerts",
    "market_alerts_events",
];

/// Versions of the SQLite migration history (`migrations/*.sql`), which stays immutable.
#[must_use]
pub fn known_sqlite_migrations() -> Vec<i64> {
    sqlx::migrate!("../../migrations")
        .iter()
        .map(|m| m.version)
        .collect()
}

fn unreadable(e: impl std::fmt::Display) -> BackupError {
    BackupError::Unreadable(e.to_string())
}

fn sidecar(path: &Path, suffix: &str) -> PathBuf {
    let mut name = path.as_os_str().to_owned();
    name.push(suffix);
    PathBuf::from(name)
}

async fn open_read_only(path: &Path) -> Result<sqlx::SqliteConnection, BackupError> {
    SqliteConnectOptions::new()
        .filename(path)
        .read_only(true)
        .create_if_missing(false)
        .connect()
        .await
        .map_err(unreadable)
}

/// Checks a database file without changing it: integrity, foreign keys and migration history.
pub async fn verify(path: &Path) -> Result<VerifyReport, BackupError> {
    if !path.exists() {
        return Err(BackupError::Missing(path.to_owned()));
    }
    let mut conn = open_read_only(path).await?;
    let result = verify_open(&mut conn).await;
    let _ = conn.close().await;
    result
}

async fn verify_open(conn: &mut sqlx::SqliteConnection) -> Result<VerifyReport, BackupError> {
    let rows = sqlx::query("PRAGMA integrity_check")
        .fetch_all(&mut *conn)
        .await
        .map_err(unreadable)?;
    let findings: Vec<String> = rows
        .iter()
        .filter_map(|r| r.try_get::<String, _>(0).ok())
        .collect();
    if findings != ["ok"] {
        return Err(BackupError::Integrity(
            findings.into_iter().take(3).collect::<Vec<_>>().join("; "),
        ));
    }
    let violations = sqlx::query("PRAGMA foreign_key_check")
        .fetch_all(&mut *conn)
        .await
        .map_err(unreadable)?
        .len();
    if violations > 0 {
        return Err(BackupError::ForeignKeys(violations as u64));
    }
    let applied: Vec<(i64, bool)> =
        sqlx::query_as("SELECT version, success FROM _sqlx_migrations ORDER BY version")
            .fetch_all(&mut *conn)
            .await
            .map_err(unreadable)?;
    let known = known_sqlite_migrations();
    for (version, success) in &applied {
        if !success {
            return Err(BackupError::FailedMigration(*version));
        }
        if !known.contains(version) {
            return Err(BackupError::NewerSchema(*version));
        }
    }
    let mut rows = Vec::new();
    for table in SAMPLE_TABLES {
        let exists: i64 = sqlx::query_scalar(
            "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?",
        )
        .bind(table)
        .fetch_one(&mut *conn)
        .await
        .map_err(unreadable)?;
        if exists == 1 {
            let n: i64 =
                sqlx::query_scalar(sqlx::AssertSqlSafe(format!("SELECT count(*) FROM {table}")))
                    .fetch_one(&mut *conn)
                    .await
                    .map_err(unreadable)?;
            rows.push((table.to_owned(), u64::try_from(n).unwrap_or(0)));
        }
    }
    let applied_count = applied.len() as u64;
    Ok(VerifyReport {
        migrations_applied: applied_count,
        migrations_pending: (known.len() as u64).saturating_sub(applied_count),
        rows,
    })
}

/// Writes a verified, consistent copy of `source` to `dest` while the source stays in use.
/// Refuses an existing `dest`. An interrupted earlier run leaves at most `dest.partial`, which
/// is replaced.
pub async fn create(source: &Path, dest: &Path) -> Result<VerifyReport, BackupError> {
    if !source.exists() {
        return Err(BackupError::Missing(source.to_owned()));
    }
    if dest.exists() {
        return Err(BackupError::Exists(dest.to_owned()));
    }
    let partial = sidecar(dest, ".partial");
    let _ = std::fs::remove_file(&partial);
    let outcome = write_snapshot(source, &partial).await;
    let report = match outcome {
        Ok(report) => report,
        Err(error) => {
            let _ = std::fs::remove_file(&partial);
            return Err(error);
        }
    };
    if let Err(error) = publish(&partial, dest) {
        let _ = std::fs::remove_file(&partial);
        return Err(error);
    }
    Ok(report)
}

async fn write_snapshot(source: &Path, partial: &Path) -> Result<VerifyReport, BackupError> {
    let mut conn = open_read_only(source).await?;
    // VACUUM INTO takes the target as an SQL string; quote it by doubling single quotes.
    let target = partial.to_string_lossy().replace('\'', "''");
    let copied = sqlx::query(sqlx::AssertSqlSafe(format!("VACUUM INTO '{target}'")))
        .execute(&mut conn)
        .await;
    let _ = conn.close().await;
    copied.map_err(unreadable)?;
    verify(partial).await
}

fn publish(partial: &Path, dest: &Path) -> Result<(), BackupError> {
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(partial, std::fs::Permissions::from_mode(0o600))?;
    std::fs::File::open(partial)?.sync_all()?;
    if dest.exists() {
        return Err(BackupError::Exists(dest.to_owned()));
    }
    std::fs::rename(partial, dest)?;
    Ok(())
}

/// Puts a verified backup in place as the database at `target`, which must not exist and must
/// have no WAL or SHM files. Stop the application before restoring.
pub async fn restore(backup: &Path, target: &Path) -> Result<VerifyReport, BackupError> {
    let report = verify(backup).await?;
    if target.exists() {
        return Err(BackupError::Exists(target.to_owned()));
    }
    for suffix in ["-wal", "-shm"] {
        if sidecar(target, suffix).exists() {
            return Err(BackupError::Sidecars(target.to_owned()));
        }
    }
    let partial = sidecar(target, ".partial");
    let _ = std::fs::remove_file(&partial);
    let copied = std::fs::copy(backup, &partial).map_err(BackupError::from);
    let checked = match copied {
        Ok(_) => verify(&partial).await,
        Err(e) => Err(e),
    };
    match checked {
        Ok(_) => {
            if let Err(error) = publish(&partial, target) {
                let _ = std::fs::remove_file(&partial);
                return Err(error);
            }
            Ok(report)
        }
        Err(error) => {
            let _ = std::fs::remove_file(&partial);
            Err(error)
        }
    }
}
