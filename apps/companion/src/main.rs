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
    // `companion db ...` are offline file commands: no configuration, no secrets.
    let args: Vec<String> = std::env::args().skip(1).collect();
    if args.first().map(String::as_str) == Some("db") {
        return match companion::dbtool::run(&args[1..]).await {
            Ok(text) => {
                println!("{text}");
                ExitCode::SUCCESS
            }
            Err(message) => {
                eprintln!("{message}");
                ExitCode::FAILURE
            }
        };
    }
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
