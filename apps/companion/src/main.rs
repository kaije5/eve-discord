use std::process::ExitCode;

use companion::config::AppConfig;
use companion::error::RunError;
use tokio_util::sync::CancellationToken;

async fn start() -> Result<(), RunError> {
    let config = AppConfig::load()?;
    observability::init_tracing(&config.app.log_level, config.app.log_format)?;
    let shutdown = CancellationToken::new();
    // Install signal handlers before binding so an early SIGTERM is not lost.
    companion::shutdown::spawn_signal_listener(shutdown.clone())?;
    companion::run(&config, shutdown).await
}

#[tokio::main]
async fn main() -> ExitCode {
    match start().await {
        Ok(()) => ExitCode::SUCCESS,
        Err(error) => {
            // Error messages never contain secrets. The structured record reaches the log
            // pipeline when logging is already set up (a no-op otherwise); stderr always works.
            tracing::error!(error = %error, "fatal start-up error");
            eprintln!("fatal: {error}");
            ExitCode::FAILURE
        }
    }
}
