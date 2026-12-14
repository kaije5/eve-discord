use std::time::Duration;

use super::{ConfigError, Env};

/// Worker runtime limits.
#[derive(Debug)]
pub struct WorkersSection {
    /// Maximum jobs executing at once across all worker types.
    pub global_concurrency: u32,
    /// Default execution timeout for one job.
    pub execution_timeout: Duration,
    /// Default maximum attempts before a job is dead-lettered.
    pub max_attempts: u32,
    /// How often the scheduler looks for due work.
    pub scheduler_interval: Duration,
}

impl WorkersSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        Ok(Self {
            global_concurrency: env.positive_u32_or("WORKERS", "GLOBAL_CONCURRENCY", 16)?,
            execution_timeout: env.secs_or("WORKERS", "EXECUTION_TIMEOUT_SECS", 60)?,
            max_attempts: env.positive_u32_or("WORKERS", "MAX_ATTEMPTS", 5)?,
            scheduler_interval: env.secs_or("WORKERS", "SCHEDULER_INTERVAL_SECS", 5)?,
        })
    }
}
