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

/// The binary takes no arguments. `companion db ...` was removed with the SQLite tools; running it
/// must fail instead of starting the live services.
fn unexpected_arguments(args: &[String]) -> Option<String> {
    let first = args.first()?;
    Some(if first == "db" {
        "the `companion db` commands were removed; back up and restore PostgreSQL with scripts/backup.sh and scripts/restore.sh".to_owned()
    } else {
        format!("unexpected argument `{first}`: companion takes no arguments")
    })
}

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    if let Some(message) = unexpected_arguments(&args) {
        eprintln!("{message}");
        return ExitCode::FAILURE;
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

#[cfg(test)]
mod tests {
    use super::unexpected_arguments;

    fn args(list: &[&str]) -> Vec<String> {
        list.iter().map(|a| (*a).to_owned()).collect()
    }

    #[test]
    fn no_arguments_start_the_service() {
        assert!(unexpected_arguments(&[]).is_none());
    }

    #[test]
    fn the_removed_db_commands_are_refused_not_started() {
        let message =
            unexpected_arguments(&args(&["db", "backup", "a", "b"])).expect("db is refused");
        assert!(message.contains("removed"), "{message}");
    }

    #[test]
    fn any_other_argument_is_refused() {
        assert!(unexpected_arguments(&args(&["--help"]))
            .unwrap()
            .contains("--help"));
    }
}
