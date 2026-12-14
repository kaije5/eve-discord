use std::path::PathBuf;
use std::time::Duration;

use super::{ConfigError, Env};

/// SQLite settings and retention policy.
#[derive(Debug)]
pub struct DatabaseSection {
    /// Path of the SQLite database file (must be on local storage).
    pub path: PathBuf,
    /// Maximum pooled connections.
    pub max_connections: u32,
    /// How long a writer waits for the database lock.
    pub busy_timeout: Duration,
    /// Days to keep high-frequency market snapshots.
    pub snapshot_retention_days: u32,
    /// Days to keep daily market history.
    pub history_retention_days: u32,
    /// Days to keep detailed job execution records.
    pub job_retention_days: u32,
    /// Days to keep alert event and notification records.
    pub event_retention_days: u32,
}

impl DatabaseSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        Ok(Self {
            path: PathBuf::from(env.opt("DATABASE", "PATH")?.unwrap_or("data/companion.db")),
            max_connections: env.positive_u32_or("DATABASE", "MAX_CONNECTIONS", 5)?,
            busy_timeout: Duration::from_millis(env.positive_or(
                "DATABASE",
                "BUSY_TIMEOUT_MS",
                5000,
            )?),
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
