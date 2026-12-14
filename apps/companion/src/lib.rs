//! EVE Companion application: composition root, configuration and HTTP server.

pub mod config;
pub mod error;
pub mod http;
pub mod shutdown;

use tokio_util::sync::CancellationToken;

use crate::config::AppConfig;
use crate::error::RunError;

/// Binds the HTTP listener and serves until `shutdown` is cancelled.
pub async fn run(config: &AppConfig, shutdown: CancellationToken) -> Result<(), RunError> {
    let listener = http::bind(config.app.bind_addr).await?;
    tracing::info!(
        environment = ?config.app.environment,
        bind_addr = %config.app.bind_addr,
        "http server listening"
    );
    http::serve(listener, shutdown, config.app.shutdown_timeout).await?;
    tracing::info!("shutdown complete");
    Ok(())
}
