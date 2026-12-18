//! The retention job: applies the configured retention periods through the platform and module
//! prune functions (ADR 0014). It lives in the composition root because it orchestrates several
//! modules, which may not depend on each other.
//!
//! A run works in rounds of at most `batch` rows per kind and stops after `max_rounds` or when
//! nothing is left to remove, so a large backlog is cleared over several scheduled runs instead
//! of one long series of transactions.

use std::sync::Arc;
use std::time::Duration;

use kernel::{register, Clock, ErrorCategory, Job, JobError, JobRegistrar, Queue, UnixMillis};
use platform_storage::{retention as platform_retention, Database};
use serde::{Deserialize, Serialize};

use crate::config::AppConfig;

/// Schedule key of the periodic run.
pub const SCHEDULE_KEY: &str = "retention";

/// How often the job runs.
pub const INTERVAL: Duration = Duration::from_secs(600);

const MS_PER_DAY: i64 = 86_400_000;

/// Applies the retention periods once.
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct RunRetention {}

impl Job for RunRetention {
    const JOB_TYPE: &'static str = "RunRetention";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

/// What to keep and how much to do per run.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Settings {
    pub snapshot_days: u32,
    pub history_days: u32,
    pub job_days: u32,
    pub event_days: u32,
    /// The longest baseline window; history is never pruned below it.
    pub baseline_floor_days: u32,
    /// Rows per kind per round.
    pub batch: u32,
    /// Rounds per run.
    pub max_rounds: u32,
}

impl Settings {
    #[must_use]
    pub fn from_config(config: &AppConfig) -> Self {
        let db = &config.database;
        Self {
            snapshot_days: db.snapshot_retention_days,
            history_days: db.history_retention_days,
            job_days: db.job_retention_days,
            event_days: db.event_retention_days,
            baseline_floor_days: config
                .market
                .supported_periods_days
                .iter()
                .copied()
                .max()
                .unwrap_or(0),
            batch: 500,
            max_rounds: 20,
        }
    }
}

/// Rows removed by one run.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Totals {
    pub jobs: u64,
    pub snapshots: u64,
    pub history_rows: u64,
    pub events: u64,
    pub alerts: u64,
    /// Monitoring history buckets and resolved incidents older than seven days.
    pub monitoring_buckets: u64,
    pub monitoring_incidents: u64,
    /// Rounds that removed something.
    pub rounds: u32,
    /// The run stopped at `max_rounds` with work possibly left.
    pub more: bool,
}

fn cutoff(now: UnixMillis, days: u32) -> UnixMillis {
    UnixMillis(
        now.as_i64()
            .saturating_sub(i64::from(days).saturating_mul(MS_PER_DAY)),
    )
}

/// Runs retention rounds until nothing is left, `max_rounds` is reached or `stop` returns true.
pub async fn run_once(
    db: &Database,
    clock: &dyn Clock,
    settings: &Settings,
    stop: impl Fn() -> bool,
) -> Result<Totals, JobError> {
    let to_job_error = |e: &dyn std::fmt::Display| {
        JobError::new(ErrorCategory::TransientInfra, format!("retention: {e}"))
    };
    let mut totals = Totals::default();
    for _ in 0..settings.max_rounds {
        if stop() {
            return Ok(totals);
        }
        let now = clock.now();
        let jobs =
            platform_retention::prune_jobs(db, cutoff(now, settings.job_days), settings.batch)
                .await
                .map_err(|e| to_job_error(&e))?;
        let market = market_data::retention::prune(
            db,
            now,
            &market_data::retention::RetentionPolicy {
                snapshot_days: settings.snapshot_days,
                history_days: settings.history_days,
                baseline_floor_days: settings.baseline_floor_days,
            },
            settings.batch,
        )
        .await
        .map_err(|e| to_job_error(&e))?;
        let alerts =
            market_alerts::retention::prune(db, cutoff(now, settings.event_days), settings.batch)
                .await
                .map_err(|e| to_job_error(&e))?;
        let monitoring = platform_storage::monitoring::prune(db, now, settings.batch)
            .await
            .map_err(|e| to_job_error(&e))?;
        if jobs == 0
            && market.is_empty()
            && alerts.is_empty()
            && monitoring.buckets == 0
            && monitoring.incidents == 0
        {
            return Ok(totals);
        }
        totals.jobs += jobs;
        totals.snapshots += market.snapshots;
        totals.history_rows += market.history_rows;
        totals.events += alerts.events;
        totals.alerts += alerts.alerts;
        totals.monitoring_buckets += monitoring.buckets;
        totals.monitoring_incidents += monitoring.incidents;
        totals.rounds += 1;
    }
    totals.more = true;
    Ok(totals)
}

/// Registers [`RunRetention`]: one at a time, bounded by a timeout.
pub fn register_job(
    registrar: &mut dyn JobRegistrar,
    db: Database,
    clock: Arc<dyn Clock>,
    settings: Settings,
) {
    register::<RunRetention, _, _>(
        registrar,
        kernel::WorkerOptions {
            timeout: Some(Duration::from_secs(300)),
            max_attempts: None,
            concurrency: 1,
        },
        move |ctx, _job| {
            let db = db.clone();
            let clock = Arc::clone(&clock);
            async move {
                let totals =
                    run_once(&db, clock.as_ref(), &settings, || ctx.cancel.is_cancelled()).await?;
                tracing::info!(
                    correlation_id = %ctx.correlation_id,
                    jobs = totals.jobs,
                    snapshots = totals.snapshots,
                    history_rows = totals.history_rows,
                    events = totals.events,
                    alerts = totals.alerts,
                    monitoring_buckets = totals.monitoring_buckets,
                    monitoring_incidents = totals.monitoring_incidents,
                    rounds = totals.rounds,
                    more = totals.more,
                    "retention run finished"
                );
                Ok(())
            }
        },
    );
}
