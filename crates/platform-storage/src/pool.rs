use std::path::PathBuf;
use std::time::Duration;

use sqlx::sqlite::{SqliteConnectOptions, SqliteJournalMode, SqlitePoolOptions, SqliteSynchronous};
use sqlx::SqlitePool;

use crate::StorageError;

/// SQLite settings.
#[derive(Debug, Clone)]
pub struct StorageConfig {
    pub path: PathBuf,
    pub max_connections: u32,
    pub busy_timeout: Duration,
}

/// The shared SQLite pool. Only this crate imports `sqlx`.
#[derive(Debug, Clone)]
pub struct Database {
    pool: SqlitePool,
}

impl Database {
    /// Opens the database, creating the file and its parent directory when missing.
    pub async fn connect(config: &StorageConfig) -> Result<Database, StorageError> {
        if let Some(parent) = config.path.parent().filter(|p| !p.as_os_str().is_empty()) {
            std::fs::create_dir_all(parent)
                .map_err(|e| StorageError::Open(format!("cannot create directory: {e}")))?;
        }
        let options = SqliteConnectOptions::new()
            .filename(&config.path)
            .create_if_missing(true)
            .journal_mode(SqliteJournalMode::Wal)
            .synchronous(SqliteSynchronous::Normal)
            .foreign_keys(true)
            .busy_timeout(config.busy_timeout);
        let pool = SqlitePoolOptions::new()
            .max_connections(config.max_connections)
            .connect_with(options)
            .await
            .map_err(|e| StorageError::Open(e.to_string()))?;
        Ok(Database { pool })
    }

    #[must_use]
    pub fn pool(&self) -> &SqlitePool {
        &self.pool
    }

    /// Applies the shared migration history in `migrations/`.
    pub async fn migrate(&self) -> Result<(), StorageError> {
        sqlx::migrate!("../../migrations")
            .run(&self.pool)
            .await
            .map_err(|e| StorageError::Migrate(e.to_string()))
    }

    /// Starts a `BEGIN IMMEDIATE` transaction, so a read-then-write cannot fail with
    /// `SQLITE_BUSY_SNAPSHOT` after a concurrent writer commits. Keep it short and never hold it
    /// across a network call.
    pub async fn begin(&self) -> Result<crate::Tx<'static>, StorageError> {
        Ok(self.pool.begin_with("BEGIN IMMEDIATE").await?)
    }

    /// Readiness check: the database answers and the migration history is present.
    pub async fn ping(&self) -> Result<(), StorageError> {
        let applied: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM _sqlx_migrations")
            .fetch_one(&self.pool)
            .await?;
        if applied == 0 {
            return Err(StorageError::Migrate("no migrations applied".into()));
        }
        Ok(())
    }

    pub async fn close(&self) {
        self.pool.close().await;
    }
}
