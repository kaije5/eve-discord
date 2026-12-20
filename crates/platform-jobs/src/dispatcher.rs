//! The outbox dispatcher: publishes pending outbox rows to Redis streams.
//!
//! Publish then mark is not atomic. A crash between the two republishes the row, and consumers
//! tolerate that through idempotency keys. Exactly one dispatcher runs per deployment.

use std::sync::Arc;

use kernel::{Clock, Queue, RetryClass};
use platform_storage::{outbox, Database};
use tokio_util::sync::CancellationToken;

use crate::{Jitter, JobsConfig, JobsError, Keys, RedisPool, RetryDecision, RetryPolicy, Streams};

/// What one `tick` did.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct TickReport {
    pub published: u32,
    pub failed: u32,
    pub held_back: u32,
}

pub struct Dispatcher {
    db: Database,
    redis: RedisPool,
    keys: Keys,
    cfg: JobsConfig,
    clock: Arc<dyn Clock>,
    jitter: Arc<dyn Jitter>,
}

/// Rows recovered per statement after a Redis loss.
const RECOVERY_BATCH: u32 = 500;

impl Dispatcher {
    #[must_use]
    pub fn new(
        db: Database,
        redis: RedisPool,
        keys: Keys,
        cfg: JobsConfig,
        clock: Arc<dyn Clock>,
        jitter: Arc<dyn Jitter>,
    ) -> Dispatcher {
        Dispatcher {
            db,
            redis,
            keys,
            cfg,
            clock,
            jitter,
        }
    }

    /// Publishes one batch. A Redis error stops the batch: remaining rows stay pending.
    pub async fn tick(&self) -> Result<TickReport, JobsError> {
        let now = self.clock.now();
        let mut report = TickReport::default();
        // Full queues are left out of the claim: their rows would otherwise fill every batch
        // and hide the rows for queues that have room. An unreadable depth counts as open;
        // the publish below then fails and backs the row off.
        let mut open: Vec<Queue> = Vec::with_capacity(Queue::ALL.len());
        for queue in Queue::ALL {
            match Streams::depth(&self.redis, &self.keys, queue).await {
                Ok(depth) if depth >= self.cfg.backpressure_limit => report.held_back += 1,
                _ => open.push(queue),
            }
        }
        let rows = outbox::claim_batch_in(&self.db, now, self.cfg.outbox_batch, &open).await?;
        for row in rows {
            let depth = Streams::depth(&self.redis, &self.keys, row.queue).await;
            if depth
                .as_ref()
                .is_ok_and(|d| *d >= self.cfg.backpressure_limit)
            {
                report.held_back += 1;
                // Claimed but not published: give the row back now, or its lease would hide it
                // from the next tick even though the queue may drain in between.
                outbox::release_claimed(&self.db, &row, now).await?;
                continue;
            }
            let published = match depth {
                Ok(_) => Streams::publish(&self.redis, &self.keys, row.queue, &row.envelope).await,
                Err(e) => Err(e),
            };
            match published {
                Ok(_) => {
                    outbox::mark_published_claimed(&self.db, &row, self.clock.now()).await?;
                    report.published += 1;
                    tracing::info!(
                        job_id = %row.envelope.job_id,
                        correlation_id = %row.envelope.correlation_id,
                        worker_type = %row.envelope.job_type,
                        queue = ?row.queue,
                        attempt = row.envelope.attempt,
                        "job enqueued"
                    );
                }
                Err(JobsError::Codec(message)) => {
                    // The row can never publish; stop retrying it.
                    outbox::mark_attempt_failed_claimed(
                        &self.db,
                        row.id,
                        row.lease_until,
                        now,
                        &message,
                        1,
                    )
                    .await?;
                    report.failed += 1;
                }
                Err(error) => {
                    // Redis trouble is transient: back off, keep the row pending, stop the batch.
                    let policy =
                        RetryPolicy::new(self.cfg.retry_base, self.cfg.retry_max, u32::MAX);
                    let delay = match policy.decide(
                        row.attempts.saturating_add(1),
                        RetryClass::Transient,
                        self.jitter.as_ref(),
                    ) {
                        RetryDecision::RetryAfter(d) => d,
                        RetryDecision::DeadLetter => self.cfg.retry_max,
                    };
                    outbox::mark_attempt_failed_claimed(
                        &self.db,
                        row.id,
                        row.lease_until,
                        now.plus(delay),
                        &error.to_string(),
                        u32::MAX,
                    )
                    .await?;
                    report.failed += 1;
                    break;
                }
            }
        }
        Ok(report)
    }

    /// Polls until `shutdown`. An unreachable Redis or PostgreSQL never ends the loop.
    pub async fn run(self, shutdown: CancellationToken) -> Result<(), JobsError> {
        let mut in_outage = false;
        loop {
            // Never start another batch once shutdown is requested, however long the backlog.
            if shutdown.is_cancelled() {
                return Ok(());
            }
            // A missing epoch marker means Redis lost its data, now or while we ran.
            match self.reconcile_after_redis_loss().await {
                Ok(0) => {}
                Ok(rows) => tracing::warn!(
                    rows,
                    "redis lost its data; republishing unfinished outbox rows"
                ),
                Err(error) => tracing::warn!(%error, "redis loss reconcile failed; will retry"),
            }
            match self.tick().await {
                Ok(report) => {
                    if in_outage {
                        tracing::info!("outbox dispatcher recovered");
                        in_outage = false;
                    }
                    if report.published > 0 {
                        continue;
                    }
                }
                Err(error) => {
                    if !in_outage {
                        tracing::warn!(%error, "outbox dispatcher cannot publish; will keep retrying");
                        in_outage = true;
                    }
                }
            }
            tokio::select! {
                () = shutdown.cancelled() => return Ok(()),
                () = tokio::time::sleep(self.cfg.outbox_poll_interval) => {}
            }
        }
    }

    /// Run once at startup. When Redis has no epoch marker it lost its data (or is new), so every
    /// published row whose job has not reached a final state is published again (see
    /// [`outbox::recover_unfinished`]).
    /// Returns how many rows were reset.
    pub async fn reconcile_after_redis_loss(&self) -> Result<u64, JobsError> {
        let mut conn = self.redis.connection();
        // The marker is written only after the reset succeeded: a crash in between must leave
        // the reconcile to run again on the next start.
        let present: i64 = redis::cmd("EXISTS")
            .arg(self.keys.epoch())
            .query_async(&mut conn)
            .await?;
        if present > 0 {
            return Ok(0);
        }
        // Bounded batches, regardless of age: the durable execution records decide what is
        // unfinished, not the retention window.
        let mut reset = 0;
        loop {
            let n = outbox::recover_unfinished(&self.db, RECOVERY_BATCH).await?;
            reset += n;
            if n < u64::from(RECOVERY_BATCH) {
                break;
            }
        }
        let _: Option<String> = redis::cmd("SET")
            .arg(self.keys.epoch())
            .arg("1")
            .arg("NX")
            .query_async(&mut conn)
            .await?;
        Ok(reset)
    }
}
