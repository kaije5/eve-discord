//! Process signal handling.

use tokio_util::sync::CancellationToken;

use crate::error::RunError;

/// Cancels `token` when the process receives SIGTERM or Ctrl-C.
///
/// Handlers are installed before this function returns, so a signal sent immediately afterwards
/// cancels the token instead of terminating the process. Must be called inside a Tokio runtime.
pub fn spawn_signal_listener(token: CancellationToken) -> Result<(), RunError> {
    #[cfg(unix)]
    {
        use tokio::signal::unix::{signal, SignalKind};
        let mut terminate = signal(SignalKind::terminate()).map_err(RunError::Signals)?;
        let mut interrupt = signal(SignalKind::interrupt()).map_err(RunError::Signals)?;
        tokio::spawn(async move {
            tokio::select! {
                _ = terminate.recv() => tracing::info!("received SIGTERM"),
                _ = interrupt.recv() => tracing::info!("received SIGINT"),
            }
            token.cancel();
        });
    }
    #[cfg(not(unix))]
    {
        // Deployment targets Linux; elsewhere only Ctrl-C is handled, and registration is not
        // guaranteed before this function returns.
        tokio::spawn(async move {
            let _ = tokio::signal::ctrl_c().await;
            tracing::info!("received Ctrl-C");
            token.cancel();
        });
    }
    Ok(())
}
