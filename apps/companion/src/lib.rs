//! EVE Companion application: composition root, configuration and HTTP server.

pub mod config;
pub mod error;
pub mod http;
pub mod runtime;
pub mod shutdown;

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
