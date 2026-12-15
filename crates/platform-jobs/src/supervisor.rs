//! The worker supervisor: one polling service that reclaims abandoned messages, promotes due
//! retries and reads new messages, then spawns one bounded task per delivery.
//!
//! Delivery is at-least-once. A job whose idempotency key already succeeded is never rerun,
//! and a lease keyed by the idempotency key stops two workers running the same job at once.

use std::collections::{HashMap, HashSet, VecDeque};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use kernel::{Clock, ErrorCategory, JobContext, JobEnvelope, JobError, Queue};
use platform_storage::executions::{self, ExecutionOutcome};
use platform_storage::{Database, StorageError};
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;

use crate::registry::RegistryReady;
use crate::{
    DelayedSet, Delivery, Jitter, JobMetrics, JobsConfig, JobsError, Keys, Leases, RedisPool,
    RetryDecision, RetryPolicy, Streams,
};

const IDLE_POLL: Duration = Duration::from_millis(50);
const READ_BATCH: usize = 16;
const CONSUMER_NAME: &str = "worker";
/// Deliveries held in memory because their job type is at its concurrency limit. Beyond this
/// they are let go (they stay pending in Redis), so one backlog cannot hoard memory.
const MAX_DEFERRED: usize = 64;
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
    /// Entries this process holds (running or waiting for a slot), so a reclaim pass does not
    /// hand them back to it a second time.
    active: Mutex<HashSet<String>>,
    /// Redeliveries Redis counted while an entry only waited for a free job slot here. They are
    /// taken off `delivery_count`, so queueing behind a busy job type never dead-letters a job.
    waits: Mutex<HashMap<String, u64>>,
}

pub struct Supervisor {
    inner: Arc<Inner>,
}

/// Aborts the wrapped task when dropped, so a timed-out or cancelled handler stops running.
struct AbortOnDrop<T> {
    handle: tokio::task::JoinHandle<T>,
    finished: bool,
}

impl<T> AbortOnDrop<T> {
    fn new(handle: tokio::task::JoinHandle<T>) -> Self {
        Self {
            handle,
            finished: false,
        }
    }

    /// Waits for the task to end. Safe to drop mid-wait.
    async fn join(&mut self) -> Result<T, tokio::task::JoinError> {
        let result = (&mut self.handle).await;
        self.finished = true;
        result
    }

    /// Aborts the task and waits until it has really stopped. A task in synchronous code
    /// stops only when it next yields, so the wait can outlast the abort request; the caller
    /// must not start a retry before this returns.
    async fn stop(&mut self) {
        if !self.finished {
            self.handle.abort();
            let _ = (&mut self.handle).await;
            self.finished = true;
        }
    }
}

impl<T> Drop for AbortOnDrop<T> {
    fn drop(&mut self) {
        self.handle.abort();
    }
}

/// Decrements the in-flight gauge when a handler stops, however it stops.
struct InFlight(Arc<JobMetrics>, std::time::Instant);

impl Drop for InFlight {
    fn drop(&mut self) {
        self.0.duration().observe(self.1.elapsed());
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
                active: Mutex::new(HashSet::new()),
                waits: Mutex::new(HashMap::new()),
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
        // One name for every run: restarts must not leave a new consumer behind each time. A
        // second instance would share the name, which Redis allows.
        let consumer = CONSUMER_NAME;
        let reclaim_every = (inner.cfg.reclaim_idle / 2).max(IDLE_POLL);
        let mut last_reclaim: Option<tokio::time::Instant> = None;
        let mut tasks: JoinSet<()> = JoinSet::new();
        let mut in_outage = false;
        let mut cursors: HashMap<Queue, String> = HashMap::new();
        // No job of this process runs yet; rows left `running` long ago belong to a dead worker.
        // Only rows too old to belong to a live attempt (another instance's included): the
        // longest handler timeout plus the lease lifetime.
        let longest = inner
            .registry
            .by_type
            .values()
            .filter_map(|r| r.options.timeout)
            .fold(inner.cfg.default_timeout, Duration::max);
        let window = i64::try_from((longest + inner.cfg.lease_ttl).as_millis()).unwrap_or(i64::MAX);
        let now = inner.clock.now();
        match executions::abandon_running_before(
            &inner.db,
            kernel::UnixMillis(now.as_i64().saturating_sub(window)),
            now,
        )
        .await
        {
            Ok(0) => {}
            Ok(rows) => tracing::warn!(rows, "closed execution rows left running by a dead worker"),
            Err(error) => tracing::warn!(%error, "could not close orphaned execution rows"),
        }
        let mut deferred: VecDeque<Delivery> = VecDeque::new();

        while !shutdown.is_cancelled() {
            while let Some(joined) = tasks.try_join_next() {
                log_task_end(joined);
            }
            let reclaim_due = last_reclaim.is_none_or(|t| t.elapsed() >= reclaim_every);
            if reclaim_due {
                last_reclaim = Some(tokio::time::Instant::now());
            }
            match inner
                .tick(
                    consumer,
                    reclaim_due,
                    &mut tasks,
                    &mut deferred,
                    &mut cursors,
                )
                .await
            {
                Ok(spawned) => {
                    if in_outage {
                        tracing::info!("redis available again; job consumers resumed");
                        in_outage = false;
                    }
                    if spawned > 0 {
                        continue;
                    }
                }
                Err(JobsError::NoGroup) => {
                    // Redis lost its data while running: recreate the groups and carry on.
                    tracing::warn!("redis lost its stream groups; recreating them");
                    if let Err(error) = Streams::ensure_groups(&inner.redis, &inner.keys).await {
                        tracing::warn!(%error, "could not recreate stream groups; will keep retrying");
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

        let drained = tokio::time::timeout(grace, async {
            while let Some(joined) = tasks.join_next().await {
                log_task_end(joined);
            }
        })
        .await;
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
        deferred: &mut VecDeque<Delivery>,
        cursors: &mut HashMap<Queue, String>,
    ) -> Result<usize, JobsError> {
        let now = self.clock.now();
        DelayedSet::promote_due(&self.redis, &self.keys, now, PROMOTE_BATCH).await?;

        let mut spawned = 0;
        // Deliveries that waited for a per-type slot go first. They hold no global permit while
        // they wait, so other job types keep running.
        for delivery in std::mem::take(deferred) {
            match self.try_spawn(delivery, tasks) {
                Ok(()) => spawned += 1,
                Err(back) => deferred.push_back(back),
            }
        }
        // Read a full batch even when no slot is free: what cannot start waits in `deferred`
        // (bounded), and entries of other job types behind a backlog get their turn.
        let mut budget = self.global.available_permits().max(READ_BATCH);
        for &queue in &self.registry.queues {
            if budget == 0 {
                break;
            }
            let mut deliveries = Vec::new();
            if reclaim {
                let page = Streams::reclaim_from(
                    &self.redis,
                    &self.keys,
                    queue,
                    consumer,
                    self.cfg.reclaim_idle,
                    cursors.get(&queue).map_or("0-0", String::as_str),
                    budget.min(READ_BATCH),
                )
                .await?;
                cursors.insert(queue, page.next_cursor);
                deliveries.extend(page.deliveries);
            }
            let room = budget.saturating_sub(deliveries.len()).min(READ_BATCH);
            if room > 0 {
                deliveries
                    .extend(Streams::read(&self.redis, &self.keys, queue, consumer, room).await?);
            }
            for mut delivery in deliveries {
                if !self.mark_active(&delivery) {
                    // Reclaimed from ourselves: already running or waiting here. Redis still
                    // counted a delivery, which must not count against the job.
                    self.add_wait(&delivery);
                    continue;
                }
                delivery.delivery_count = delivery
                    .delivery_count
                    .saturating_sub(self.waits_of(&delivery));
                match self.try_spawn(delivery, tasks) {
                    Ok(()) => {
                        budget = budget.saturating_sub(1);
                        spawned += 1;
                    }
                    Err(back) if deferred.len() < MAX_DEFERRED => deferred.push_back(back),
                    Err(back) => {
                        // Too many are waiting for a full job type. Stop holding this one: it
                        // stays pending in Redis and is reclaimed after `reclaim_idle`. Reading
                        // goes on, so other job types are never starved by one backlog.
                        self.unmark_active(&back);
                        self.add_wait(&back);
                    }
                }
            }
        }
        Ok(spawned)
    }

    /// Starts a task for `delivery` when a per-type slot and a global slot are both free.
    /// Otherwise hands the delivery back; it stays pending and is retried on the next pass.
    fn try_spawn(
        self: &Arc<Self>,
        delivery: Delivery,
        tasks: &mut JoinSet<()>,
    ) -> Result<(), Delivery> {
        let type_permit = match serde_json::from_str::<JobEnvelope>(&delivery.raw)
            .ok()
            .and_then(|env| self.per_type.get(env.job_type.as_str()).cloned())
        {
            Some(sem) => match sem.try_acquire_owned() {
                Ok(permit) => Some(permit),
                Err(_) => return Err(delivery),
            },
            None => None,
        };
        let Ok(global) = Arc::clone(&self.global).try_acquire_owned() else {
            return Err(delivery);
        };
        let inner = Arc::clone(self);
        tasks.spawn(async move {
            let _global = global;
            if let Err(error) = inner.process(&delivery, type_permit).await {
                tracing::warn!(%error, entry = %delivery.entry_id, "job processing failed; message stays pending");
            }
            inner.unmark_active(&delivery);
            inner.forget_waits(&delivery);
        });
        Ok(())
    }

    fn active_key(delivery: &Delivery) -> String {
        format!("{}:{}", delivery.queue.stream_suffix(), delivery.entry_id)
    }

    /// Records that this process holds `delivery`. False when it already did.
    fn mark_active(&self, delivery: &Delivery) -> bool {
        self.active
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .insert(Self::active_key(delivery))
    }

    /// Notes that Redis counted one more delivery while this entry only waited for capacity.
    fn add_wait(&self, delivery: &Delivery) {
        *self
            .waits
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .entry(Self::active_key(delivery))
            .or_insert(0) += 1;
    }

    /// Waiting redeliveries recorded so far for `delivery`. Redis counts cumulatively, so the
    /// total is kept until the entry is finished.
    fn waits_of(&self, delivery: &Delivery) -> u64 {
        self.waits
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .get(&Self::active_key(delivery))
            .copied()
            .unwrap_or(0)
    }

    /// Forgets the waiting redeliveries recorded for `delivery`.
    fn forget_waits(&self, delivery: &Delivery) {
        self.waits
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .remove(&Self::active_key(delivery));
    }

    fn unmark_active(&self, delivery: &Delivery) {
        self.active
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .remove(&Self::active_key(delivery));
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

    async fn process(
        &self,
        delivery: &Delivery,
        type_permit: Option<OwnedSemaphorePermit>,
    ) -> Result<(), JobsError> {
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
        // An already-succeeded key is a duplicate however often it was redelivered.
        if executions::has_succeeded(&self.db, &envelope.idempotency_key).await? {
            return self.skip_duplicate(delivery, &envelope).await;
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

        // The per-type permit came with the task, so a waiting job never holds the lease.
        let lease_name = format!("job:{}", envelope.idempotency_key);
        let Some(lease) =
            Leases::acquire(&self.redis, &self.keys, &lease_name, self.cfg.lease_ttl).await?
        else {
            return Ok(()); // Another worker runs this key; leave the message pending.
        };

        // The key may have succeeded while we waited for the permit and lease.
        if executions::has_succeeded(&self.db, &envelope.idempotency_key).await? {
            self.release_lease(lease).await;
            return self.skip_duplicate(delivery, &envelope).await;
        }

        executions::start(&self.db, &envelope, self.clock.now()).await?;
        self.metrics.job_started();
        let in_flight = InFlight(Arc::clone(&self.metrics), std::time::Instant::now());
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
        // The handler runs in its own task so a panic is contained and reported. Dropping the
        // guard (timeout, shutdown) aborts it.
        let mut running = AbortOnDrop::new(tokio::spawn(handler(ctx, envelope.clone())));
        let started = std::time::Instant::now();
        let result = self
            .run_with_heartbeat(&lease, timeout, &mut running, &envelope)
            .await;
        let elapsed = started.elapsed();
        drop(in_flight);
        drop(type_permit);

        let outcome = self
            .finish(
                delivery,
                &envelope,
                registration.options.max_attempts,
                result,
                elapsed,
            )
            .await;
        self.release_lease(lease).await;
        outcome
    }

    /// A failed release only delays the next owner until the lease expires; it must never hide
    /// the job's own outcome.
    async fn release_lease(&self, lease: crate::Lease) {
        if let Err(error) = lease.release(&self.redis, &self.keys).await {
            tracing::warn!(%error, "could not release job lease; it will expire");
        }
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

    /// Renews the lease every `every`. Returns only when the lease is gone (expired or taken
    /// over), because the handler must not go on without it.
    async fn renew_loop(&self, lease: &crate::Lease, every: Duration) {
        let mut ticker = tokio::time::interval(every);
        ticker.tick().await; // The first tick is immediate.
        loop {
            ticker.tick().await;
            match lease
                .renew(&self.redis, &self.keys, self.cfg.lease_ttl)
                .await
            {
                Ok(true) => {}
                Ok(false) => return,
                Err(error) => tracing::warn!(%error, "could not renew job lease"),
            }
        }
    }

    /// Runs the handler task under the timeout, renewing the lease while it runs. When the
    /// timeout or a lost lease ends the wait, the handler is stopped and awaited first, so
    /// the retry that follows can never overlap it.
    async fn run_with_heartbeat(
        &self,
        lease: &crate::Lease,
        timeout: Duration,
        running: &mut AbortOnDrop<Result<(), JobError>>,
        envelope: &JobEnvelope,
    ) -> Result<(), JobError> {
        let heartbeat = (self.cfg.lease_ttl / 3).max(Duration::from_millis(10));
        // The renewal loop is its own future inside `select!`: a slow Redis call delays the
        // next renewal, never the handler.
        let renew = self.renew_loop(lease, heartbeat);
        let guarded = async {
            tokio::select! {
                joined = running.join() => match joined {
                    Ok(result) => result,
                    Err(error) if error.is_panic() => {
                        tracing::error!(
                            job_type = %envelope.job_type, job_id = %envelope.job_id,
                            correlation_id = %envelope.correlation_id, "job handler panicked"
                        );
                        Err(JobError::new(ErrorCategory::PermanentInfra, "handler panicked"))
                    }
                    Err(_) => Err(JobError::new(
                        ErrorCategory::TransientInfra,
                        "handler was cancelled",
                    )),
                },
                () = renew => {
                    tracing::warn!("job lease lost while the handler was running; stopping it");
                    Err(JobError::new(ErrorCategory::TransientInfra, "job lease lost"))
                }
            }
        };
        let result = match tokio::time::timeout(timeout, guarded).await {
            Ok(result) => result,
            Err(_) => Err(JobError::new(
                ErrorCategory::TransientInfra,
                "handler timed out",
            )),
        };
        running.stop().await;
        result
    }

    async fn finish(
        &self,
        delivery: &Delivery,
        envelope: &JobEnvelope,
        max_attempts_option: Option<u32>,
        result: Result<(), JobError>,
        elapsed: std::time::Duration,
    ) -> Result<(), JobsError> {
        let now = self.clock.now();
        let duration_ms = u64::try_from(elapsed.as_millis()).unwrap_or(u64::MAX);
        // Handler error text is never logged: it may carry upstream bodies or identifiers.
        let log = |result: &str, category: Option<&str>| {
            tracing::info!(
                job_id = %envelope.job_id,
                correlation_id = %envelope.correlation_id,
                worker_type = %envelope.job_type,
                queue = ?delivery.queue,
                attempt = envelope.attempt,
                duration_ms,
                result,
                category,
                "job attempt finished"
            );
        };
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
                    Ok(()) => {
                        self.metrics.succeeded();
                        log("ok", None);
                    }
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
                let category_label = category.clone();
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
                                retry_at: now.plus(delay),
                            },
                            now,
                        )
                        .await?;
                        self.metrics.retried();
                        log("retry", Some(&category_label));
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
                        log(reason, Some(&category_label));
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

/// Logs a service task that ended in a panic or was cancelled; a normal end needs no log.
fn log_task_end(joined: Result<(), tokio::task::JoinError>) {
    if let Err(error) = joined {
        if error.is_panic() {
            tracing::error!("a job task panicked; its message stays pending");
        }
    }
}
