use std::fmt;
use std::time::Duration;

use secrecy::SecretString;

/// Settings for every `platform-jobs` service. The app maps its configuration onto this.
#[derive(Clone)]
pub struct JobsConfig {
    /// Redis URL, which may embed a password. Redacted in `Debug`.
    pub redis_url: SecretString,
    pub key_namespace: String,
    pub stream_max_len: u64,
    pub lease_ttl: Duration,
    /// A pending message idle longer than this is reclaimed by another consumer.
    pub reclaim_idle: Duration,
    pub global_concurrency: u32,
    pub default_timeout: Duration,
    pub default_max_attempts: u32,
    pub retry_base: Duration,
    pub retry_max: Duration,
    pub outbox_batch: u32,
    pub outbox_poll_interval: Duration,
    pub scheduler_interval: Duration,
    /// Streams holding at least this many outstanding entries stop receiving new work.
    pub backpressure_limit: u64,
    /// How far back the Redis-loss reconcile looks for published-but-unfinished outbox rows.
    pub job_retention: Duration,
}

impl fmt::Debug for JobsConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("JobsConfig")
            .field("redis_url", &"[redacted]")
            .field("key_namespace", &self.key_namespace)
            .field("stream_max_len", &self.stream_max_len)
            .field("lease_ttl", &self.lease_ttl)
            .field("reclaim_idle", &self.reclaim_idle)
            .field("global_concurrency", &self.global_concurrency)
            .finish_non_exhaustive()
    }
}
