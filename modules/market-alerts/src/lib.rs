//! Market alerts module: alert configuration, the evaluation state machine, durable alert events
//! and the alert commands. Other modules are reached only through `kernel` ports (market data,
//! market demand, notification policy, command admission). Domain code knows no Discord or
//! PostgreSQL types; those live in `store` and `discord`.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

mod delivery;
mod delivery_monitor;
mod demand;
mod discord;
pub mod domain;
mod erase;
mod error;
mod evaluate;
mod jobs;
mod model;
mod monitor;
pub mod retention;
mod service;
mod store;
#[cfg(test)]
mod testkit;
#[cfg(test)]
mod tests;

pub use delivery::{NotificationMetrics, NotificationWorker, SendNotification};
pub use delivery_monitor::DeliveryMonitor;
pub use demand::DemandSync;
pub use discord::{commands, notification, Error as CommandError};
pub use domain::{
    deviation_percent, Alert, Direction, EvalState, Evaluation, InvalidAlert, Phase, Threshold,
};
pub use erase::AlertEraser;
pub use error::AlertError;
pub use evaluate::{EvaluationCounts, EvaluationReport, Evaluator};
pub use jobs::{EvaluateMarketAlerts, MarketAlertsModule};
pub use model::{AlertEvent, AlertId, AlertSpec, Delivery, Status, StoredAlert, HOLDER_PREFIX};
pub use monitor::EvaluationMonitor;
pub use service::{
    format_isk, AlertCounter, AlertPorts, AlertService, AlertSettings, AlertSummary,
};
pub use store::notifications::backfill;
