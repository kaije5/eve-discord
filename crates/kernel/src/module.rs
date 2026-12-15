use std::future::Future;
use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use crate::{Clock, ErrorCategory, Job, JobEnvelope, Queue};

/// Per-job-type limits. `None` falls back to the global default from configuration.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct WorkerOptions {
    pub timeout: Option<Duration>,
    pub max_attempts: Option<u32>,
    /// Maximum jobs of this type running at once.
    pub concurrency: u32,
}

impl Default for WorkerOptions {
    fn default() -> Self {
        Self {
            timeout: None,
            max_attempts: None,
            concurrency: 4,
        }
    }
}

/// Everything a handler may use about the delivery it is processing.
#[derive(Clone)]
pub struct JobContext {
    pub job_id: Uuid,
    pub correlation_id: Uuid,
    pub attempt: u32,
    pub idempotency_key: String,
    pub clock: Arc<dyn Clock>,
    /// Cancelled on shutdown; long handlers should stop promptly.
    pub cancel: CancellationToken,
}

/// A handler failure. `message` is for logs only: it never reaches Discord users and holds no secrets.
#[derive(Debug, Clone)]
pub struct JobError {
    pub category: ErrorCategory,
    pub retry_after: Option<Duration>,
    pub message: String,
}

impl JobError {
    pub fn new(category: ErrorCategory, message: impl Into<String>) -> Self {
        Self {
            category,
            retry_after: None,
            message: message.into(),
        }
    }

    #[must_use]
    pub fn with_retry_after(mut self, retry_after: Duration) -> Self {
        self.retry_after = Some(retry_after);
        self
    }
}

pub type BoxedHandler =
    Arc<dyn Fn(JobContext, JobEnvelope) -> BoxFuture<'static, Result<(), JobError>> + Send + Sync>;

/// A type-erased job registration collected by `platform-jobs`.
#[derive(Clone)]
pub struct BoxedJobRegistration {
    pub job_type: &'static str,
    pub min_schema: u16,
    pub max_schema: u16,
    pub queue: Queue,
    pub options: WorkerOptions,
    pub handler: BoxedHandler,
}

pub trait JobRegistrar {
    fn register_boxed(&mut self, registration: BoxedJobRegistration);
}

/// Registers a typed handler. An undecodable envelope becomes a `Validation` error (permanent).
pub fn register<J, F, Fut>(registrar: &mut dyn JobRegistrar, options: WorkerOptions, handler: F)
where
    J: Job,
    F: Fn(JobContext, J) -> Fut + Send + Sync + 'static,
    Fut: Future<Output = Result<(), JobError>> + Send + 'static,
{
    let handler = Arc::new(handler);
    let boxed: BoxedHandler = Arc::new(move |ctx, envelope| {
        let handler = Arc::clone(&handler);
        Box::pin(async move {
            let job = envelope
                .decode::<J>()
                .map_err(|e| JobError::new(ErrorCategory::Validation, e.to_string()))?;
            handler(ctx, job).await
        })
    });
    registrar.register_boxed(BoxedJobRegistration {
        job_type: J::JOB_TYPE,
        min_schema: J::MIN_SCHEMA_VERSION,
        max_schema: J::SCHEMA_VERSION,
        queue: J::QUEUE,
        options,
        handler: boxed,
    });
}

/// A use case plugged into the composition root.
pub trait Module: Send + Sync {
    fn name(&self) -> &'static str;
    fn register_jobs(&self, registrar: &mut dyn JobRegistrar);
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{Clock, ErrorCategory, Job, JobEnvelope, ManualClock, Queue, UnixMillis};
    use serde::{Deserialize, Serialize};
    use std::sync::Arc;
    use uuid::Uuid;

    #[derive(Debug, Serialize, Deserialize)]
    struct Ping {
        n: u32,
    }
    impl Job for Ping {
        const JOB_TYPE: &'static str = "Ping";
        const SCHEMA_VERSION: u16 = 1;
        const QUEUE: Queue = Queue::Maintenance;
    }

    #[derive(Default)]
    struct Fake(Vec<BoxedJobRegistration>);
    impl JobRegistrar for Fake {
        fn register_boxed(&mut self, registration: BoxedJobRegistration) {
            self.0.push(registration);
        }
    }

    fn ctx() -> JobContext {
        let clock: Arc<dyn Clock> = Arc::new(ManualClock::new(UnixMillis(0)));
        JobContext {
            job_id: Uuid::new_v4(),
            correlation_id: Uuid::new_v4(),
            attempt: 0,
            idempotency_key: "k".into(),
            clock,
            cancel: tokio_util::sync::CancellationToken::new(),
        }
    }

    #[tokio::test]
    async fn register_wraps_typed_handler() {
        let mut fake = Fake::default();
        register::<Ping, _, _>(
            &mut fake,
            WorkerOptions::default(),
            |_ctx, ping: Ping| async move {
                if ping.n == 1 {
                    Ok(())
                } else {
                    Err(JobError::new(ErrorCategory::PermanentInfra, "boom"))
                }
            },
        );
        let reg = &fake.0[0];
        assert_eq!(reg.job_type, "Ping");
        assert_eq!((reg.min_schema, reg.max_schema), (1, 1));
        assert_eq!(reg.queue, Queue::Maintenance);
        assert_eq!(
            reg.options.concurrency,
            WorkerOptions::default().concurrency
        );

        let ok = JobEnvelope::new(
            &Ping { n: 1 },
            "k",
            Uuid::new_v4(),
            UnixMillis(0),
            UnixMillis(0),
        )
        .unwrap();
        assert!((reg.handler)(ctx(), ok).await.is_ok());

        let bad = JobEnvelope::new(
            &Ping { n: 2 },
            "k",
            Uuid::new_v4(),
            UnixMillis(0),
            UnixMillis(0),
        )
        .unwrap();
        assert_eq!(
            (reg.handler)(ctx(), bad).await.unwrap_err().category,
            ErrorCategory::PermanentInfra
        );

        let mut broken = JobEnvelope::new(
            &Ping { n: 1 },
            "k",
            Uuid::new_v4(),
            UnixMillis(0),
            UnixMillis(0),
        )
        .unwrap();
        broken.payload = serde_json::json!({"n": "x"});
        assert_eq!(
            (reg.handler)(ctx(), broken).await.unwrap_err().category,
            ErrorCategory::Validation
        );
    }
}
