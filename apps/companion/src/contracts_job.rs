//! Periodic contracts maintenance, using the existing reminder schedule. Repairs market demand
//! even when reminders are off. When contracts is off the registered handler accepts old ticks
//! without doing maintenance.

use std::sync::Arc;
use std::time::Duration;

use contracts::{DemandPublisher, ReminderRunner};
use kernel::{register, Clock, ErrorCategory, Job, JobError, JobRegistrar, Queue};
use platform_storage::schedule::{self, ScheduleSpec};
use platform_storage::Database;
use serde::{Deserialize, Serialize};

use crate::error::RunError;

pub const SCHEDULE_KEY: &str = "contracts-reminders";

/// Reminder thresholds are hours, so a few minutes of lateness does not matter.
pub const INTERVAL: Duration = Duration::from_secs(300);

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ContractsReminderTick {}

impl Job for ContractsReminderTick {
    const JOB_TYPE: &'static str = "ContractsReminderTick";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

/// Registers [`ContractsReminderTick`]: one at a time, bounded by a timeout.
pub fn register_job(
    registrar: &mut dyn JobRegistrar,
    runner: Arc<ReminderRunner>,
    demand: Option<Arc<DemandPublisher>>,
) {
    register::<ContractsReminderTick, _, _>(
        registrar,
        kernel::WorkerOptions {
            timeout: Some(Duration::from_secs(120)),
            max_attempts: None,
            concurrency: 1,
        },
        move |ctx, _job| {
            let runner = Arc::clone(&runner);
            let demand = demand.clone();
            async move {
                let (report, repaired) = tokio::join!(runner.run_once(), async {
                    match demand {
                        Some(demand) => demand.repair_all().await,
                        None => Ok(()),
                    }
                });
                let report = report.map_err(|e| {
                    JobError::new(ErrorCategory::TransientInfra, format!("reminders: {e}"))
                })?;
                if report.sent + report.skipped + report.deferred > 0 {
                    tracing::info!(
                        correlation_id = %ctx.correlation_id,
                        sent = report.sent,
                        skipped = report.skipped,
                        deferred = report.deferred,
                        "contract reminders handled"
                    );
                }
                repaired.map_err(|e| {
                    JobError::new(
                        ErrorCategory::TransientInfra,
                        format!("contracts demand: {e}"),
                    )
                })
            }
        },
    );
}

/// Makes sure the periodic run is scheduled. Safe to run at every start.
pub async fn prepare_schedule(db: &Database, clock: &dyn Clock) -> Result<(), RunError> {
    let payload = serde_json::to_value(ContractsReminderTick::default())
        .map_err(|e| RunError::Task(e.to_string()))?;
    let spec = ScheduleSpec {
        schedule_key: SCHEDULE_KEY.to_owned(),
        queue: <ContractsReminderTick as Job>::QUEUE,
        job_type: <ContractsReminderTick as Job>::JOB_TYPE.to_owned(),
        schema_version: <ContractsReminderTick as Job>::SCHEMA_VERSION,
        payload,
        interval: Some(INTERVAL),
        first_run_at: clock.now(),
    };
    schedule::upsert(db, &spec, clock.now()).await?;
    Ok(())
}
