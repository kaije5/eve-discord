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
    /// First retry delay; doubles per attempt.
    pub retry_base: Duration,
    /// Upper bound for any retry delay.
    pub retry_max: Duration,
    /// A pending message idle this long is reclaimed. Must exceed `execution_timeout`.
    pub reclaim_idle: Duration,
    /// Outbox rows published per dispatcher pass.
    pub outbox_batch_size: u32,
    /// Dispatcher polling interval.
    pub outbox_poll_interval: Duration,
    /// Streams with this many outstanding entries stop receiving new scheduled work.
    pub backpressure_limit: u64,
}

impl WorkersSection {
    pub(super) fn load(env: &Env) -> Result<Self, ConfigError> {
        let execution_timeout = env.secs_or("WORKERS", "EXECUTION_TIMEOUT_SECS", 60)?;
        let retry_base = env.secs_or("WORKERS", "RETRY_BASE_SECS", 5)?;
        let retry_max = env.secs_or("WORKERS", "RETRY_MAX_SECS", 600)?;
        let reclaim_idle = env.secs_or("WORKERS", "RECLAIM_IDLE_SECS", 120)?;
        if retry_base > retry_max {
            return Err(ConfigError::invalid(
                Env::key("WORKERS", "RETRY_BASE_SECS"),
                "must not exceed RETRY_MAX_SECS",
            ));
        }
        if reclaim_idle <= execution_timeout {
            return Err(ConfigError::invalid(
                Env::key("WORKERS", "RECLAIM_IDLE_SECS"),
                "must be greater than EXECUTION_TIMEOUT_SECS, or running jobs would be reclaimed",
            ));
        }
        Ok(Self {
            global_concurrency: env.positive_u32_or("WORKERS", "GLOBAL_CONCURRENCY", 16)?,
            execution_timeout,
            max_attempts: env.positive_u32_or("WORKERS", "MAX_ATTEMPTS", 5)?,
            scheduler_interval: env.secs_or("WORKERS", "SCHEDULER_INTERVAL_SECS", 5)?,
            retry_base,
            retry_max,
            reclaim_idle,
            outbox_batch_size: env.positive_u32_or("WORKERS", "OUTBOX_BATCH_SIZE", 100)?,
            outbox_poll_interval: Duration::from_millis(env.positive_or(
                "WORKERS",
                "OUTBOX_POLL_INTERVAL_MS",
                500,
            )?),
            backpressure_limit: env.positive_or("WORKERS", "BACKPRESSURE_LIMIT", 5_000)?,
        })
    }
}
