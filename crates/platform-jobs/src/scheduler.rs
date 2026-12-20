//! The scheduler: turns due rows of `scheduled_jobs` into outbox rows.
//!
//! Due times live in PostgreSQL, so a Redis restart cannot lose the schedule. One tick enqueues the
//! outbox rows and advances `next_run_at` in a single PostgreSQL transaction; Redis is read only
//! before that transaction (for backpressure), never inside it.

use std::sync::Arc;
use std::time::Duration;

use kernel::{Clock, JobEnvelope, Queue, UnixMillis};
use platform_storage::schedule::{self, ScheduledJob};
use platform_storage::{outbox, Database};
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

use crate::{Jitter, JobsConfig, JobsError, Keys, RedisPool, Streams};

const DUE_BATCH: u32 = 100;
/// Recurring schedules are spread by up to this share of their interval.
const JITTER_SHARE: f64 = 0.1;

pub struct Scheduler {
    db: Database,
    redis: RedisPool,
    keys: Keys,
    cfg: JobsConfig,
    clock: Arc<dyn Clock>,
    jitter: Arc<dyn Jitter>,
}

impl Scheduler {
    #[must_use]
    pub fn new(
        db: Database,
        redis: RedisPool,
        keys: Keys,
        cfg: JobsConfig,
        clock: Arc<dyn Clock>,
        jitter: Arc<dyn Jitter>,
    ) -> Scheduler {
        Scheduler {
            db,
            redis,
            keys,
            cfg,
            clock,
            jitter,
        }
    }

    /// Creates jobs for every due, enabled schedule whose queue is not overloaded.
    /// Returns how many jobs were created.
    pub async fn tick(&self) -> Result<u32, JobsError> {
        let planned = self.plan().await?;
        self.commit(planned).await
    }

    /// Step one: the due schedules of queues that have room. Redis is read here, before any
    /// write transaction exists. Queues that are full are left out of the query itself,
    /// so their schedules cannot fill the batch and hide the ones behind them.
    pub async fn plan(&self) -> Result<Vec<ScheduledJob>, JobsError> {
        let now = self.clock.now();
        let mut open: Vec<Queue> = Vec::with_capacity(Queue::ALL.len());
        for queue in Queue::ALL {
            // Backpressure is a soft guard. When the depth cannot be read the queue counts as
            // open: jobs only enter PostgreSQL here, and the dispatcher applies its own limit.
            match Streams::depth(&self.redis, &self.keys, queue).await {
                Ok(depth) if depth >= self.cfg.backpressure_limit => {}
                Ok(_) => open.push(queue),
                Err(error) => {
                    tracing::warn!(%error, ?queue, "queue depth unreadable; scheduling anyway");
                    open.push(queue);
                }
            }
        }
        let mut read = self.db.begin().await?;
        let due = schedule::due_in(&mut read, now, DUE_BATCH, &open).await;
        if due.is_err() {
            let _ = read.rollback().await;
        } else {
            // Commit, not roll back: reading also disables undecodable schedules, and that
            // must stick or the same bad rows would be logged and re-read every tick.
            read.commit()
                .await
                .map_err(platform_storage::StorageError::from)?;
        }
        Ok(due?)
    }

    /// Step two: one PostgreSQL transaction that enqueues the jobs and advances the schedules. Each
    /// schedule is read again inside it; one that was changed, disabled or removed since
    /// `plan` is skipped, so a stale tick never fires old data or deletes a replacement.
    pub async fn commit(&self, planned: Vec<ScheduledJob>) -> Result<u32, JobsError> {
        if planned.is_empty() {
            return Ok(0);
        }
        let now = self.clock.now();
        let mut tx = self.db.begin().await?;
        let mut created = 0;
        for job in &planned {
            if schedule::get_enabled(&mut tx, &job.schedule_key)
                .await?
                .as_ref()
                != Some(job)
            {
                continue;
            }
            let envelope = self.envelope(job, now);
            outbox::enqueue(&mut tx, "ScheduledJobDue", job.queue, &envelope, now).await?;
            match job.interval {
                Some(interval) => {
                    let next = self.next_run(job.next_run_at, interval, now);
                    schedule::advance(&mut tx, &job.schedule_key, next).await?;
                }
                None => schedule::remove_in_tx(&mut tx, &job.schedule_key).await?,
            }
            created += 1;
        }
        tx.commit()
            .await
            .map_err(platform_storage::StorageError::from)?;
        Ok(created)
    }

    fn envelope(&self, job: &ScheduledJob, now: UnixMillis) -> JobEnvelope {
        JobEnvelope {
            job_id: Uuid::new_v4(),
            job_type: job.job_type.clone(),
            schema_version: job.schema_version,
            created_at: now,
            scheduled_for: job.next_run_at,
            attempt: 0,
            correlation_id: Uuid::new_v4(),
            idempotency_key: format!("{}@{}", job.schedule_key, job.next_run_at.as_i64()),
            payload: job.payload.clone(),
        }
    }

    /// First slot after `now`, so downtime never causes a burst of catch-up runs, plus jitter.
    fn next_run(&self, previous: UnixMillis, interval: Duration, now: UnixMillis) -> UnixMillis {
        let step = i64::try_from(interval.as_millis())
            .unwrap_or(i64::MAX)
            .max(1);
        let behind = now.as_i64().saturating_sub(previous.as_i64()).max(0);
        let slots = (behind / step).saturating_add(1);
        let base = previous.as_i64().saturating_add(slots.saturating_mul(step));
        let spread = (step as f64 * JITTER_SHARE * self.jitter.fraction().clamp(0.0, 1.0)) as i64;
        UnixMillis(base.saturating_add(spread))
    }

    /// Ticks every `scheduler_interval` until `shutdown`. Errors are logged, never fatal.
    pub async fn run(self, shutdown: CancellationToken) -> Result<(), JobsError> {
        let mut in_trouble = false;
        loop {
            match self.tick().await {
                Ok(_) => {
                    if in_trouble {
                        tracing::info!("scheduler recovered");
                        in_trouble = false;
                    }
                }
                Err(error) => {
                    if !in_trouble {
                        tracing::warn!(%error, "scheduler tick failed; will keep retrying");
                        in_trouble = true;
                    }
                }
            }
            tokio::select! {
                () = shutdown.cancelled() => return Ok(()),
                () = tokio::time::sleep(self.cfg.scheduler_interval) => {}
            }
        }
    }
}
