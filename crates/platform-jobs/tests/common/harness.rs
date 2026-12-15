#![allow(dead_code, clippy::unwrap_used, clippy::expect_used)]
use std::future::Future;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use kernel::{Job, JobEnvelope, ManualClock, Queue, UnixMillis};
use platform_jobs::{FixedJitter, JobMetrics, Registry, Streams, Supervisor};
use platform_storage::{Database, StorageConfig};
use serde::{Deserialize, Serialize};
use tempfile::TempDir;
use tokio::task::JoinHandle;
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use super::{test_redis, TestRedis};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Echo {
    pub n: u32,
}

impl Job for Echo {
    const JOB_TYPE: &'static str = "Echo";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

pub const START: i64 = 1_000_000;

pub struct Harness {
    pub db: Database,
    pub t: TestRedis,
    pub clock: Arc<ManualClock>,
    pub shutdown: CancellationToken,
    pub metrics: Arc<JobMetrics>,
    pub handle: Option<JoinHandle<Result<(), platform_jobs::JobsError>>>,
    _dir: TempDir,
}

pub async fn wait_until<F, Fut>(what: &str, check: F)
where
    F: FnMut() -> Fut,
    Fut: Future<Output = bool>,
{
    wait_until_for(what, 5, check).await;
}

/// Like [`wait_until`] with a custom limit in seconds, for slow shared CI runners.
pub async fn wait_until_for<F, Fut>(what: &str, seconds: u64, mut check: F)
where
    F: FnMut() -> Fut,
    Fut: Future<Output = bool>,
{
    for _ in 0..(seconds * 100) {
        if check().await {
            return;
        }
        tokio::time::sleep(Duration::from_millis(10)).await;
    }
    panic!("timed out waiting for: {what}");
}

impl Harness {
    /// Database and Redis only; call `start` to run the supervisor.
    pub async fn new(tweak: impl FnOnce(&mut platform_jobs::JobsConfig)) -> Harness {
        let dir = TempDir::new().unwrap();
        let db = Database::connect(&StorageConfig {
            path: dir.path().join("t.db"),
            max_connections: 4,
            busy_timeout: Duration::from_secs(5),
        })
        .await
        .unwrap();
        db.migrate().await.unwrap();
        let mut t = test_redis().await;
        t.cfg.reclaim_idle = Duration::from_millis(300);
        tweak(&mut t.cfg);
        Streams::ensure_groups(&t.pool, &t.keys).await.unwrap();
        Harness {
            db,
            t,
            clock: Arc::new(ManualClock::new(UnixMillis(START))),
            shutdown: CancellationToken::new(),
            metrics: Arc::new(JobMetrics::default()),
            handle: None,
            _dir: dir,
        }
    }

    pub fn start(&mut self, registry: Registry, grace: Duration) {
        let ready = registry.finish().unwrap();
        let sup = Supervisor::new(
            self.db.clone(),
            self.t.pool.clone(),
            self.t.keys.clone(),
            self.t.cfg.clone(),
            ready,
            self.clock.clone(),
            Arc::new(FixedJitter(1.0)),
        );
        self.metrics = sup.metrics();
        let token = self.shutdown.clone();
        self.handle = Some(tokio::spawn(async move { sup.run(token, grace).await }));
    }

    pub async fn publish(&self, n: u32, key: &str) -> JobEnvelope {
        let env = JobEnvelope::new(
            &Echo { n },
            key,
            Uuid::new_v4(),
            UnixMillis(START),
            UnixMillis(START),
        )
        .unwrap();
        self.publish_envelope(&env).await;
        env
    }

    pub async fn publish_envelope(&self, env: &JobEnvelope) {
        let queue = Queue::Maintenance;
        Streams::publish(&self.t.pool, &self.t.keys, queue, env)
            .await
            .unwrap();
    }

    pub async fn depth(&self) -> u64 {
        Streams::depth(&self.t.pool, &self.t.keys, Queue::Maintenance)
            .await
            .unwrap()
    }

    pub async fn dead_letters(&self) -> Vec<String> {
        let mut conn = self.t.pool.connection();
        let v: redis::Value = redis::cmd("XRANGE")
            .arg(self.t.keys.dead_letter())
            .arg("-")
            .arg("+")
            .query_async(&mut conn)
            .await
            .unwrap();
        match v {
            redis::Value::Array(entries) => entries.iter().map(|e| format!("{e:?}")).collect(),
            _ => Vec::new(),
        }
    }

    pub async fn stop(mut self) {
        self.shutdown.cancel();
        if let Some(handle) = self.handle.take() {
            tokio::time::timeout(Duration::from_secs(10), handle)
                .await
                .unwrap()
                .unwrap()
                .unwrap();
        }
        self.t.cleanup().await;
    }
}

#[derive(Clone, Default)]
pub struct LogCapture(pub Arc<Mutex<Vec<u8>>>);

impl std::io::Write for LogCapture {
    fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
        self.0.lock().unwrap().extend_from_slice(buf);
        Ok(buf.len())
    }
    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

impl<'a> tracing_subscriber::fmt::MakeWriter<'a> for LogCapture {
    type Writer = LogCapture;
    fn make_writer(&'a self) -> Self::Writer {
        self.clone()
    }
}

impl LogCapture {
    pub fn text(&self) -> String {
        String::from_utf8(self.0.lock().unwrap().clone()).unwrap()
    }

    /// JSON log events of this test binary that belong to `job_id`.
    pub fn events_for(&self, job_id: uuid::Uuid) -> Vec<serde_json::Value> {
        self.text()
            .lines()
            .filter_map(|l| serde_json::from_str::<serde_json::Value>(l).ok())
            .filter(|e| e["fields"]["job_id"] == job_id.to_string())
            .collect()
    }
}

/// Installs one process-wide JSON subscriber on first use and returns its buffer. A global
/// subscriber keeps every callsite enabled however the test threads interleave; tests pick
/// their own events out of the shared buffer by job id.
pub fn captured_logs() -> LogCapture {
    static LOGS: std::sync::OnceLock<LogCapture> = std::sync::OnceLock::new();
    LOGS.get_or_init(|| {
        let capture = LogCapture::default();
        let subscriber = observability::subscriber_with_writer(
            "info",
            observability::LogFormat::Json,
            capture.clone(),
        )
        .unwrap();
        let _ = tracing::subscriber::set_global_default(subscriber);
        capture
    })
    .clone()
}
