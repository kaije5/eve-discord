//! HTTP server: liveness endpoint and graceful shutdown.

use std::future::IntoFuture;
use std::net::SocketAddr;
use std::time::Duration;

use axum::extract::Request;
use axum::http::StatusCode;
use axum::middleware::{self, Next};
use axum::response::IntoResponse;
use axum::routing::get;
use axum::Router;
use tokio::net::TcpListener;
use tokio_util::sync::CancellationToken;

use crate::error::RunError;

/// The application router. `/healthz` is liveness only: it reports that the process is serving
/// HTTP and deliberately checks no dependency (Redis, SQLite, Discord, ESI).
pub fn router() -> Router {
    router_with(Router::new())
}

/// [`router`] plus the routes a module adds (such as the OAuth callback).
pub fn router_with(extra: Router) -> Router {
    Router::new()
        .route("/healthz", get(|| async { "ok" }))
        .merge(extra)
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

/// Extra time, after in-flight requests are cancelled, for their error responses to be flushed.
const CANCEL_FLUSH: Duration = Duration::from_secs(1);

/// Serves `app` until `shutdown` is cancelled, then waits up to `grace` for in-flight requests
/// to finish. Requests still running after `grace` are cancelled: their handlers are dropped and
/// the client receives `503`.
pub async fn serve_router(
    listener: TcpListener,
    app: Router,
    shutdown: CancellationToken,
    grace: Duration,
) -> Result<(), RunError> {
    // axum runs each connection in its own task, so dropping the server future alone would leave
    // handlers running. Every request races this token instead.
    let hard_stop = CancellationToken::new();
    let app = app.layer(middleware::from_fn({
        let hard_stop = hard_stop.clone();
        move |request: Request, next: Next| {
            let hard_stop = hard_stop.clone();
            async move {
                tokio::select! {
                    response = next.run(request) => response,
                    () = hard_stop.cancelled() => StatusCode::SERVICE_UNAVAILABLE.into_response(),
                }
            }
        }
    }));
    let signal = shutdown.clone();
    let server = axum::serve(listener, app)
        .with_graceful_shutdown(async move {
            signal.cancelled().await;
        })
        .into_future();
    tokio::pin!(server);
    tokio::select! {
        result = &mut server => return result.map_err(RunError::Serve),
        () = async {
            shutdown.cancelled().await;
            tokio::time::sleep(grace).await;
        } => {}
    }
    tracing::warn!(
        grace_ms = u64::try_from(grace.as_millis()).unwrap_or(u64::MAX),
        "shutdown grace period elapsed; cancelling in-flight requests"
    );
    hard_stop.cancel();
    match tokio::time::timeout(CANCEL_FLUSH, &mut server).await {
        Ok(result) => result.map_err(RunError::Serve),
        Err(_) => {
            tracing::warn!("connections still open after cancelling requests; exiting anyway");
            Ok(())
        }
    }
}
