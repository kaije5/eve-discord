//! Scheduled reference-data runs for L01 (ADR 0038): the daily SDE recipe check and the hourly
//! cost index and adjusted price refresh. When a switch is off the registered handler accepts old
//! ticks and does nothing, so turning a feed off never leaves a failing schedule behind.

use std::sync::Arc;
use std::time::Duration;

use industry::{CostRefresh, RecipeSync};
use kernel::{register, Clock, Job, JobError, JobRegistrar, Queue};
use platform_storage::schedule::{self, ScheduleSpec};
use platform_storage::Database;
use serde::{Deserialize, Serialize};

use crate::error::RunError;

pub const RECIPE_SCHEDULE_KEY: &str = "industry-recipe-check";
pub const COST_SCHEDULE_KEY: &str = "industry-cost-refresh";
/// The recipe table changes a few times a year; a daily look at its version is plenty.
pub const RECIPE_INTERVAL: Duration = Duration::from_secs(86_400);
/// ESI caches both public lists for about an hour.
pub const COST_INTERVAL: Duration = Duration::from_secs(3_600);

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct IndustryRecipeCheck {}

impl Job for IndustryRecipeCheck {
    const JOB_TYPE: &'static str = "IndustryRecipeCheck";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

#[derive(Debug, Clone, Default, Serialize, Deserialize)]
pub struct IndustryCostRefresh {}

impl Job for IndustryCostRefresh {
    const JOB_TYPE: &'static str = "IndustryCostRefresh";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

fn options() -> kernel::WorkerOptions {
    kernel::WorkerOptions {
        // The recipe table is a few megabytes; five minutes covers a slow link.
        timeout: Some(Duration::from_secs(300)),
        max_attempts: None,
        concurrency: 1,
    }
}

fn job_error(what: &str, error: &kernel::PortError) -> JobError {
    JobError::new(error.category, format!("{what}: {}", error.message))
}

/// Registers both jobs. `None` for a feed that is switched off.
pub fn register_jobs(
    registrar: &mut dyn JobRegistrar,
    recipes: Option<Arc<RecipeSync>>,
    costs: Option<Arc<CostRefresh>>,
) {
    register::<IndustryRecipeCheck, _, _>(registrar, options(), move |ctx, _job| {
        let recipes = recipes.clone();
        async move {
            let Some(recipes) = recipes else {
                return Ok(());
            };
            let outcome = recipes
                .run_once()
                .await
                .map_err(|e| job_error("industry recipes", &e))?;
            tracing::info!(correlation_id = %ctx.correlation_id, ?outcome, "industry recipe check done");
            Ok(())
        }
    });
    register::<IndustryCostRefresh, _, _>(registrar, options(), move |ctx, _job| {
        let costs = costs.clone();
        async move {
            let Some(costs) = costs else {
                return Ok(());
            };
            let outcome = costs
                .run_once()
                .await
                .map_err(|e| job_error("industry cost data", &e))?;
            tracing::info!(correlation_id = %ctx.correlation_id, ?outcome, "industry cost data refreshed");
            Ok(())
        }
    });
}

async fn upsert<J: Job + Serialize + Default>(
    db: &Database,
    clock: &dyn Clock,
    key: &str,
    interval: Duration,
) -> Result<(), RunError> {
    let payload = serde_json::to_value(J::default()).map_err(|e| RunError::Task(e.to_string()))?;
    let spec = ScheduleSpec {
        schedule_key: key.to_owned(),
        queue: J::QUEUE,
        job_type: J::JOB_TYPE.to_owned(),
        schema_version: J::SCHEMA_VERSION,
        payload,
        interval: Some(interval),
        first_run_at: clock.now(),
    };
    schedule::upsert(db, &spec, clock.now()).await?;
    Ok(())
}

/// Makes sure the enabled runs are scheduled. Safe to run at every start.
pub async fn prepare_schedules(
    db: &Database,
    clock: &dyn Clock,
    recipes_enabled: bool,
    costs_enabled: bool,
) -> Result<(), RunError> {
    if recipes_enabled {
        upsert::<IndustryRecipeCheck>(db, clock, RECIPE_SCHEDULE_KEY, RECIPE_INTERVAL).await?;
    }
    if costs_enabled {
        upsert::<IndustryCostRefresh>(db, clock, COST_SCHEDULE_KEY, COST_INTERVAL).await?;
    }
    Ok(())
}
