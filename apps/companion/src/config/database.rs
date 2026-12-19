use std::time::Duration;

use secrecy::{ExposeSecret, SecretString};

use super::{ConfigError, Env};

/// PostgreSQL connection settings and retention policy.
#[derive(Debug)]
pub struct DatabaseSection {
    /// `postgres://` URL, including the password. Redacted in `Debug`, never logged.
    pub url: SecretString,
    /// Maximum pooled connections.
    pub max_connections: u32,
    /// How long a caller waits for a pooled connection.
    pub acquire_timeout: Duration,
    /// Server-side limit for one statement.
    pub statement_timeout: Duration,
    /// Server-side limit for waiting on a row lock.
    pub lock_timeout: Duration,
    /// Server-side limit for a transaction left open without a statement.
    pub idle_in_transaction_timeout: Duration,
    /// Days to keep high-frequency market snapshots.
    pub snapshot_retention_days: u32,
    /// Days to keep daily market history.
    pub history_retention_days: u32,
    /// Days to keep detailed job execution records.
    pub job_retention_days: u32,
    /// Days to keep alert event and notification records.
    pub event_retention_days: u32,
}

fn validate_url(raw: &str) -> Result<(), &'static str> {
    const EXPECTED: &str =
        "expected a postgres:// or postgresql:// URL with a host and a database name";
    let parsed = url::Url::parse(raw).map_err(|_| EXPECTED)?;
    let scheme_ok = matches!(parsed.scheme(), "postgres" | "postgresql");
    let host_ok = parsed.host_str().is_some_and(|host| !host.is_empty());
    let database_ok = !parsed.path().trim_start_matches('/').is_empty();
    if scheme_ok && host_ok && database_ok {
        Ok(())
    } else {
        Err(EXPECTED)
    }
}

impl DatabaseSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let url = env.secret("DATABASE", "URL")?;
        validate_url(url.expose_secret())
            .map_err(|reason| ConfigError::invalid(Env::key("DATABASE", "URL"), reason))?;
        let ms = |name, default| -> Result<Duration, ConfigError> {
            Ok(Duration::from_millis(
                env.positive_or("DATABASE", name, default)?,
            ))
        };
        Ok(Self {
            url,
            max_connections: env.positive_u32_or("DATABASE", "MAX_CONNECTIONS", 10)?,
            acquire_timeout: ms("ACQUIRE_TIMEOUT_MS", 5_000)?,
            statement_timeout: ms("STATEMENT_TIMEOUT_MS", 30_000)?,
            lock_timeout: ms("LOCK_TIMEOUT_MS", 5_000)?,
            idle_in_transaction_timeout: ms("IDLE_IN_TRANSACTION_TIMEOUT_MS", 30_000)?,
            snapshot_retention_days: env.positive_u32_or(
                "DATABASE",
                "SNAPSHOT_RETENTION_DAYS",
                30,
            )?,
            history_retention_days: env.positive_u32_or(
                "DATABASE",
                "HISTORY_RETENTION_DAYS",
                365,
            )?,
            job_retention_days: env.positive_u32_or("DATABASE", "JOB_RETENTION_DAYS", 14)?,
            event_retention_days: env.positive_u32_or("DATABASE", "EVENT_RETENTION_DAYS", 90)?,
        })
    }
}
