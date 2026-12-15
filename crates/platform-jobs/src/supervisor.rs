//! The worker supervisor: one polling service that reclaims abandoned messages, promotes due
//! retries and reads new messages, then spawns one bounded task per delivery.
//!
//! Delivery is at-least-once. A job whose idempotency key already succeeded is never rerun,
//! and a lease keyed by the idempotency key stops two workers running the same job at once.

use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use kernel::{Clock, ErrorCategory, JobContext, JobEnvelope, JobError};
use platform_storage::executions::{self, ExecutionOutcome};
use platform_storage::{Database, StorageError};
use tokio::sync::Semaphore;
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use crate::registry::RegistryReady;
use crate::{
    DelayedSet, Delivery, Jitter, JobMetrics, JobsConfig, JobsError, Keys, Leases, RedisPool,
    RetryDecision, RetryPolicy, Streams,
};

const IDLE_POLL: Duration = Duration::from_millis(50);
const READ_BATCH: usize = 16;
const PROMOTE_BATCH: u32 = 100;

struct Inner {
    db: Database,
    redis: RedisPool,
    keys: Keys,
    cfg: JobsConfig,
    registry: RegistryReady,
    clock: Arc<dyn Clock>,
    jitter: Arc<dyn Jitter>,
    metrics: Arc<JobMetrics>,
    global: Arc<Semaphore>,
    per_type: HashMap<&'static str, Arc<Semaphore>>,
    /// Cancelled when the shutdown grace period ends.
    inflight_cancel: CancellationToken,
}

pub struct Supervisor {
    inner: Arc<Inner>,
}

/// Decrements the in-flight gauge when a handler stops, however it stops.
struct InFlight(Arc<JobMetrics>);

impl Drop for InFlight {
    fn drop(&mut self) {
        self.0.job_finished();
    }
}

impl Supervisor {
    #[must_use]
    pub fn new(
        db: Database,
        redis: RedisPool,
        keys: Keys,
        cfg: JobsConfig,
        registry: RegistryReady,
        clock: Arc<dyn Clock>,
        jitter: Arc<dyn Jitter>,
    ) -> Supervisor {
        let per_type = registry
            .by_type
            .iter()
            .map(|(name, reg)| {
                let permits = usize::try_from(reg.options.concurrency.max(1)).unwrap_or(1);
                (*name, Arc::new(Semaphore::new(permits)))
            })
            .collect();
        let global_permits = usize::try_from(cfg.global_concurrency.max(1)).unwrap_or(1);
        Supervisor {
            inner: Arc::new(Inner {
                db,
                redis,
                keys,
                cfg,
                registry,
                clock,
                jitter,
                metrics: Arc::new(JobMetrics::default()),
                global: Arc::new(Semaphore::new(global_permits)),
                per_type,
                inflight_cancel: CancellationToken::new(),
            }),
        }
    }

    #[must_use]
    pub fn metrics(&self) -> Arc<JobMetrics> {
        Arc::clone(&self.inner.metrics)
    }

    /// Runs until `shutdown` is cancelled, then waits up to `grace` for running jobs. Jobs still
    /// running after that are aborted; their messages stay pending and are reclaimed later.
    pub async fn run(self, shutdown: CancellationToken, grace: Duration) -> Result<(), JobsError> {
        let inner = self.inner;
        let consumer = format!("c-{}", Uuid::new_v4());
        let reclaim_every = (inner.cfg.reclaim_idle / 2).max(IDLE_POLL);
        let mut last_reclaim: Option<tokio::time::Instant> = None;
        let mut tasks: JoinSet<()> = JoinSet::new();
        let mut in_outage = false;

        while !shutdown.is_cancelled() {
            while tasks.try_join_next().is_some() {}
            let reclaim_due = last_reclaim.is_none_or(|t| t.elapsed() >= reclaim_every);
            if reclaim_due {
                last_reclaim = Some(tokio::time::Instant::now());
            }
            match inner.tick(&consumer, reclaim_due, &mut tasks).await {
                Ok(spawned) => {
                    if in_outage {
                        tracing::info!("redis available again; job consumers resumed");
                        in_outage = false;
                    }
                    if spawned > 0 {
                        continue;
                    }
                }
                Err(error) => {
                    if !in_outage {
                        tracing::warn!(%error, "job consumer cannot reach redis; will keep retrying");
                        in_outage = true;
                    }
                }
            }
            tokio::select! {
                () = shutdown.cancelled() => break,
                () = tokio::time::sleep(IDLE_POLL) => {}
            }
        }

        let drained =
            tokio::time::timeout(grace, async { while tasks.join_next().await.is_some() {} }).await;
        if drained.is_err() {
            tracing::warn!("shutdown grace ended with jobs still running; aborting them");
            inner.inflight_cancel.cancel();
            tasks.abort_all();
            while tasks.join_next().await.is_some() {}
        }
        Ok(())
    }
}

impl Inner {
    /// One polling pass. Returns the number of tasks spawned.
    async fn tick(
        self: &Arc<Self>,
        consumer: &str,
        reclaim: bool,
        tasks: &mut JoinSet<()>,
    ) -> Result<usize, JobsError> {
        let now = self.clock.now();
        DelayedSet::promote_due(
            &self.redis,
            &self.keys,
            now,
            PROMOTE_BATCH,
            self.cfg.stream_max_len,
        )
        .await?;

        let mut budget = self.global.available_permits();
        let mut spawned = 0;
        for &queue in &self.registry.queues {
            if budget == 0 {
                break;
            }
            let mut deliveries = Vec::new();
            if reclaim {
                deliveries.extend(
                    Streams::reclaim(
                        &self.redis,
                        &self.keys,
                        queue,
                        consumer,
                        self.cfg.reclaim_idle,
                        budget.min(READ_BATCH),
                    )
                    .await?,
                );
            }
            let room = budget.saturating_sub(deliveries.len()).min(READ_BATCH);
            if room > 0 {
                deliveries
                    .extend(Streams::read(&self.redis, &self.keys, queue, consumer, room).await?);
            }
            for delivery in deliveries {
                // The budget came from available permits and only this loop takes them.
                let Ok(permit) = Arc::clone(&self.global).try_acquire_owned() else {
                    break; // Left pending; reclaimed later.
                };
                budget = budget.saturating_sub(1);
                spawned += 1;
                let inner = Arc::clone(self);
                tasks.spawn(async move {
                    let _permit = permit;
                    if let Err(error) = inner.process(&delivery).await {
                        tracing::warn!(%error, entry = %delivery.entry_id, "job processing failed; message stays pending");
                    }
                });
            }
        }
        Ok(spawned)
    }

    async fn dead_letter(
        &self,
        delivery: &Delivery,
        envelope: Option<&JobEnvelope>,
        reason: &str,
        category: ErrorCategory,
    ) -> Result<(), JobsError> {
        Streams::dead_letter(
            &self.redis,
            &self.keys,
            delivery.queue,
            &delivery.entry_id,
            &delivery.raw,
            reason,
            self.cfg.stream_max_len,
        )
        .await?;
        self.metrics.dead_lettered();
        if let Some(env) = envelope {
            executions::start(&self.db, env, self.clock.now()).await?;
            executions::finish(
                &self.db,
                env.job_id,
                env.attempt,
                ExecutionOutcome::DeadLettered {
                    category: format!("{category:?}"),
                    message: reason.to_owned(),
                },
                self.clock.now(),
            )
            .await?;
            tracing::error!(
                job_id = %env.job_id, job_type = %env.job_type, correlation_id = %env.correlation_id,
                category = ?category, reason, "job dead-lettered"
            );
        } else {
            tracing::error!(reason, entry = %delivery.entry_id, "message dead-lettered");
        }
        Ok(())
    }

    async fn process(&self, delivery: &Delivery) -> Result<(), JobsError> {
        let Ok(envelope) = serde_json::from_str::<JobEnvelope>(&delivery.raw) else {
            return self
                .dead_letter(
                    delivery,
                    None,
                    "invalid_envelope",
                    ErrorCategory::UpstreamProtocol,
                )
                .await;
        };
        let Some(registration) = self.registry.get(&envelope.job_type) else {
            return self
                .dead_letter(
                    delivery,
                    Some(&envelope),
                    "unknown_job_type",
                    ErrorCategory::Configuration,
                )
                .await;
        };
        if !(registration.min_schema..=registration.max_schema).contains(&envelope.schema_version) {
            return self
                .dead_letter(
                    delivery,
                    Some(&envelope),
                    "unsupported_schema",
                    ErrorCategory::UpstreamProtocol,
                )
                .await;
        }
        let max_attempts = registration
            .options
            .max_attempts
            .unwrap_or(self.cfg.default_max_attempts);
        if delivery.delivery_count > u64::from(max_attempts) * 2 {
            return self
                .dead_letter(
                    delivery,
                    Some(&envelope),
                    "redelivery_limit",
                    ErrorCategory::PermanentInfra,
                )
                .await;
        }
        if executions::has_succeeded(&self.db, &envelope.idempotency_key).await? {
            return self.skip_duplicate(delivery, &envelope).await;
        }

        // Per-type permit first, then the lease, so a waiting job does not hold the lease.
        let type_permit = match self.per_type.get(envelope.job_type.as_str()) {
            Some(sem) => Some(
                Arc::clone(sem)
                    .acquire_owned()
                    .await
                    .map_err(|_| JobsError::Config("job type semaphore closed".into()))?,
            ),
            None => None,
        };
        let lease_name = format!("job:{}", envelope.idempotency_key);
        let Some(lease) =
            Leases::acquire(&self.redis, &self.keys, &lease_name, self.cfg.lease_ttl).await?
        else {
            return Ok(()); // Another worker runs this key; leave the message pending.
        };

        // The key may have succeeded while we waited for the permit and lease.
        if executions::has_succeeded(&self.db, &envelope.idempotency_key).await? {
            lease.release(&self.redis, &self.keys).await?;
            return self.skip_duplicate(delivery, &envelope).await;
        }

        executions::start(&self.db, &envelope, self.clock.now()).await?;
        self.metrics.job_started();
        let in_flight = InFlight(Arc::clone(&self.metrics));
        let timeout = registration
            .options
            .timeout
            .unwrap_or(self.cfg.default_timeout);
        let cancel = self.inflight_cancel.child_token();
        let ctx = JobContext {
            job_id: envelope.job_id,
            correlation_id: envelope.correlation_id,
            attempt: envelope.attempt,
            idempotency_key: envelope.idempotency_key.clone(),
            clock: Arc::clone(&self.clock),
            cancel,
        };
        let handler = Arc::clone(&registration.handler);
        let result = self
            .run_with_heartbeat(&lease, timeout, handler(ctx, envelope.clone()))
            .await;
        drop(in_flight);
        drop(type_permit);

        let outcome = self
            .finish(
                delivery,
                &envelope,
                registration.options.max_attempts,
                result,
            )
            .await;
        lease.release(&self.redis, &self.keys).await?;
        outcome
    }

    async fn skip_duplicate(
        &self,
        delivery: &Delivery,
        envelope: &JobEnvelope,
    ) -> Result<(), JobsError> {
        executions::start(&self.db, envelope, self.clock.now()).await?;
        executions::finish(
            &self.db,
            envelope.job_id,
            envelope.attempt,
            ExecutionOutcome::SkippedDuplicate,
            self.clock.now(),
        )
        .await?;
        self.metrics.skipped_duplicate();
        Streams::ack(&self.redis, &self.keys, delivery.queue, &delivery.entry_id).await
    }

    /// Runs the handler under the timeout, renewing the lease while it runs.
    async fn run_with_heartbeat(
        &self,
        lease: &crate::Lease,
        timeout: Duration,
        handler: impl std::future::Future<Output = Result<(), JobError>>,
    ) -> Result<(), JobError> {
        let heartbeat = (self.cfg.lease_ttl / 3).max(Duration::from_millis(10));
        let guarded = async {
            tokio::pin!(handler);
            let mut ticker = tokio::time::interval(heartbeat);
            ticker.tick().await; // The first tick is immediate.
            loop {
                tokio::select! {
                    result = &mut handler => return result,
                    _ = ticker.tick() => {
                        match lease.renew(&self.redis, &self.keys, self.cfg.lease_ttl).await {
                            Ok(true) => {}
                            Ok(false) => tracing::warn!("job lease lost while the handler was running"),
                            Err(error) => tracing::warn!(%error, "could not renew job lease"),
                        }
                    }
                }
            }
        };
        match tokio::time::timeout(timeout, guarded).await {
            Ok(result) => result,
            Err(_) => Err(JobError::new(
                ErrorCategory::TransientInfra,
                "handler timed out",
            )),
        }
    }

    async fn finish(
        &self,
        delivery: &Delivery,
        envelope: &JobEnvelope,
        max_attempts_option: Option<u32>,
        result: Result<(), JobError>,
    ) -> Result<(), JobsError> {
        let now = self.clock.now();
        match result {
            Ok(()) => {
                match executions::finish(
                    &self.db,
                    envelope.job_id,
                    envelope.attempt,
                    ExecutionOutcome::Succeeded,
                    now,
                )
                .await
                {
                    Ok(()) => self.metrics.succeeded(),
                    // Another attempt recorded the success first: this one is a duplicate.
                    Err(StorageError::Conflict) => self.metrics.skipped_duplicate(),
                    Err(error) => return Err(error.into()),
                }
                Streams::ack(&self.redis, &self.keys, delivery.queue, &delivery.entry_id).await
            }
            Err(error) => {
                let class = error.category.retry_class(error.retry_after);
                let max_attempts = max_attempts_option.unwrap_or(self.cfg.default_max_attempts);
                let policy =
                    RetryPolicy::new(self.cfg.retry_base, self.cfg.retry_max, max_attempts);
                let attempts_made = envelope.attempt.saturating_add(1);
                let category = format!("{:?}", error.category);
                match policy.decide(attempts_made, class, self.jitter.as_ref()) {
                    RetryDecision::RetryAfter(delay) => {
                        let mut next = envelope.clone();
                        next.attempt = attempts_made;
                        DelayedSet::schedule(
                            &self.redis,
                            &self.keys,
                            &next,
                            delivery.queue,
                            now.plus(delay),
                        )
                        .await?;
                        executions::finish(
                            &self.db,
                            envelope.job_id,
                            envelope.attempt,
                            ExecutionOutcome::Retry {
                                category,
                                message: error.message,
                            },
                            now,
                        )
                        .await?;
                        self.metrics.retried();
                        Streams::ack(&self.redis, &self.keys, delivery.queue, &delivery.entry_id)
                            .await
                    }
                    RetryDecision::DeadLetter => {
                        let reason = if matches!(class, kernel::RetryClass::Permanent) {
                            "permanent_failure"
                        } else {
                            "attempts_exhausted"
                        };
                        executions::finish(
                            &self.db,
                            envelope.job_id,
                            envelope.attempt,
                            ExecutionOutcome::DeadLettered {
                                category,
                                message: error.message,
                            },
                            now,
                        )
                        .await?;
                        Streams::dead_letter(
                            &self.redis,
                            &self.keys,
                            delivery.queue,
                            &delivery.entry_id,
                            &delivery.raw,
                            reason,
                            self.cfg.stream_max_len,
                        )
                        .await?;
                        self.metrics.dead_lettered();
                        tracing::error!(
                            job_id = %envelope.job_id, job_type = %envelope.job_type,
                            correlation_id = %envelope.correlation_id, category = ?error.category,
                            reason, "job dead-lettered"
                        );
                        Ok(())
                    }
                }
            }
        }
    }
}
