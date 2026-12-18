//! The reminder job of the contracts module (P04): queues the reminders that are due and sends
//! them. It lives in the composition root because it ties the module to accounts' Discord user
//! and notification policy through kernel ports. With reminders switched off the handler stays
//! registered and does nothing, so a schedule row left from an earlier run never dead-letters.

use std::sync::Arc;
use std::time::Duration;

use contracts::ReminderRunner;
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
pub fn register_job(registrar: &mut dyn JobRegistrar, runner: Arc<ReminderRunner>) {
    register::<ContractsReminderTick, _, _>(
        registrar,
        kernel::WorkerOptions {
            timeout: Some(Duration::from_secs(120)),
            max_attempts: None,
            concurrency: 1,
        },
        move |ctx, _job| {
            let runner = Arc::clone(&runner);
            async move {
                let report = runner.run_once().await.map_err(|e| {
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
                Ok(())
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
