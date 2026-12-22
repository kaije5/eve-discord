//! The monitoring sampler (Phase 9 job 9.4, ADR 0026): one bounded recurring job that reads every
//! evidence provider at a shared cutoff, assesses it, and stores the result, the 15-minute
//! history and the incident transitions in one transaction.
//!
//! The job is keyed by its schedule slot (`monitoring-sample@<scheduled_for>`), so a duplicate
//! delivery, a replay or a restart records a slot at most once. It sends no message and makes no
//! upstream request: the providers only read PostgreSQL and in-process state. It lives in the
//! composition root because it orchestrates several modules, which may not depend on each other.

use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

use kernel::{
    assess, carry_due_since, register, Clock, ErrorCategory, Job, JobError, JobRegistrar, Queue,
    Status, Thresholds, UnixMillis, WorkerOptions, MAX_SAMPLE_AGE,
};
use observability::PromText;
use platform_storage::monitoring::{self, Current, Recorded, Transition, TransitionKind};
use platform_storage::schedule::{self, ScheduleSpec};
use platform_storage::{Database, StorageError};
use serde::{Deserialize, Serialize};

use crate::monitoring::Monitoring;

/// Schedule key of the periodic sample.
pub const SCHEDULE_KEY: &str = "monitoring-sample";

/// One sample per UTC minute.
pub const INTERVAL: Duration = Duration::from_secs(60);

/// Upper bound for one run, far below the interval so a hung read cannot pile up work.
const TIMEOUT: Duration = Duration::from_secs(30);

/// Takes one monitoring sample.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct SampleMonitoring {}

impl Job for SampleMonitoring {
    const JOB_TYPE: &'static str = "SampleMonitoring";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

/// The schedule slot a delivery belongs to: the `scheduled_for` the scheduler put into the
/// idempotency key (`<schedule_key>@<ms>`).
#[must_use]
pub fn slot_of(idempotency_key: &str) -> Option<UnixMillis> {
    let (key, slot) = idempotency_key.rsplit_once('@')?;
    (key == SCHEDULE_KEY)
        .then(|| slot.parse::<i64>().ok())
        .flatten()
        .map(UnixMillis)
}

/// Reads, assesses and stores one sample.
pub struct Sampler {
    monitoring: Arc<Monitoring>,
    db: Database,
    thresholds: Thresholds,
    clock: Arc<dyn Clock>,
}

impl Sampler {
    #[must_use]
    pub fn new(
        monitoring: Arc<Monitoring>,
        db: Database,
        thresholds: Thresholds,
        clock: Arc<dyn Clock>,
    ) -> Self {
        Self {
            monitoring,
            db,
            thresholds,
            clock,
        }
    }

    /// Samples at the injected clock's `now` and records it under `slot`. A slot that was already
    /// recorded, or is older than the last one, has no effect. Provider failures are not errors:
    /// they become `unknown` in the assessment. Only a storage failure fails the sample.
    pub async fn sample(&self, slot: UnixMillis) -> Result<Recorded, StorageError> {
        let cutoff = self.clock.now();
        let mut evidence = self.monitoring.sample(cutoff).await;
        // A backlog keeps its age across samples: a newer snapshot must not make it look young.
        if let Some(previous) = monitoring::current(&self.db).await? {
            carry_due_since(&mut evidence, &previous.assessment, cutoff);
        }
        let assessment = assess(cutoff, &evidence, &self.thresholds);
        let recorded = monitoring::record(&self.db, slot, &assessment).await?;
        log_transitions(&recorded.transitions);
        Ok(recorded)
    }
}

/// Registers [`SampleMonitoring`]: one at a time, one attempt (the next slot is a fresh sample),
/// bounded by a timeout.
pub fn register_job(registrar: &mut dyn JobRegistrar, sampler: Arc<Sampler>) {
    register::<SampleMonitoring, _, _>(
        registrar,
        WorkerOptions {
            timeout: Some(TIMEOUT),
            max_attempts: Some(1),
            concurrency: 1,
        },
        move |ctx, _job| {
            let sampler = Arc::clone(&sampler);
            async move {
                let slot = slot_of(&ctx.idempotency_key).ok_or_else(|| {
                    JobError::new(
                        ErrorCategory::Validation,
                        "monitoring slot key is malformed",
                    )
                })?;
                sampler.sample(slot).await.map(|_| ()).map_err(|e| {
                    JobError::new(
                        ErrorCategory::TransientInfra,
                        format!("monitoring record: {e}"),
                    )
                })
            }
        },
    );
}

/// Makes sure the periodic sample is scheduled. Safe to run at every start.
pub async fn prepare_schedule(db: &Database, clock: &dyn Clock) -> Result<(), StorageError> {
    let spec = ScheduleSpec {
        schedule_key: SCHEDULE_KEY.to_owned(),
        queue: <SampleMonitoring as Job>::QUEUE,
        job_type: <SampleMonitoring as Job>::JOB_TYPE.to_owned(),
        schema_version: <SampleMonitoring as Job>::SCHEMA_VERSION,
        payload: serde_json::json!({}),
        interval: Some(INTERVAL),
        first_run_at: clock.now(),
    };
    schedule::upsert(db, &spec, clock.now()).await
}

/// Logs incident transitions. Fixed fields only: component and reason codes, severity, count.
pub fn log_transitions(transitions: &[Transition]) {
    for t in transitions {
        let transition = match t.kind {
            TransitionKind::Opened => "opened",
            TransitionKind::Changed => "changed",
            TransitionKind::Resolved => "resolved",
        };
        tracing::info!(
            transition,
            component = %t.component,
            reason = t.reason.as_str(),
            severity = status_label(t.severity),
            affected = t.affected,
            "monitoring incident"
        );
    }
}

/// How long ago the newest sample was taken, by the live clock. It keeps growing when the
/// scheduler or the job stops, which is how a stopped sampler shows up. `None` before the first.
pub async fn sample_age(
    db: &Database,
    clock: &dyn Clock,
) -> Result<Option<Duration>, StorageError> {
    Ok(monitoring::current(db)
        .await?
        .map(|c| age_of(c.sampled_at, clock.now())))
}

fn age_of(sampled_at: UnixMillis, now: UnixMillis) -> Duration {
    Duration::from_millis(
        u64::try_from(now.as_i64().saturating_sub(sampled_at.as_i64())).unwrap_or(0),
    )
}

#[must_use]
pub fn status_label(status: Status) -> &'static str {
    match status {
        Status::Healthy => "healthy",
        Status::Idle => "idle",
        Status::Degraded => "degraded",
        Status::Failing => "failing",
        Status::Unknown => "unknown",
    }
}

const STATUSES: [Status; 5] = [
    Status::Healthy,
    Status::Idle,
    Status::Degraded,
    Status::Failing,
    Status::Unknown,
];

/// Renders the monitoring families. Labels are fixed identifiers (component, status, severity);
/// no id, count of users or error text can appear. A sample older than two minutes reports
/// `unknown` for every component, whatever it said when it was taken.
pub fn render_metrics(
    out: &mut PromText,
    current: Option<&Current>,
    open: Option<&BTreeMap<Status, u64>>,
    now: UnixMillis,
) {
    let age = current.map(|c| age_of(c.sampled_at, now));
    let stale = age.is_some_and(|a| a > MAX_SAMPLE_AGE);
    let ages: Vec<(&[(&str, &str)], u64)> =
        age.map(|a| (&[][..], a.as_secs())).into_iter().collect();
    out.gauge_labelled(
        "monitoring_sample_age_seconds",
        "Age of the newest monitoring sample, by the live clock.",
        &ages,
    );

    let mut statuses: Vec<(&str, Status)> = Vec::new();
    let mut due: Vec<(&str, u64)> = Vec::new();
    if let Some(c) = current {
        let a = &c.assessment;
        let shown = |s: Status| if stale { Status::Unknown } else { s };
        statuses.push(("overall", shown(a.status)));
        for stage in &a.stages {
            statuses.push((stage.stage.name(), shown(stage.status)));
            if let (false, Some(secs)) = (stale, stage.oldest_due_age_secs) {
                due.push((stage.stage.name(), secs));
            }
        }
        statuses.push((kernel::PLATFORM_COMPONENT, shown(a.platform.status)));
        if let (false, Some(secs)) = (stale, a.platform.oldest_due_age_secs) {
            due.push((kernel::PLATFORM_COMPONENT, secs));
        }
    }
    let labels: Vec<([(&str, &str); 2], u64)> = statuses
        .iter()
        .flat_map(|(component, status)| {
            STATUSES.iter().map(move |s| {
                (
                    [("component", *component), ("status", status_label(*s))],
                    u64::from(s == status),
                )
            })
        })
        .collect();
    let series: Vec<(&[(&str, &str)], u64)> = labels.iter().map(|(l, n)| (&l[..], *n)).collect();
    out.gauge_labelled(
        "monitoring_status",
        "Current assessment per component, one series per status (1 for the current one).",
        &series,
    );
    let labels: Vec<([(&str, &str); 1], u64)> =
        due.iter().map(|(c, n)| ([("component", *c)], *n)).collect();
    let series: Vec<(&[(&str, &str)], u64)> = labels.iter().map(|(l, n)| (&l[..], *n)).collect();
    out.gauge_labelled(
        "monitoring_oldest_due_age_seconds",
        "Age of the oldest overdue unit per component.",
        &series,
    );
    // An unreadable count is not a count of zero: without it the family is omitted, so a
    // database error cannot make open incidents look resolved.
    if let Some(open) = open {
        let labels: Vec<([(&str, &str); 1], u64)> = [Status::Degraded, Status::Failing]
            .iter()
            .map(|s| {
                (
                    [("severity", status_label(*s))],
                    open.get(s).copied().unwrap_or(0),
                )
            })
            .collect();
        let series: Vec<(&[(&str, &str)], u64)> =
            labels.iter().map(|(l, n)| (&l[..], *n)).collect();
        out.gauge_labelled(
            "monitoring_open_incidents",
            "Open monitoring incidents by severity.",
            &series,
        );
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::sync::{Arc, Mutex};
    use std::time::Duration;

    use futures_util::future::BoxFuture;
    use kernel::{
        Dependency, DependencyCheck, JobRegistrar, ManualClock, PlatformEvidence,
        PlatformEvidenceProvider, PortError, ReasonCode, Stage, StageEvidence,
        StageEvidenceProvider, Status, Thresholds, UnixMillis,
    };
    use platform_storage::testing::TestDb;
    use platform_storage::{monitoring, schedule};

    use super::*;
    use crate::monitoring::Monitoring;

    /// 2027-01-15 00:00:00 UTC.
    const DAY: i64 = 1_800_057_600_000;

    type Db = TestDb;

    async fn db() -> Db {
        TestDb::migrated().await
    }

    /// `(current, outstanding, reason, age in seconds)` a stage reports; `None` is all current.
    type Reading = Arc<Mutex<Option<(u64, u64, ReasonCode, i64)>>>;

    /// Stage provider answering from shared state, so a test can change what the system reports.
    struct Live {
        stage: Stage,
        reading: Reading,
        fail: Arc<Mutex<bool>>,
    }

    impl StageEvidenceProvider for Live {
        fn stage(&self) -> Stage {
            self.stage
        }
        fn collect(&self, cutoff: UnixMillis) -> BoxFuture<'_, Result<StageEvidence, PortError>> {
            let reading = *self.reading.lock().unwrap();
            let fail = *self.fail.lock().unwrap();
            Box::pin(async move {
                if fail {
                    return Err(PortError::new(
                        kernel::ErrorCategory::TransientInfra,
                        "boom",
                    ));
                }
                let mut e = StageEvidence {
                    crossings: None,
                    due_units: BTreeMap::new(),
                    observed_at: cutoff,
                    expected: 1,
                    current: 1,
                    outstanding: BTreeMap::new(),
                    oldest_due_since: None,
                    last_success: None,
                    outcomes: BTreeMap::new(),
                };
                if let Some((current, out, reason, age_secs)) = reading {
                    e.expected = current + out;
                    e.current = current;
                    e.outstanding.insert(reason, out);
                    let since = UnixMillis(cutoff.as_i64() - age_secs * 1000);
                    e.oldest_due_since = Some(since);
                    // The same unfinished work on every sample; a large id like the real ones.
                    e.due_units.insert(u64::MAX - 7, since);
                }
                Ok(e)
            })
        }
    }

    struct Up;

    impl PlatformEvidenceProvider for Up {
        fn collect(
            &self,
            cutoff: UnixMillis,
        ) -> BoxFuture<'_, Result<PlatformEvidence, PortError>> {
            Box::pin(async move {
                let check = |dependency, required| DependencyCheck {
                    dependency,
                    available: Some(true),
                    required,
                };
                Ok(PlatformEvidence {
                    observed_at: cutoff,
                    dependencies: vec![
                        check(Dependency::Database, true),
                        check(Dependency::Redis, true),
                        check(Dependency::Gateway, false),
                    ],
                    oldest_due_since: None,
                    last_esi_success: None,
                })
            })
        }
    }

    struct Rig {
        d: Db,
        clock: Arc<ManualClock>,
        evaluation: Reading,
        evaluation_fails: Arc<Mutex<bool>>,
        sampler: Sampler,
    }

    fn sampler_for(d: &Db, clock: &Arc<ManualClock>, rig: &Rig2) -> Sampler {
        let providers: Vec<Arc<dyn StageEvidenceProvider>> = vec![
            Arc::new(Live {
                stage: Stage::Collection,
                reading: Arc::default(),
                fail: Arc::default(),
            }),
            Arc::new(Live {
                stage: Stage::Evaluation,
                reading: rig.0.clone(),
                fail: rig.1.clone(),
            }),
            Arc::new(Live {
                stage: Stage::Delivery,
                reading: Arc::default(),
                fail: Arc::default(),
            }),
        ];
        let monitoring = Monitoring::new(providers, Arc::new(Up), Duration::from_secs(2));
        Sampler::new(
            Arc::new(monitoring),
            d.db.clone(),
            Thresholds::new(Duration::from_secs(300), Duration::from_secs(900)),
            clock.clone(),
        )
    }

    type Rig2 = (Reading, Arc<Mutex<bool>>);

    async fn rig() -> Rig {
        let d = db().await;
        let clock = Arc::new(ManualClock::new(UnixMillis(DAY + 60_000)));
        let shared: Rig2 = (Arc::default(), Arc::default());
        let sampler = sampler_for(&d, &clock, &shared);
        Rig {
            d,
            clock,
            evaluation: shared.0,
            evaluation_fails: shared.1,
            sampler,
        }
    }

    fn slot(ms: i64) -> UnixMillis {
        UnixMillis(ms)
    }

    #[test]
    fn slot_comes_from_the_schedule_idempotency_key() {
        assert_eq!(
            slot_of("monitoring-sample@1800057660000"),
            Some(UnixMillis(1_800_057_660_000))
        );
        assert_eq!(slot_of("monitoring-sample@"), None);
        assert_eq!(slot_of("retention@5"), None);
        assert_eq!(slot_of("monitoring-sample@x"), None);
        assert_eq!(slot_of("monitoring-sample"), None);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_sample_stores_the_assessment_at_the_injected_clock_time() {
        let r = rig().await;
        let recorded = r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        assert!(recorded.applied);
        let c = monitoring::current(&r.d.db).await.unwrap().unwrap();
        assert_eq!(c.sampled_at, UnixMillis(DAY + 60_000));
        assert_eq!(c.assessment.status, Status::Healthy);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn replaying_a_slot_has_one_effect_and_does_not_count_twice() {
        let r = rig().await;
        r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        r.clock.advance(Duration::from_secs(5));
        let again = r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        assert!(!again.applied);
        let h = monitoring::history(
            &r.d.db,
            UnixMillis(DAY),
            UnixMillis(DAY + monitoring::BUCKET_MS),
        )
        .await
        .unwrap();
        assert_eq!(h[0].coverage.as_ref().unwrap().samples, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_restart_continues_the_history_and_records_the_downtime_as_a_gap() {
        let r = rig().await;
        r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        // The process stops for ten minutes; a new sampler over the same database resumes.
        r.clock.advance(Duration::from_secs(600));
        let rig2: Rig2 = (r.evaluation.clone(), r.evaluation_fails.clone());
        let restarted = sampler_for(&r.d, &r.clock, &rig2);
        let resumed = restarted.sample(slot(DAY + 660_000)).await.unwrap();
        assert!(resumed.applied);
        let h = monitoring::history(
            &r.d.db,
            UnixMillis(DAY),
            UnixMillis(DAY + monitoring::BUCKET_MS),
        )
        .await
        .unwrap();
        let cov = h[0].coverage.as_ref().unwrap();
        assert_eq!((cov.samples, cov.max_gap_ms), (2, 600_000));
        assert!(
            !h[0].complete(),
            "downtime must not look like continuous health"
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_failed_provider_is_recorded_as_unknown_not_healthy() {
        let r = rig().await;
        *r.evaluation_fails.lock().unwrap() = true;
        r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        let c = monitoring::current(&r.d.db).await.unwrap().unwrap();
        assert_eq!(c.assessment.status, Status::Unknown);
        let h = monitoring::history(
            &r.d.db,
            UnixMillis(DAY),
            UnixMillis(DAY + monitoring::BUCKET_MS),
        )
        .await
        .unwrap();
        assert_eq!(h[0].coverage.as_ref().unwrap().unknown_samples, 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_stalled_stage_opens_an_incident_and_recovery_resolves_it() {
        let r = rig().await;
        *r.evaluation.lock().unwrap() = Some((2, 3, ReasonCode::AlertPending, 200));
        let first = r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        assert_eq!(first.transitions.len(), 1);
        r.clock.advance(Duration::from_secs(60));
        *r.evaluation.lock().unwrap() = None;
        let second = r.sampler.sample(slot(DAY + 120_000)).await.unwrap();
        assert_eq!(
            second.transitions[0].kind,
            monitoring::TransitionKind::Resolved
        );
        assert_eq!(
            monitoring::incidents(&r.d.db, None, 100)
                .await
                .unwrap()
                .len(),
            1
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_newer_snapshot_does_not_reset_a_stalled_stage() {
        let r = rig().await;
        *r.evaluation.lock().unwrap() = Some((2, 3, ReasonCode::AlertPending, 200));
        r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        // A minute later a fresh snapshot makes the provider report a 10 s old backlog.
        r.clock.advance(Duration::from_secs(60));
        *r.evaluation.lock().unwrap() = Some((2, 3, ReasonCode::AlertPending, 10));
        r.sampler.sample(slot(DAY + 120_000)).await.unwrap();
        let c = monitoring::current(&r.d.db).await.unwrap().unwrap();
        let eval = c
            .assessment
            .stages
            .iter()
            .find(|s| s.stage == Stage::Evaluation)
            .unwrap();
        assert_eq!(eval.oldest_due_age_secs, Some(260));
        assert_eq!(eval.status, Status::Failing);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn sample_age_grows_with_the_clock_when_the_scheduler_stops() {
        let r = rig().await;
        assert_eq!(sample_age(&r.d.db, r.clock.as_ref()).await.unwrap(), None);
        r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        assert_eq!(
            sample_age(&r.d.db, r.clock.as_ref()).await.unwrap(),
            Some(Duration::ZERO)
        );
        r.clock.advance(Duration::from_secs(600));
        assert_eq!(
            sample_age(&r.d.db, r.clock.as_ref()).await.unwrap(),
            Some(Duration::from_secs(600))
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_schedule_is_one_row_per_minute_and_preparing_twice_keeps_one() {
        let d = db().await;
        let clock = ManualClock::new(UnixMillis(DAY));
        prepare_schedule(&d.db, &clock).await.unwrap();
        prepare_schedule(&d.db, &clock).await.unwrap();
        assert_eq!(schedule::count_enabled(&d.db).await.unwrap(), 1);
        let mut conn = d.db.pool().acquire().await.unwrap();
        let row = schedule::get_enabled(&mut conn, SCHEDULE_KEY)
            .await
            .unwrap()
            .unwrap();
        assert_eq!(row.interval, Some(INTERVAL));
        assert_eq!(row.job_type, "SampleMonitoring");
        assert_eq!(INTERVAL, Duration::from_secs(60));
    }

    #[derive(Default)]
    struct Collect(Vec<(String, kernel::WorkerOptions)>);

    impl JobRegistrar for Collect {
        fn register_boxed(&mut self, r: kernel::BoxedJobRegistration) {
            self.0.push((r.job_type.to_owned(), r.options));
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn the_job_is_bounded_and_single() {
        let r = rig().await;
        let mut registrar = Collect::default();
        register_job(&mut registrar, Arc::new(r.sampler));
        assert_eq!(registrar.0.len(), 1);
        let (name, options) = &registrar.0[0];
        assert_eq!(name, "SampleMonitoring");
        assert_eq!(options.concurrency, 1);
        assert!(options
            .timeout
            .is_some_and(|t| t <= Duration::from_secs(30)));
        assert_eq!(options.max_attempts, Some(1));
    }

    fn render(current: Option<&monitoring::Current>, open: &[(Status, u64)], now: i64) -> String {
        let mut out = observability::PromText::new();
        let open: BTreeMap<Status, u64> = open.iter().copied().collect();
        render_metrics(&mut out, current, Some(&open), UnixMillis(now));
        out.finish()
    }

    async fn current_after_sample(r: &Rig) -> monitoring::Current {
        r.sampler.sample(slot(DAY + 60_000)).await.unwrap();
        monitoring::current(&r.d.db).await.unwrap().unwrap()
    }

    #[tokio::test]
    async fn an_unreadable_incident_count_omits_the_family_instead_of_reporting_zero() {
        let mut out = observability::PromText::new();
        render_metrics(&mut out, None, None, UnixMillis(DAY));
        let text = out.finish();
        assert!(!text.contains("monitoring_open_incidents"), "{text}");
        // A readable count of nothing is a real zero and stays visible.
        let text = render(None, &[], DAY);
        assert!(
            text.contains(r#"monitoring_open_incidents{severity="failing"} 0"#),
            "{text}"
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn metrics_use_fixed_labels_and_report_sample_age() {
        let r = rig().await;
        *r.evaluation.lock().unwrap() = Some((2, 3, ReasonCode::AlertPending, 200));
        let c = current_after_sample(&r).await;
        let text = render(Some(&c), &[(Status::Failing, 1)], DAY + 90_000);
        assert!(text.contains("monitoring_sample_age_seconds 30"), "{text}");
        assert!(text.contains(r#"monitoring_status{component="evaluation",status="failing"} 1"#));
        assert!(text.contains(r#"monitoring_status{component="evaluation",status="healthy"} 0"#));
        assert!(text.contains(r#"monitoring_status{component="overall",status="failing"} 1"#));
        assert!(text.contains(r#"monitoring_open_incidents{severity="failing"} 1"#));
        assert!(text.contains(r#"monitoring_open_incidents{severity="degraded"} 0"#));
        assert!(text.contains(r#"monitoring_oldest_due_age_seconds{component="evaluation"} 200"#));
        // 5 components x 5 statuses, nothing else carries a status label.
        let series = text
            .lines()
            .filter(|l| l.starts_with("monitoring_status{"))
            .count();
        assert_eq!(series, 25);
        for line in text
            .lines()
            .filter(|l| l.contains('{') && l.starts_with("monitoring_"))
        {
            let labels = &line[line.find('{').unwrap() + 1..line.find('}').unwrap()];
            for pair in labels.split(',') {
                let key = pair.split('=').next().unwrap();
                assert!(["component", "status", "severity"].contains(&key), "{line}");
            }
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_stale_sample_reads_as_unknown_in_metrics_never_healthy() {
        let r = rig().await;
        let c = current_after_sample(&r).await;
        let text = render(Some(&c), &[], DAY + 60_000 + 121_000);
        assert!(text.contains("monitoring_sample_age_seconds 121"), "{text}");
        assert!(text.contains(r#"monitoring_status{component="overall",status="unknown"} 1"#));
        assert!(text.contains(r#"monitoring_status{component="overall",status="healthy"} 0"#));
        // At exactly the limit the sample is still current.
        let text = render(Some(&c), &[], DAY + 60_000 + 120_000);
        assert!(text.contains(r#"monitoring_status{component="overall",status="healthy"} 1"#));
    }

    #[test]
    fn before_the_first_sample_there_is_no_age_and_no_status() {
        let text = render(None, &[], DAY);
        let samples: Vec<&str> = text.lines().filter(|l| !l.starts_with('#')).collect();
        assert!(!samples
            .iter()
            .any(|l| l.starts_with("monitoring_sample_age_seconds")));
        assert!(!samples.iter().any(|l| l.starts_with("monitoring_status")));
        assert!(text.contains(r#"monitoring_open_incidents{severity="failing"} 0"#));
    }

    #[derive(Clone, Default)]
    struct Capture(Arc<Mutex<Vec<u8>>>);

    impl std::io::Write for Capture {
        fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
            self.0.lock().unwrap().extend_from_slice(buf);
            Ok(buf.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }

    impl<'a> tracing_subscriber::fmt::MakeWriter<'a> for Capture {
        type Writer = Capture;
        fn make_writer(&'a self) -> Self::Writer {
            self.clone()
        }
    }

    #[test]
    fn transitions_are_logged_with_fixed_fields_only() {
        let capture = Capture::default();
        let subscriber = tracing_subscriber::fmt()
            .json()
            .with_writer(capture.clone())
            .finish();
        tracing::subscriber::with_default(subscriber, || {
            log_transitions(&[
                monitoring::Transition {
                    kind: monitoring::TransitionKind::Opened,
                    component: "evaluation".into(),
                    reason: ReasonCode::AlertPending,
                    severity: Status::Failing,
                    affected: 3,
                },
                monitoring::Transition {
                    kind: monitoring::TransitionKind::Resolved,
                    component: "evaluation".into(),
                    reason: ReasonCode::AlertPending,
                    severity: Status::Failing,
                    affected: 3,
                },
            ]);
        });
        let text = String::from_utf8(capture.0.lock().unwrap().clone()).unwrap();
        let events: Vec<serde_json::Value> = text
            .lines()
            .map(|l| serde_json::from_str(l).unwrap())
            .collect();
        assert_eq!(events.len(), 2);
        let mut keys: Vec<&str> = events[0]["fields"]
            .as_object()
            .unwrap()
            .keys()
            .map(String::as_str)
            .collect();
        keys.sort_unstable();
        assert_eq!(
            keys,
            [
                "affected",
                "component",
                "message",
                "reason",
                "severity",
                "transition"
            ]
        );
        assert_eq!(events[0]["fields"]["transition"], "opened");
        assert_eq!(events[1]["fields"]["transition"], "resolved");
        assert_eq!(events[0]["fields"]["reason"], "alert_pending");
    }
}
