//! HTTP server: liveness endpoint and graceful shutdown.

use std::future::IntoFuture;
use std::net::SocketAddr;
use std::time::Duration;

use axum::routing::get;
use axum::Router;
use tokio::net::TcpListener;
use tokio_util::sync::CancellationToken;

use crate::error::RunError;

/// The application router. `/healthz` is liveness only: it reports that the process is serving
/// HTTP and deliberately checks no dependency (Redis, SQLite, Discord, ESI).
pub fn router() -> Router {
    Router::new().route("/healthz", get(|| async { "ok" }))
}

/// Binds the HTTP listener.
pub async fn bind(addr: SocketAddr) -> Result<TcpListener, RunError> {
    TcpListener::bind(addr)
        .await
        .map_err(|source| RunError::Bind { addr, source })
}

/// Serves [`router`] until `shutdown` is cancelled, then waits up to `grace` for in-flight
/// requests.
pub async fn serve(
    listener: TcpListener,
    shutdown: CancellationToken,
    grace: Duration,
) -> Result<(), RunError> {
    serve_router(listener, router(), shutdown, grace).await
}

/// Serves `app` until `shutdown` is cancelled, then waits up to `grace` for in-flight requests
/// to finish. Requests still running after `grace` are dropped.
pub async fn serve_router(
    listener: TcpListener,
    app: Router,
    shutdown: CancellationToken,
    grace: Duration,
) -> Result<(), RunError> {
    let signal = shutdown.clone();
    let server = axum::serve(listener, app).with_graceful_shutdown(async move {
        signal.cancelled().await;
    });
    let server = server.into_future();
    tokio::pin!(server);
    tokio::select! {
        result = &mut server => result.map_err(RunError::Serve),
        () = async {
            shutdown.cancelled().await;
            tokio::time::sleep(grace).await;
        } => {
            tracing::warn!(grace_ms = grace.as_millis() as u64, "shutdown grace period elapsed; dropping in-flight requests");
            Ok(())
        }
    }
}
