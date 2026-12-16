//! Process signal handling.

use tokio_util::sync::CancellationToken;

use crate::error::RunError;

/// Exit status after a forced stop: 128 + SIGINT, as shells report an interrupted process.
const FORCED_EXIT: i32 = 130;

/// Cancels `token` when the process receives SIGTERM or Ctrl-C, and exits at once on a second
/// signal, so an operator is never stuck behind a slow drain.
///
/// Handlers are installed before this function returns, so a signal sent immediately afterwards
/// cancels the token instead of terminating the process. Must be called inside a Tokio runtime.
pub fn spawn_signal_listener(token: CancellationToken) -> Result<(), RunError> {
    let (tx, rx) = tokio::sync::mpsc::channel(4);
    #[cfg(unix)]
    {
        use tokio::signal::unix::{signal, SignalKind};
        let mut terminate = signal(SignalKind::terminate()).map_err(RunError::Signals)?;
        let mut interrupt = signal(SignalKind::interrupt()).map_err(RunError::Signals)?;
        tokio::spawn(async move {
            loop {
                let name = tokio::select! {
                    Some(()) = terminate.recv() => "SIGTERM",
                    Some(()) = interrupt.recv() => "SIGINT",
                    else => return,
                };
                if tx.send(name).await.is_err() {
                    return;
                }
            }
        });
    }
    #[cfg(not(unix))]
    {
        // Deployment targets Linux; elsewhere only Ctrl-C is handled, and registration is not
        // guaranteed before this function returns.
        tokio::spawn(async move {
            while tokio::signal::ctrl_c().await.is_ok() {
                if tx.send("Ctrl-C").await.is_err() {
                    return;
                }
            }
        });
    }
    tokio::spawn(on_signals(rx, token, || std::process::exit(FORCED_EXIT)));
    Ok(())
}

/// The first signal cancels `token`; a second one calls `force_exit`.
async fn on_signals(
    mut signals: tokio::sync::mpsc::Receiver<&'static str>,
    token: CancellationToken,
    force_exit: impl FnOnce(),
) {
    let Some(name) = signals.recv().await else {
        return;
    };
    tracing::info!(
        signal = name,
        "shutting down; send the signal again to stop at once"
    );
    token.cancel();
    if let Some(name) = signals.recv().await {
        tracing::warn!(
            signal = name,
            "second signal; exiting without finishing the drain"
        );
        force_exit();
    }
}

#[cfg(test)]
#[allow(clippy::unwrap_used)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::Arc;
    use tokio::sync::mpsc;

    #[tokio::test]
    async fn first_signal_drains_and_second_forces_exit() {
        let (tx, rx) = mpsc::channel(4);
        let token = CancellationToken::new();
        let forced = Arc::new(AtomicBool::new(false));
        let task = tokio::spawn(on_signals(rx, token.clone(), {
            let forced = forced.clone();
            move || forced.store(true, Ordering::SeqCst)
        }));
        tx.send("SIGTERM").await.unwrap();
        token.cancelled().await;
        assert!(!forced.load(Ordering::SeqCst), "one signal only drains");
        tx.send("SIGINT").await.unwrap();
        task.await.unwrap();
        assert!(forced.load(Ordering::SeqCst));
    }

    #[tokio::test]
    async fn a_closed_signal_source_never_forces_exit() {
        let (tx, rx) = mpsc::channel(4);
        let token = CancellationToken::new();
        let forced = Arc::new(AtomicBool::new(false));
        tx.send("SIGTERM").await.unwrap();
        drop(tx);
        on_signals(rx, token.clone(), {
            let forced = forced.clone();
            move || forced.store(true, Ordering::SeqCst)
        })
        .await;
        assert!(token.is_cancelled());
        assert!(!forced.load(Ordering::SeqCst));
    }
}
