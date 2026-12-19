//! The generic synchronization runner (ADR 0029). Feature modules register `SyncSource`s; this
//! module schedules one recurring `grants.sync` job per grant and source and runs it.
//!
//! Order of a run: load the grant; stop quietly if it is gone, reconnected (generation), not
//! active or no longer has the feature; get an access token; `run`; check the generation again;
//! `commit`; record the result. A grant that changed during the run gets a purge instead of a
//! commit, so a source never keeps data for a grant that was disconnected.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    register, AccessTokens, Clock, ErrorCategory, GrantError, GrantGeneration, GrantId,
    GrantStatus, Job, JobError, JobRegistrar, Module, Queue, SyncError, SyncRun, SyncSource,
    SyncSourceSpec, SyncState, UnixMillis, WorkerOptions,
};
use platform_storage::schedule::ScheduleSpec;
use platform_storage::StorageError;
use serde::{Deserialize, Serialize};

use crate::sqlite::SyncOutcome;
use crate::{FeatureRegistry, GrantRecord, SqliteGrantStore};

/// One synchronization of one source for one grant.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct GrantSyncJob {
    pub grant_id: String,
    pub source: String,
    /// The grant generation this job was scheduled for. A different generation does nothing.
    pub expected_generation: u64,
}

impl Job for GrantSyncJob {
    const JOB_TYPE: &'static str = "grants.sync";
    const SCHEMA_VERSION: u16 = 1;
    // The queue was defined for token refresh and is unused: ADR 0029 reuses it.
    const QUEUE: Queue = Queue::AuthRefresh;
}

/// The schedule row of one source: due now, then every `interval`.
pub(crate) fn sync_schedule(
    grant_id: &GrantId,
    source: &str,
    generation: u64,
    interval: Duration,
    now: UnixMillis,
) -> ScheduleSpec {
    ScheduleSpec {
        schedule_key: format!("grants-sync:{}:{source}", grant_id.as_str()),
        queue: GrantSyncJob::QUEUE,
        job_type: GrantSyncJob::JOB_TYPE.to_owned(),
        schema_version: GrantSyncJob::SCHEMA_VERSION,
        payload: serde_json::json!({
            "grant_id": grant_id.as_str(),
            "source": source,
            "expected_generation": generation,
        }),
        interval: Some(interval),
        first_run_at: now,
    }
}

fn storage(error: &StorageError) -> JobError {
    JobError::new(ErrorCategory::TransientInfra, error.to_string())
}

pub struct RunnerDeps {
    pub store: Arc<SqliteGrantStore>,
    pub registry: Arc<FeatureRegistry>,
    pub tokens: Arc<dyn AccessTokens>,
    pub clock: Arc<dyn Clock>,
}

pub struct SyncRunner {
    store: Arc<SqliteGrantStore>,
    registry: Arc<FeatureRegistry>,
    tokens: Arc<dyn AccessTokens>,
    clock: Arc<dyn Clock>,
    stats: Arc<crate::GrantStats>,
}

impl SyncRunner {
    #[must_use]
    pub fn new(deps: RunnerDeps) -> Self {
        Self {
            store: deps.store,
            registry: deps.registry,
            tokens: deps.tokens,
            clock: deps.clock,
            stats: Arc::default(),
        }
    }

    /// Counts sync and purge outcomes into `stats` instead of a private set.
    #[must_use]
    pub fn with_stats(mut self, stats: Arc<crate::GrantStats>) -> Self {
        self.stats = stats;
        self
    }

    /// Runs one delivery of a `grants.sync` job. Safe to repeat: a job that is a replay, is
    /// stale or belongs to a deleted grant ends successfully without calling the source.
    pub async fn run_job(&self, job: GrantSyncJob) -> Result<(), JobError> {
        let grant_id: GrantId = job
            .grant_id
            .parse()
            .map_err(|_| JobError::new(ErrorCategory::Validation, "invalid grant id"))?;
        let Some(record) = self.store.get(&grant_id).await.map_err(|e| storage(&e))? else {
            return Ok(());
        };
        if record.generation.0 != job.expected_generation || record.status != GrantStatus::Active {
            return Ok(());
        }
        let Some(source) = self
            .registry
            .sources_for(&record.features)
            .into_iter()
            .find(|s| s.spec().source == job.source)
        else {
            return Ok(());
        };
        let spec = source.spec();
        let now = self.clock.now();
        let rows = self
            .store
            .sync_rows(&grant_id)
            .await
            .map_err(|e| storage(&e))?;
        // A replay of a finished job, or a delivery inside a rate-limit cool-down.
        if rows
            .iter()
            .any(|r| r.source == spec.source && r.next_eligible_at.is_some_and(|t| t > now))
        {
            return Ok(());
        }

        let access = match self
            .tokens
            .access_token(&record.workspace, record.character, spec.feature.id)
            .await
        {
            Ok(access) => access,
            Err(GrantError::NotFound) => return Ok(()),
            Err(GrantError::Rejected(_)) => {
                self.needs_reauth(&record, &spec, now).await?;
                return Ok(());
            }
            Err(GrantError::Unavailable) => {
                return Err(JobError::new(
                    ErrorCategory::TransientInfra,
                    "no access token is available right now",
                ));
            }
        };
        let run = SyncRun {
            grant_id: record.grant_id.clone(),
            workspace: record.workspace.clone(),
            character: record.character,
            generation: record.generation,
            access,
        };

        let staged = match source.run(&run).await {
            Ok(staged) => staged,
            Err(error) => return self.failed(&record, &spec, error, now).await,
        };
        // From here the run writes the character's data. A purge of an older removal waits for
        // it, and it waits for a purge that is already running.
        let _writing = crate::purge::lock_character(&record.workspace, record.character).await;
        // Nothing was written yet, so a stale run has nothing to undo.
        if !self.is_current(&grant_id, record.generation).await? {
            return Ok(());
        }
        let report = match source.commit(&run, staged).await {
            Ok(report) => report,
            Err(error) => return self.failed(&record, &spec, error, now).await,
        };

        self.stats.sync(spec.source, "ok");
        let done = self.clock.now();
        // A source that reports no cache expiry is still not run again before half its interval,
        // so a redelivered job is told apart from the next scheduled run.
        let wait = report
            .next_eligible_in
            .unwrap_or_default()
            .max(spec.interval / 2);
        let recorded = self
            .store
            .record_sync(
                &grant_id,
                record.generation,
                spec.source,
                &SyncOutcome {
                    now: done,
                    complete: true,
                    state: SyncState::Ok,
                    next_eligible_at: Some(done.plus(wait)),
                },
            )
            .await
            .map_err(|e| storage(&e))?;
        if !recorded {
            // Disconnected or reconnected after the commit. Only a grant that is gone leaves
            // data nobody will replace; after a reconnect the new generation's sync owns the
            // data, and purging here would erase what it may already have written.
            if self
                .store
                .get(&grant_id)
                .await
                .map_err(|e| storage(&e))?
                .is_none()
            {
                self.purge(&source, &record).await;
            }
            return Ok(());
        }
        if let Some(cache) = report.next_eligible_in.filter(|c| *c > spec.interval) {
            self.store
                .defer_schedule(&grant_id, spec.source, done.plus(cache))
                .await
                .map_err(|e| storage(&e))?;
        }
        Ok(())
    }

    async fn is_current(
        &self,
        grant_id: &GrantId,
        generation: GrantGeneration,
    ) -> Result<bool, JobError> {
        self.store
            .is_current(grant_id, generation)
            .await
            .map_err(|e| storage(&e))
    }

    async fn purge(&self, source: &Arc<dyn SyncSource>, record: &GrantRecord) {
        let purged = source.purge(&record.workspace, record.character).await;
        self.stats
            .purge(if purged.is_ok() { "ok" } else { "error" });
        if let Err(error) = purged {
            tracing::warn!(%error, source = source.spec().source, "purging after a stale sync failed");
        }
    }

    async fn record_failure(
        &self,
        record: &GrantRecord,
        spec: &SyncSourceSpec,
        now: UnixMillis,
        state: SyncState,
        next_eligible_at: Option<UnixMillis>,
    ) -> Result<(), JobError> {
        self.store
            .record_sync(
                &record.grant_id,
                record.generation,
                spec.source,
                &SyncOutcome {
                    now,
                    complete: false,
                    state,
                    next_eligible_at,
                },
            )
            .await
            .map_err(|e| storage(&e))?;
        Ok(())
    }

    /// The grant can no longer be used: mark it, say why, and stop its schedule.
    async fn needs_reauth(
        &self,
        record: &GrantRecord,
        spec: &SyncSourceSpec,
        now: UnixMillis,
    ) -> Result<(), JobError> {
        // Status and schedules change together, and only for the generation this run belongs
        // to: a failure that arrives after a reconnect must not disable the new connection.
        let marked = self
            .store
            .mark_needs_reauth(&record.grant_id, record.generation, now)
            .await
            .map_err(|e| storage(&e))?;
        if !marked {
            return Ok(());
        }
        self.record_failure(record, spec, now, SyncState::ReauthRequired, None)
            .await
    }

    async fn failed(
        &self,
        record: &GrantRecord,
        spec: &SyncSourceSpec,
        error: SyncError,
        now: UnixMillis,
    ) -> Result<(), JobError> {
        self.stats.sync(
            spec.source,
            match &error {
                SyncError::RateLimited { .. } => "rate_limited",
                SyncError::Unauthorized => "unauthorized",
                SyncError::Transient(_) => "transient",
                SyncError::Permanent(_) => "permanent",
            },
        );
        match error {
            SyncError::RateLimited { retry_after } => {
                self.record_failure(
                    record,
                    spec,
                    now,
                    SyncState::RateLimited,
                    Some(now.plus(retry_after)),
                )
                .await?;
                Err(JobError::new(ErrorCategory::RateLimited, "ESI rate limit")
                    .with_retry_after(retry_after))
            }
            SyncError::Unauthorized => self.needs_reauth(record, spec, now).await,
            SyncError::Transient(message) => {
                self.record_failure(record, spec, now, SyncState::Stale, None)
                    .await?;
                Err(JobError::new(ErrorCategory::TransientInfra, message))
            }
            SyncError::Permanent(message) => {
                self.record_failure(record, spec, now, SyncState::UpstreamError, None)
                    .await?;
                Err(JobError::new(ErrorCategory::PermanentInfra, message))
            }
        }
    }
}

/// Plugs the runner into the job system.
pub struct GrantsModule {
    runner: Arc<SyncRunner>,
    rotation: Option<Arc<crate::KeyRotation>>,
    sweeper: Option<Arc<crate::GrantsService>>,
}

impl GrantsModule {
    #[must_use]
    pub fn new(runner: Arc<SyncRunner>) -> Self {
        Self {
            runner,
            rotation: None,
            sweeper: None,
        }
    }

    /// Makes the recurring maintenance job also retry the purges removed grants still owe.
    #[must_use]
    pub fn with_purge_sweep(mut self, service: Arc<crate::GrantsService>) -> Self {
        self.sweeper = Some(service);
        self
    }

    /// Also registers the recurring key re-encryption job.
    #[must_use]
    pub fn with_rotation(mut self, rotation: Arc<crate::KeyRotation>) -> Self {
        self.rotation = Some(rotation);
        self
    }
}

impl Module for GrantsModule {
    fn name(&self) -> &'static str {
        "grants"
    }

    fn register_jobs(&self, registrar: &mut dyn JobRegistrar) {
        let runner = Arc::clone(&self.runner);
        register::<GrantSyncJob, _, _>(
            registrar,
            WorkerOptions {
                concurrency: 2,
                ..WorkerOptions::default()
            },
            move |_ctx, job| {
                let runner = Arc::clone(&runner);
                async move { runner.run_job(job).await }
            },
        );
        if let Some(rotation) = &self.rotation {
            let rotation = Arc::clone(rotation);
            let sweeper = self.sweeper.clone();
            register::<crate::RotateKeysJob, _, _>(
                registrar,
                WorkerOptions {
                    concurrency: 1,
                    ..WorkerOptions::default()
                },
                move |_ctx, _job| {
                    let rotation = Arc::clone(&rotation);
                    let sweeper = sweeper.clone();
                    async move {
                        rotation.run_job().await?;
                        if let Some(service) = sweeper {
                            service.sweep_purges().await.map_err(|e| {
                                JobError::new(ErrorCategory::TransientInfra, e.to_string())
                            })?;
                        }
                        Ok(())
                    }
                },
            );
        }
    }
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::Ordering;
    use std::sync::Arc;
    use std::time::Duration;

    use kernel::{
        BoxedJobRegistration, ErrorCategory, GrantId, GrantStatus, JobError, JobRegistrar, Module,
        Queue, SyncError, SyncState, UnixMillis,
    };

    use crate::runner::{GrantSyncJob, GrantsModule};
    use crate::testkit::*;

    fn job(id: &GrantId, generation: u64) -> GrantSyncJob {
        GrantSyncJob {
            grant_id: id.to_string(),
            source: "assets".to_owned(),
            expected_generation: generation,
        }
    }

    async fn run(h: &Harness, id: &GrantId, generation: u64) -> Result<(), JobError> {
        h.runner.run_job(job(id, generation)).await
    }

    async fn sync_row(h: &Harness, id: &GrantId) -> crate::sqlite::SyncRow {
        h.store
            .sync_rows(id)
            .await
            .unwrap()
            .into_iter()
            .find(|r| r.source == "assets")
            .expect("a sync row")
    }

    async fn schedule(h: &Harness, id: &GrantId) -> Vec<(String, String, i64, i64, i64)> {
        sqlx::query_as(
            "SELECT job_type, payload, next_run_at, enabled, interval_ms FROM scheduled_jobs \
             WHERE schedule_key = $1",
        )
        .bind(format!("grants-sync:{id}:assets"))
        .fetch_all(h.db.pool())
        .await
        .unwrap()
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn connect_schedules_one_job_per_source() {
        let h = harness().await;
        let id = connect(&h).await;
        let rows = schedule(&h, &id).await;
        assert_eq!(rows.len(), 1);
        let (job_type, payload, next, enabled, interval) = &rows[0];
        assert_eq!(job_type, "grants.sync");
        let payload: GrantSyncJob = serde_json::from_str(payload).unwrap();
        assert_eq!(payload.grant_id, id.to_string());
        assert_eq!(payload.source, "assets");
        assert_eq!(payload.expected_generation, 1);
        assert_eq!((*next, *enabled, *interval), (START_MS, 1, 3_600_000));
        // Reconnecting keeps one row and fences it to the new generation.
        connect(&h).await;
        let rows = schedule(&h, &id).await;
        assert_eq!(rows.len(), 1);
        let payload: GrantSyncJob = serde_json::from_str(&rows[0].1).unwrap();
        assert_eq!(payload.expected_generation, 2);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn job_with_stale_generation_does_nothing() {
        let h = harness().await;
        let id = connect(&h).await;
        run(&h, &id, 99).await.unwrap();
        assert_eq!(h.source.runs.load(Ordering::SeqCst), 0);
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 0);
        assert!(h.store.sync_rows(&id).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn job_for_deleted_grant_succeeds_without_calls() {
        let h = harness().await;
        let id = connect(&h).await;
        h.svc.disconnect(&ws(WS), &id).await.unwrap();
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.runs.load(Ordering::SeqCst), 0);
        assert_eq!(h.sso.refresh_calls.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn successful_run_commits_and_records_last_complete() {
        let h = harness().await;
        let id = connect(&h).await;
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.runs.load(Ordering::SeqCst), 1);
        assert_eq!(h.source.commits.load(Ordering::SeqCst), 1);
        let row = sync_row(&h, &id).await;
        assert_eq!(row.last_complete_at, Some(UnixMillis(START_MS)));
        assert_eq!(row.state, SyncState::Ok);
        assert_eq!(row.failures, 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn failed_run_keeps_last_complete_and_marks_stale() {
        let h = harness().await;
        let id = connect(&h).await;
        run(&h, &id, 1).await.unwrap();
        h.clock.advance(Duration::from_secs(7200));
        *h.source.run_error.lock().unwrap() = Some(SyncError::Transient("boom".into()));
        let err = run(&h, &id, 1).await.unwrap_err();
        assert_eq!(err.category, ErrorCategory::TransientInfra);
        let row = sync_row(&h, &id).await;
        assert_eq!(row.last_complete_at, Some(UnixMillis(START_MS)));
        assert_eq!(row.state, SyncState::Stale);
        assert_eq!(row.failures, 1);
        assert_eq!(h.source.commits.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn rate_limit_defers_with_retry_after_and_never_sleeps() {
        let h = harness().await;
        let id = connect(&h).await;
        *h.source.run_error.lock().unwrap() = Some(SyncError::RateLimited {
            retry_after: Duration::from_secs(60),
        });
        let err = run(&h, &id, 1).await.unwrap_err();
        assert_eq!(err.category, ErrorCategory::RateLimited);
        assert_eq!(err.retry_after, Some(Duration::from_secs(60)));
        let row = sync_row(&h, &id).await;
        assert_eq!(row.state, SyncState::RateLimited);
        assert_eq!(row.next_eligible_at, Some(UnixMillis(START_MS + 60_000)));
        // Before the cool-down ends, a second delivery makes no call.
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.runs.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unauthorized_marks_reauth_required_and_stops_schedule() {
        let h = harness().await;
        let id = connect(&h).await;
        *h.source.run_error.lock().unwrap() = Some(SyncError::Unauthorized);
        run(&h, &id, 1).await.unwrap();
        assert_eq!(
            h.store.get(&id).await.unwrap().unwrap().status,
            GrantStatus::NeedsReauth
        );
        assert_eq!(sync_row(&h, &id).await.state, SyncState::ReauthRequired);
        assert_eq!(schedule(&h, &id).await[0].3, 0);
        // Reconnecting turns the schedule back on.
        connect(&h).await;
        assert_eq!(schedule(&h, &id).await[0].3, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn permanent_failure_is_recorded_and_not_retried() {
        let h = harness().await;
        let id = connect(&h).await;
        *h.source.run_error.lock().unwrap() = Some(SyncError::Permanent("bad".into()));
        let err = run(&h, &id, 1).await.unwrap_err();
        assert_eq!(err.category, ErrorCategory::PermanentInfra);
        assert_eq!(sync_row(&h, &id).await.state, SyncState::UpstreamError);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn generation_bumped_during_run_skips_commit_and_purges_nothing() {
        let h = harness().await;
        let id = connect(&h).await;
        let pool = h.db.pool().clone();
        *h.source.during_run.lock().unwrap() = Some(Arc::new(move || {
            let pool = pool.clone();
            Box::pin(async move {
                sqlx::query("UPDATE grants_grants SET generation = generation + 1")
                    .execute(&pool)
                    .await
                    .unwrap();
            })
        }));
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.commits.load(Ordering::SeqCst), 0);
        // The new generation owns the data: a stale run must not erase it.
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 0);
        assert!(h.store.sync_rows(&id).await.unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn deletion_during_sync_leaves_no_data() {
        let h = harness().await;
        let id = connect(&h).await;
        let svc = h.svc.clone();
        let hook_id = id.clone();
        *h.source.during_run.lock().unwrap() = Some(Arc::new(move || {
            let svc = svc.clone();
            let id = hook_id.clone();
            Box::pin(async move {
                svc.disconnect(&ws(WS), &id).await.unwrap();
            })
        }));
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.commits.load(Ordering::SeqCst), 0);
        // The disconnect purged; the stale run wrote nothing, so it has nothing to undo.
        assert_eq!(h.source.purges.load(Ordering::SeqCst), 1);
        assert!(h.store.get(&id).await.unwrap().is_none());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn replaying_the_same_job_twice_commits_once() {
        let h = harness().await;
        let id = connect(&h).await;
        run(&h, &id, 1).await.unwrap();
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.runs.load(Ordering::SeqCst), 1);
        assert_eq!(h.source.commits.load(Ordering::SeqCst), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_next_scheduled_run_is_not_mistaken_for_a_replay() {
        let h = harness().await;
        let id = connect(&h).await;
        run(&h, &id, 1).await.unwrap();
        h.clock.advance(Duration::from_secs(3600));
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.commits.load(Ordering::SeqCst), 2);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn disabled_feature_job_is_a_no_op() {
        let h = harness().await;
        let id = connect(&h).await;
        sqlx::query("DELETE FROM grants_features WHERE feature = 'assets'")
            .execute(h.db.pool())
            .await
            .unwrap();
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.runs.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn needs_reauth_grant_job_is_a_no_op() {
        let h = harness().await;
        let id = connect(&h).await;
        h.store
            .set_status(&id, GrantStatus::NeedsReauth, UnixMillis(START_MS))
            .await
            .unwrap();
        run(&h, &id, 1).await.unwrap();
        assert_eq!(h.source.runs.load(Ordering::SeqCst), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_longer_cache_expiry_postpones_the_next_run() {
        let h = harness().await;
        let id = connect(&h).await;
        *h.source.report_next.lock().unwrap() = Some(Duration::from_secs(2 * 86_400));
        run(&h, &id, 1).await.unwrap();
        assert_eq!(schedule(&h, &id).await[0].2, START_MS + 2 * 86_400 * 1000);
        assert_eq!(
            sync_row(&h, &id).await.next_eligible_at,
            Some(UnixMillis(START_MS + 2 * 86_400 * 1000))
        );
    }

    #[test]
    fn the_job_is_the_auth_refresh_queue_sync_job() {
        use kernel::Job;
        assert_eq!(GrantSyncJob::JOB_TYPE, "grants.sync");
        assert_eq!(GrantSyncJob::SCHEMA_VERSION, 1);
        assert_eq!(GrantSyncJob::QUEUE, Queue::AuthRefresh);
    }

    #[derive(Default)]
    struct Collect(Vec<BoxedJobRegistration>);
    impl JobRegistrar for Collect {
        fn register_boxed(&mut self, registration: BoxedJobRegistration) {
            self.0.push(registration);
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_module_registers_the_sync_handler_with_two_workers() {
        let h = harness().await;
        let module = GrantsModule::new(h.runner.clone());
        assert_eq!(module.name(), "grants");
        let mut registrar = Collect::default();
        module.register_jobs(&mut registrar);
        assert_eq!(registrar.0.len(), 1);
        let registration = &registrar.0[0];
        assert_eq!(registration.job_type, "grants.sync");
        assert_eq!(registration.queue, Queue::AuthRefresh);
        assert_eq!(registration.options.concurrency, 2);
    }
}
