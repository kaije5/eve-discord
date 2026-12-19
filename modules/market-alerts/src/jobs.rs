//! The evaluation job and the module's job registrations.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    register, Job, JobRegistrar, MarketBaselineUpdated, MarketId, MarketSnapshotUpdated, Module,
    Queue, RegionId, TypeId, WorkerOptions,
};
use serde::{Deserialize, Serialize};

use crate::evaluate::Evaluator;

/// Asks for the alerts of one market to be evaluated now: written by alert creation and resume, so
/// an alert whose condition already holds triggers without waiting for the next snapshot.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct EvaluateMarketAlerts {
    pub region_id: u32,
    pub type_id: u32,
}

impl EvaluateMarketAlerts {
    #[must_use]
    pub fn new(market: MarketId) -> Self {
        Self {
            region_id: market.region.get(),
            type_id: market.type_id.get(),
        }
    }
}

impl Job for EvaluateMarketAlerts {
    const JOB_TYPE: &'static str = "EvaluateMarketAlerts";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::AlertsEvaluate;
}

fn market(region_id: u32, type_id: u32) -> MarketId {
    MarketId {
        region: RegionId::new(region_id),
        type_id: TypeId::new(type_id),
    }
}

/// Evaluation runs a few PostgreSQL reads and writes per alert; a market with many alerts still
/// finishes well inside this.
const EVALUATION_TIMEOUT: Duration = Duration::from_secs(60);

/// The market alerts module: consumes both market events and its own evaluation job on
/// `jobs:alerts:evaluate` and delivers approved crossings on `jobs:notifications`.
pub struct MarketAlertsModule {
    evaluator: Arc<Evaluator>,
    delivery: Arc<crate::NotificationWorker>,
}

impl MarketAlertsModule {
    #[must_use]
    pub fn new(evaluator: Arc<Evaluator>, delivery: Arc<crate::NotificationWorker>) -> Self {
        Self {
            evaluator,
            delivery,
        }
    }
}

fn options() -> WorkerOptions {
    WorkerOptions {
        timeout: Some(EVALUATION_TIMEOUT),
        max_attempts: None,
        concurrency: 4,
    }
}

impl Module for MarketAlertsModule {
    fn name(&self) -> &'static str {
        "market-alerts"
    }

    fn register_jobs(&self, registrar: &mut dyn JobRegistrar) {
        let delivery = self.delivery.clone();
        let limits = WorkerOptions {
            timeout: Some(Duration::from_millis(
                crate::delivery::WORKER_TIMEOUT_MS as u64,
            )),
            max_attempts: Some(4),
            concurrency: 2,
        };
        register::<crate::SendNotification, _, _>(registrar, limits, move |ctx, job| {
            let worker = delivery.clone();
            async move {
                worker
                    .run(&ctx, job)
                    .await
                    .map_err(crate::AlertError::into_job_error)
            }
        });
        let evaluator = Arc::clone(&self.evaluator);
        register::<MarketSnapshotUpdated, _, _>(registrar, options(), move |ctx, job| {
            let evaluator = Arc::clone(&evaluator);
            async move {
                evaluator
                    .evaluate_market(market(job.region_id, job.type_id), &ctx)
                    .await
                    .map(|_| ())
                    .map_err(crate::AlertError::into_job_error)
            }
        });
        let evaluator = Arc::clone(&self.evaluator);
        register::<MarketBaselineUpdated, _, _>(registrar, options(), move |ctx, job| {
            let evaluator = Arc::clone(&evaluator);
            async move {
                evaluator
                    .evaluate_market(market(job.region_id, job.type_id), &ctx)
                    .await
                    .map(|_| ())
                    .map_err(crate::AlertError::into_job_error)
            }
        });
        let evaluator = Arc::clone(&self.evaluator);
        register::<EvaluateMarketAlerts, _, _>(registrar, options(), move |ctx, job| {
            let evaluator = Arc::clone(&evaluator);
            async move {
                evaluator
                    .evaluate_market(market(job.region_id, job.type_id), &ctx)
                    .await
                    .map(|_| ())
                    .map_err(crate::AlertError::into_job_error)
            }
        });
    }
}
