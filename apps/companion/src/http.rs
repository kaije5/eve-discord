//! HTTP server: liveness endpoint and graceful shutdown.

use std::future::{Future, IntoFuture};
use std::net::SocketAddr;
use std::pin::Pin;
use std::sync::Arc;
use std::time::Duration;

use axum::extract::Request;
use axum::http::header;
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

/// Routes the operational endpoints own. The OAuth callback path must not equal one of them.
pub const RESERVED_PATHS: [&str; 3] = ["/healthz", "/readyz", "/metrics"];

type BoxFuture<T> = Pin<Box<dyn Future<Output = T> + Send>>;
type ProbeFn = Arc<dyn Fn() -> BoxFuture<bool> + Send + Sync>;
type MetricsFn = Arc<dyn Fn() -> BoxFuture<String> + Send + Sync>;

/// Readiness probes and the metrics renderer behind `/readyz` and `/metrics`.
#[derive(Clone)]
pub struct Ops {
    probes: Vec<(&'static str, ProbeFn)>,
    metrics: MetricsFn,
    timeout: Duration,
}

impl Ops {
    /// `timeout` bounds every probe; a probe that does not answer in time counts as failed.
    #[must_use]
    pub fn new(timeout: Duration) -> Self {
        Self {
            probes: Vec::new(),
            metrics: Arc::new(|| Box::pin(async { String::new() })),
            timeout,
        }
    }

    /// Adds a dependency check. `name` is a fixed identifier: it is the only thing a failed
    /// `/readyz` reveals.
    #[must_use]
    pub fn probe<F, Fut>(mut self, name: &'static str, check: F) -> Self
    where
        F: Fn() -> Fut + Send + Sync + 'static,
        Fut: Future<Output = bool> + Send + 'static,
    {
        self.probes
            .push((name, Arc::new(move || Box::pin(check()) as BoxFuture<bool>)));
        self
    }

    #[must_use]
    pub fn metrics<F, Fut>(mut self, render: F) -> Self
    where
        F: Fn() -> Fut + Send + Sync + 'static,
        Fut: Future<Output = String> + Send + 'static,
    {
        self.metrics = Arc::new(move || Box::pin(render()) as BoxFuture<String>);
        self
    }

    async fn failing(&self) -> Vec<&'static str> {
        let timeout = self.timeout;
        let checks = self.probes.iter().map(|(name, probe)| {
            let fut = probe();
            async move {
                let ok = tokio::time::timeout(timeout, fut).await.unwrap_or(false);
                (*name, ok)
            }
        });
        futures_util::future::join_all(checks)
            .await
            .into_iter()
            .filter_map(|(name, ok)| (!ok).then_some(name))
            .collect()
    }
}

/// `/readyz` and `/metrics`. Readiness covers only what the service cannot work without
/// (SQLite, Redis); Discord and ESI outages never make it fail.
pub fn ops_router(ops: Ops) -> Router {
    let ready = ops.clone();
    Router::new()
        .route(
            "/readyz",
            get(move || {
                let ops = ready.clone();
                async move {
                    let failing = ops.failing().await;
                    if failing.is_empty() {
                        (StatusCode::OK, "ready".to_owned())
                    } else {
                        (
                            StatusCode::SERVICE_UNAVAILABLE,
                            format!("not ready: {}", failing.join(", ")),
                        )
                    }
                }
            }),
        )
        .route(
            "/metrics",
            get(move || {
                let ops = ops.clone();
                async move {
                    let body = (ops.metrics)().await;
                    (
                        [(
                            header::CONTENT_TYPE,
                            "text/plain; version=0.0.4; charset=utf-8",
                        )],
                        body,
                    )
                }
            }),
        )
}

/// Renders the job counters in Prometheus text.
#[must_use]
pub fn render_job_metrics(m: &platform_jobs::MetricsSnapshot) -> String {
    let mut out = observability::PromText::new();
    out.counter(
        "jobs_queued_total",
        "Jobs this process started running.",
        m.started,
    );
    out.counter(
        "jobs_completed_total",
        "Jobs that finished successfully.",
        m.succeeded,
    );
    out.counter_labelled(
        "jobs_failed_total",
        "Job attempts that failed, by what happened next.",
        &[
            (&[("outcome", "retry")], m.retried),
            (&[("outcome", "dead_letter")], m.dead_lettered),
        ],
    );
    out.counter(
        "jobs_duplicate_total",
        "Jobs skipped because they already finished.",
        m.skipped_duplicate,
    );
    out.gauge("workers_active", "Jobs running now.", m.in_flight);
    out.gauge(
        "workers_active_max",
        "Most jobs running at once.",
        m.max_in_flight,
    );
    out.finish()
}
