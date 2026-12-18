use std::str::FromStr;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use observability::PromText;
use secrecy::{ExposeSecret, SecretString};
use sqlx::postgres::{PgConnectOptions, PgPoolOptions};
use sqlx::{PgPool, Row};

use crate::StorageError;

/// Longest a scrape waits for the server-side lock statistics.
const SERVER_READ_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(2);

/// PostgreSQL settings. The URL carries the password: it is a secret, never printed, and the
/// errors this crate returns never repeat it.
#[derive(Debug, Clone)]
pub struct StorageConfig {
    pub url: SecretString,
    pub max_connections: u32,
    /// How long a caller waits for a pooled connection, and the limit for opening one.
    pub acquire_timeout: Duration,
    /// Server-side limit per statement. A runaway query is cancelled, not left running.
    pub statement_timeout: Duration,
    /// Server-side limit for waiting on a row lock. Expiry surfaces as
    /// [`StorageError::Retryable`].
    pub lock_timeout: Duration,
    /// Server-side limit for a transaction that sits open without running a statement, so a
    /// stuck caller cannot hold row locks.
    pub idle_in_transaction_timeout: Duration,
}

impl StorageConfig {
    /// Conservative defaults for `url`.
    #[must_use]
    pub fn new(url: SecretString) -> Self {
        Self {
            url,
            max_connections: 10,
            acquire_timeout: Duration::from_secs(5),
            statement_timeout: Duration::from_secs(30),
            lock_timeout: Duration::from_secs(5),
            idle_in_transaction_timeout: Duration::from_secs(30),
        }
    }

    fn options(&self) -> Result<PgConnectOptions, StorageError> {
        let options = PgConnectOptions::from_str(self.url.expose_secret())
            .map_err(|_| StorageError::Open("database URL is invalid".into()))?;
        Ok(options.application_name("eve-companion").options([
            ("statement_timeout", millis(self.statement_timeout)),
            ("lock_timeout", millis(self.lock_timeout)),
            (
                "idle_in_transaction_session_timeout",
                millis(self.idle_in_transaction_timeout),
            ),
        ]))
    }
}

fn millis(d: Duration) -> String {
    d.as_millis().max(1).to_string()
}

#[derive(Debug, Default)]
struct Counters {
    retries: AtomicU64,
    serialization_failures: AtomicU64,
    deadlocks: AtomicU64,
    lock_timeouts: AtomicU64,
}

/// What the server reports about lock contention right now.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct LockStats {
    /// Sessions of this database waiting for a lock at this moment.
    pub waiting: u64,
    /// Deadlocks the server has resolved in this database since its statistics reset.
    pub deadlocks: u64,
}

/// The shared PostgreSQL pool. Only this crate imports `sqlx` in application code.
#[derive(Debug, Clone)]
pub struct Database {
    pool: PgPool,
    /// Time to check out a connection and open a transaction.
    acquire_wait: Arc<observability::Histogram>,
    counters: Arc<Counters>,
}

impl Database {
    /// Opens a pool. Returns once one connection works, so a wrong URL, password or database
    /// fails at startup with a message that names neither.
    pub async fn connect(config: &StorageConfig) -> Result<Database, StorageError> {
        let options = config.options()?;
        let pool = PgPoolOptions::new()
            .max_connections(config.max_connections)
            .acquire_timeout(config.acquire_timeout)
            .connect_with(options)
            .await
            .map_err(|e| StorageError::from_connect(&e))?;
        Ok(Database {
            pool,
            acquire_wait: Arc::new(observability::Histogram::standard()),
            counters: Arc::new(Counters::default()),
        })
    }

    #[must_use]
    pub fn pool(&self) -> &PgPool {
        &self.pool
    }

    /// Versions of every migration this build ships.
    #[must_use]
    pub fn known_migrations() -> Vec<i64> {
        migrator().iter().map(|m| m.version).collect()
    }

    /// Applies the PostgreSQL migration history in `migrations/postgres/`. Two processes that
    /// migrate at once are serialized by SQLx's advisory lock.
    pub async fn migrate(&self) -> Result<(), StorageError> {
        migrator()
            .run(&self.pool)
            .await
            .map_err(|_| StorageError::Migrate("could not apply the migration history".into()))
    }

    /// Starts a transaction at the default `READ COMMITTED` level. Lock the parent row
    /// (`SELECT ... FOR UPDATE`) before reading rows that depend on it. Keep it short and never
    /// hold it across a network call.
    pub async fn begin(&self) -> Result<crate::Tx<'static>, StorageError> {
        let started = Instant::now();
        let tx = self.pool.begin().await;
        self.acquire_wait.observe(started.elapsed());
        Ok(tx?)
    }

    /// Starts a `SERIALIZABLE` transaction. It can fail with [`StorageError::Retryable`] on
    /// commit as well as on any statement; run it through [`crate::retry_transaction`].
    pub async fn begin_serializable(&self) -> Result<crate::Tx<'static>, StorageError> {
        let mut tx = self.begin().await?;
        sqlx::query("SET TRANSACTION ISOLATION LEVEL SERIALIZABLE")
            .execute(&mut *tx)
            .await?;
        Ok(tx)
    }

    /// How long callers waited for a connection and `BEGIN` (the pool-pressure signal behind
    /// `db_acquire_duration_seconds`).
    #[must_use]
    pub fn acquire_wait(&self) -> &observability::Histogram {
        &self.acquire_wait
    }

    /// Counts a rolled-back transaction by cause. [`crate::retry_transaction`] calls this; a
    /// caller that classifies errors itself may too.
    pub fn note_error(&self, error: &StorageError) {
        use crate::RetryReason::{Deadlock, LockTimeout, SerializationFailure};
        let counter = match error {
            StorageError::Retryable(SerializationFailure) => &self.counters.serialization_failures,
            StorageError::Retryable(Deadlock) => &self.counters.deadlocks,
            StorageError::Retryable(LockTimeout) => &self.counters.lock_timeouts,
            _ => return,
        };
        counter.fetch_add(1, Ordering::Relaxed);
    }

    pub(crate) fn note_retry(&self) {
        self.counters.retries.fetch_add(1, Ordering::Relaxed);
    }

    /// Sessions waiting on a lock, and deadlocks resolved, as the server sees them.
    pub async fn lock_stats(&self) -> Result<LockStats, StorageError> {
        let row = sqlx::query(
            "SELECT \
               (SELECT count(*) FROM pg_stat_activity \
                 WHERE datname = current_database() AND wait_event_type = 'Lock') AS waiting, \
               COALESCE((SELECT deadlocks FROM pg_stat_database \
                 WHERE datname = current_database()), 0) AS deadlocks",
        )
        .fetch_one(&self.pool)
        .await?;
        let waiting: i64 = row.try_get("waiting")?;
        let deadlocks: i64 = row.try_get("deadlocks")?;
        Ok(LockStats {
            waiting: u64::try_from(waiting).unwrap_or(0),
            deadlocks: u64::try_from(deadlocks).unwrap_or(0),
        })
    }

    /// Adds the pool and lock metrics to a Prometheus exposition. Server-side lock statistics
    /// are left out when the query fails.
    pub async fn render_metrics(&self, out: &mut PromText) {
        let size = u64::from(self.pool.size());
        let idle = u64::try_from(self.pool.num_idle()).unwrap_or(0);
        let max = u64::from(self.pool.options().get_max_connections());
        out.gauge_labelled(
            "db_pool_connections",
            "Pooled database connections by state.",
            &[
                (&[("state", "idle")], idle),
                (&[("state", "in_use")], size.saturating_sub(idle)),
            ],
        );
        out.gauge(
            "db_pool_max_connections",
            "Configured size limit of the database pool.",
            max,
        );
        out.histogram(
            "db_acquire_duration_seconds",
            "Time to check out a connection and begin a transaction.",
            &self.acquire_wait,
        );
        out.counter_labelled(
            "db_transaction_rollbacks_total",
            "Transactions rolled back by a concurrent change, by cause.",
            &[
                (
                    &[("cause", "serialization_failure")],
                    self.counters.serialization_failures.load(Ordering::Relaxed),
                ),
                (
                    &[("cause", "deadlock")],
                    self.counters.deadlocks.load(Ordering::Relaxed),
                ),
                (
                    &[("cause", "lock_timeout")],
                    self.counters.lock_timeouts.load(Ordering::Relaxed),
                ),
            ],
        );
        out.counter(
            "db_transaction_retries_total",
            "Transactions run again after a retryable failure.",
            self.counters.retries.load(Ordering::Relaxed),
        );
        // The server read must not hold up a scrape when the pool is full or the server is slow:
        // leave these two out and return the local counters.
        if let Ok(Ok(stats)) = tokio::time::timeout(SERVER_READ_TIMEOUT, self.lock_stats()).await {
            out.gauge(
                "db_lock_waiting_sessions",
                "Database sessions waiting for a lock at scrape time.",
                stats.waiting,
            );
            out.counter(
                "db_deadlocks_total",
                "Deadlocks the server resolved in this database.",
                stats.deadlocks,
            );
        }
    }

    /// Readiness check: the database answers and its migration history is exactly the one this
    /// build expects. A missing, failed, altered or newer migration is not ready.
    pub async fn ping(&self) -> Result<(), StorageError> {
        let applied: Vec<(i64, bool, Vec<u8>)> = sqlx::query_as(
            "SELECT version, success, checksum FROM _sqlx_migrations ORDER BY version",
        )
        .fetch_all(&self.pool)
        .await
        .map_err(|_| StorageError::Migrate("migration history is not readable".into()))?;
        check_history(&applied)
    }

    pub async fn close(&self) {
        self.pool.close().await;
    }
}

fn migrator() -> sqlx::migrate::Migrator {
    sqlx::migrate!("../../migrations/postgres")
}

/// Compares the recorded history with the embedded one.
fn check_history(applied: &[(i64, bool, Vec<u8>)]) -> Result<(), StorageError> {
    let migrator = migrator();
    for (version, success, checksum) in applied {
        let Some(known) = migrator.iter().find(|m| m.version == *version) else {
            return Err(StorageError::Migrate(format!(
                "database has migration {version} that this build does not know"
            )));
        };
        if !success {
            return Err(StorageError::Migrate(format!(
                "migration {version} is recorded as failed"
            )));
        }
        if known.checksum.as_ref() != checksum.as_slice() {
            return Err(StorageError::Migrate(format!(
                "migration {version} differs from the one this build ships"
            )));
        }
    }
    if let Some(missing) = migrator
        .iter()
        .find(|m| !applied.iter().any(|(v, _, _)| *v == m.version))
    {
        return Err(StorageError::Migrate(format!(
            "migration {} has not been applied",
            missing.version
        )));
    }
    Ok(())
}
