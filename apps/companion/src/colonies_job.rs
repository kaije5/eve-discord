//! Periodic extractor reminders, using the existing schedule. When colonies or reminders are off
//! the registered handler accepts old ticks without doing anything, and touches no data: stopping
//! reminders never loses a confirmed pickup.

use std::sync::Arc;
use std::time::Duration;

use colonies::ReminderRunner;
use kernel::{register, Clock, ErrorCategory, Job, JobError, JobRegistrar, Queue};
use platform_storage::schedule::{self, ScheduleSpec};
use platform_storage::Database;
use serde::{Deserialize, Serialize};

use crate::error::RunError;

pub const SCHEDULE_KEY: &str = "colonies-reminders";

/// Reminder leads are hours, so a few minutes of lateness does not matter.
pub const INTERVAL: Duration = Duration::from_secs(300);

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct ColoniesReminderTick {}

impl Job for ColoniesReminderTick {
    const JOB_TYPE: &'static str = "ColoniesReminderTick";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

/// Registers [`ColoniesReminderTick`]: one at a time, bounded by a timeout.
pub fn register_job(registrar: &mut dyn JobRegistrar, runner: Arc<ReminderRunner>) {
    register::<ColoniesReminderTick, _, _>(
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
                        "colony reminders handled"
                    );
                }
                Ok(())
            }
        },
    );
}

/// Makes sure the periodic run is scheduled. Safe to run at every start.
pub async fn prepare_schedule(db: &Database, clock: &dyn Clock) -> Result<(), RunError> {
    let payload = serde_json::to_value(ColoniesReminderTick::default())
        .map_err(|e| RunError::Task(e.to_string()))?;
    let spec = ScheduleSpec {
        schedule_key: SCHEDULE_KEY.to_owned(),
        queue: <ColoniesReminderTick as Job>::QUEUE,
        job_type: <ColoniesReminderTick as Job>::JOB_TYPE.to_owned(),
        schema_version: <ColoniesReminderTick as Job>::SCHEMA_VERSION,
        payload,
        interval: Some(INTERVAL),
        first_run_at: clock.now(),
    };
    schedule::upsert(db, &spec, clock.now()).await?;
    Ok(())
}
