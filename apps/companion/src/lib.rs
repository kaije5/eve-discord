//! EVE Companion application: composition root, configuration and HTTP server.

#![cfg_attr(test, allow(clippy::unwrap_used, clippy::expect_used))]

pub mod colonies_job;
pub mod config;
pub mod contracts_job;
pub mod discord;
pub mod error;
pub mod http;
pub mod industry_job;
pub mod metrics;
pub mod monitoring;
pub mod monitoring_api;
pub mod planning_adapters;
pub mod retention;
pub mod runtime;
pub mod sampler;
pub mod shutdown;
pub mod web_assets;
pub mod wiring;

use tokio_util::sync::CancellationToken;

use crate::config::AppConfig;
use crate::error::RunError;

/// Starts every service and runs until `shutdown` is cancelled.
pub async fn run(config: &AppConfig, shutdown: CancellationToken) -> Result<(), RunError> {
    let running = runtime::start(config, shutdown).await?;
    tracing::info!(
        environment = ?config.app.environment,
        bind_addr = %running.http_addr(),
        "services started"
    );
    running.wait().await?;
    tracing::info!("shutdown complete");
    Ok(())
}
