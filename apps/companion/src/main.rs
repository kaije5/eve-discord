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
            // Logging may not be initialized yet; error messages never contain secrets.
            eprintln!("fatal: {error}");
            ExitCode::FAILURE
        }
    }
}
