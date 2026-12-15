#![allow(dead_code, clippy::unwrap_used, clippy::expect_used)]
pub mod harness;

use std::time::Duration;

use kernel::{JobEnvelope, UnixMillis};
use platform_jobs::{JobsConfig, Keys, RedisPool};
use secrecy::SecretString;
use uuid::Uuid;

pub struct TestRedis {
    pub cfg: JobsConfig,
    pub keys: Keys,
    pub pool: RedisPool,
}

pub fn redis_url() -> String {
    std::env::var("REDIS_URL").expect("REDIS_URL must be set; see docs/development/testing.md")
}

pub fn test_config(url: &str) -> JobsConfig {
    JobsConfig {
        redis_url: SecretString::from(url.to_owned()),
        key_namespace: format!("test-{}", Uuid::new_v4()),
        stream_max_len: 10_000,
        lease_ttl: Duration::from_secs(30),
        reclaim_idle: Duration::ZERO,
        global_concurrency: 4,
        default_timeout: Duration::from_secs(5),
        default_max_attempts: 3,
        retry_base: Duration::from_secs(5),
        retry_max: Duration::from_secs(600),
        outbox_batch: 100,
        outbox_poll_interval: Duration::from_millis(50),
        scheduler_interval: Duration::from_millis(50),
        backpressure_limit: 5_000,
        job_retention: Duration::from_secs(14 * 86_400),
    }
}

pub async fn test_redis() -> TestRedis {
    let cfg = test_config(&redis_url());
    let keys = Keys::new(&cfg.key_namespace).unwrap();
    let pool = RedisPool::connect(&cfg).await.unwrap();
    TestRedis { cfg, keys, pool }
}

impl TestRedis {
    /// Deletes every key in this test's namespace.
    pub async fn cleanup(self) {
        let mut conn = self.pool.connection();
        let pattern = format!("{}:*", self.cfg.key_namespace);
        let keys: Vec<String> = redis::cmd("KEYS")
            .arg(pattern)
            .query_async(&mut conn)
            .await
            .unwrap();
        if !keys.is_empty() {
            let _: i64 = redis::cmd("DEL")
                .arg(keys)
                .query_async(&mut conn)
                .await
                .unwrap();
        }
    }
}

pub fn envelope(key: &str) -> JobEnvelope {
    JobEnvelope {
        job_id: Uuid::new_v4(),
        job_type: "Echo".into(),
        schema_version: 1,
        created_at: UnixMillis(1),
        scheduled_for: UnixMillis(1),
        attempt: 0,
        correlation_id: Uuid::new_v4(),
        idempotency_key: key.into(),
        payload: serde_json::json!({"n": 1}),
    }
}
