#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::net::SocketAddr;
use std::sync::Arc;
use std::time::Duration;

use axum::routing::get;
use axum::Router;
use companion::error::RunError;
use companion::http::{bind, router, router_with, serve, serve_router};
use companion::shutdown::spawn_signal_listener;
use http_body_util::BodyExt;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::Notify;
use tokio_util::sync::CancellationToken;
use tower::ServiceExt;

async fn local_listener() -> (TcpListener, SocketAddr) {
    let listener = bind("127.0.0.1:0".parse().unwrap()).await.unwrap();
    let addr = listener.local_addr().unwrap();
    (listener, addr)
}

async fn raw_get(addr: SocketAddr, path: &str) -> String {
    let mut stream = TcpStream::connect(addr).await.unwrap();
    let request = format!("GET {path} HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n");
    stream.write_all(request.as_bytes()).await.unwrap();
    let mut response = String::new();
    stream.read_to_string(&mut response).await.unwrap();
    response
}

#[tokio::test]
async fn healthz_returns_200_ok() {
    let response = router()
        .oneshot(
            axum::http::Request::builder()
                .uri("/healthz")
                .body(axum::body::Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), 200);
    let body = response.into_body().collect().await.unwrap().to_bytes();
    assert_eq!(&body[..], b"ok");
}

#[tokio::test]
async fn unknown_path_returns_404() {
    let response = router()
        .oneshot(
            axum::http::Request::builder()
                .uri("/nope")
                .body(axum::body::Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(response.status(), 404);
}

#[tokio::test]
async fn serve_answers_over_a_real_socket_then_stops_when_cancelled() {
    let (listener, addr) = local_listener().await;
    let token = CancellationToken::new();
    let server = tokio::spawn(serve(listener, token.clone(), Duration::from_secs(5)));
    let response = raw_get(addr, "/healthz").await;
    assert!(response.starts_with("HTTP/1.1 200"), "{response}");
    token.cancel();
    let result = tokio::time::timeout(Duration::from_secs(2), server)
        .await
        .unwrap()
        .unwrap();
    assert!(result.is_ok());
}

#[tokio::test]
async fn cancel_before_serve_starts_returns_ok_immediately() {
    let (listener, _) = local_listener().await;
    let token = CancellationToken::new();
    token.cancel();
    let result = tokio::time::timeout(
        Duration::from_secs(2),
        serve(listener, token, Duration::from_secs(5)),
    )
    .await
    .unwrap();
    assert!(result.is_ok());
}

#[tokio::test]
async fn in_flight_request_completes_during_shutdown() {
    let started = Arc::new(Notify::new());
    let release = Arc::new(Notify::new());
    let app = {
        let (started, release) = (started.clone(), release.clone());
        Router::new().route(
            "/slow",
            get(move || {
                let (started, release) = (started.clone(), release.clone());
                async move {
                    started.notify_one();
                    release.notified().await;
                    "done"
                }
            }),
        )
    };
    let (listener, addr) = local_listener().await;
    let token = CancellationToken::new();
    let mut server = tokio::spawn(serve_router(
        listener,
        app,
        token.clone(),
        Duration::from_secs(5),
    ));
    let client = tokio::spawn(raw_get(addr, "/slow"));
    started.notified().await;
    token.cancel();
    assert!(
        tokio::time::timeout(Duration::from_millis(100), &mut server)
            .await
            .is_err(),
        "server must wait for the in-flight request"
    );
    release.notify_one();
    let response = client.await.unwrap();
    assert!(
        response.starts_with("HTTP/1.1 200") && response.ends_with("done"),
        "{response}"
    );
    let result = tokio::time::timeout(Duration::from_secs(2), server)
        .await
        .unwrap()
        .unwrap();
    assert!(result.is_ok());
}

/// Notifies when dropped, so a test can tell that a handler future was cancelled.
struct DropSignal(Arc<Notify>);

impl Drop for DropSignal {
    fn drop(&mut self) {
        self.0.notify_one();
    }
}

#[tokio::test]
async fn serve_stops_after_grace_and_cancels_hanging_request() {
    let started = Arc::new(Notify::new());
    let dropped = Arc::new(Notify::new());
    let app = {
        let (started, dropped) = (started.clone(), dropped.clone());
        Router::new().route(
            "/hang",
            get(move || {
                let (started, dropped) = (started.clone(), dropped.clone());
                async move {
                    let _guard = DropSignal(dropped);
                    started.notify_one();
                    std::future::pending::<&'static str>().await
                }
            }),
        )
    };
    let (listener, addr) = local_listener().await;
    let token = CancellationToken::new();
    let server = tokio::spawn(serve_router(
        listener,
        app,
        token.clone(),
        Duration::from_millis(200),
    ));
    let client = tokio::spawn(raw_get(addr, "/hang"));
    started.notified().await;
    token.cancel();
    let result = tokio::time::timeout(Duration::from_secs(2), server)
        .await
        .unwrap()
        .unwrap();
    assert!(result.is_ok());

    // The runtime is still alive here, so a handler that survived the deadline would still be
    // running. It must have been dropped, and the client must see the connection end.
    tokio::time::timeout(Duration::from_secs(1), dropped.notified())
        .await
        .expect("hanging handler was still running after the grace period");
    let response = tokio::time::timeout(Duration::from_secs(2), client)
        .await
        .unwrap()
        .unwrap();
    assert!(response.starts_with("HTTP/1.1 503"), "{response}");
}

#[tokio::test]
async fn bind_error_when_port_in_use() {
    let (_held, addr) = local_listener().await;
    let err = bind(addr).await.unwrap_err();
    match err {
        RunError::Bind { addr: got, .. } => assert_eq!(got, addr),
        other => panic!("expected Bind error, got {other:?}"),
    }
}

#[cfg(unix)]
#[tokio::test]
async fn sigterm_cancels_the_shutdown_token() {
    let token = CancellationToken::new();
    spawn_signal_listener(token.clone()).unwrap();
    let status = std::process::Command::new("kill")
        .args(["-TERM", &std::process::id().to_string()])
        .status()
        .unwrap();
    assert!(status.success());
    tokio::time::timeout(Duration::from_secs(2), token.cancelled())
        .await
        .unwrap();
}

#[tokio::test]
async fn router_with_adds_routes_and_keeps_healthz() {
    let app = router_with(Router::new().route("/auth/callback", get(|| async { "callback" })));
    for (path, expected) in [("/healthz", "ok"), ("/auth/callback", "callback")] {
        let response = app
            .clone()
            .oneshot(
                axum::http::Request::builder()
                    .uri(path)
                    .body(axum::body::Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), 200, "{path}");
        let body = response.into_body().collect().await.unwrap().to_bytes();
        assert_eq!(&body[..], expected.as_bytes());
    }
}

mod ops {
    use super::*;
    use companion::http::{ops_router, Ops};
    use std::sync::atomic::{AtomicBool, Ordering};

    async fn get(app: Router, path: &str) -> (u16, String) {
        let response = app
            .oneshot(
                axum::http::Request::builder()
                    .uri(path)
                    .body(axum::body::Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        let status = response.status().as_u16();
        let body = response.into_body().collect().await.unwrap().to_bytes();
        (status, String::from_utf8(body.to_vec()).unwrap())
    }

    fn toggled(flag: Arc<AtomicBool>) -> Ops {
        Ops::new(Duration::from_millis(200))
            .probe("postgres", move || {
                let flag = flag.clone();
                async move { flag.load(Ordering::SeqCst) }
            })
            .probe("redis", || async { true })
            .metrics(|| async { "jobs_completed_total 1\n".to_owned() })
    }

    #[tokio::test]
    async fn readyz_reports_failure_then_recovers_without_restart() {
        let up = Arc::new(AtomicBool::new(false));
        let app = ops_router(toggled(up.clone()));
        let (status, body) = get(app.clone(), "/readyz").await;
        assert_eq!(status, 503);
        assert!(body.contains("postgres"), "{body}");
        assert!(!body.contains("redis"), "{body}");
        up.store(true, Ordering::SeqCst);
        let (status, body) = get(app.clone(), "/readyz").await;
        assert_eq!((status, body.as_str()), (200, "ready"));
        // Liveness never depends on dependencies.
        up.store(false, Ordering::SeqCst);
        let (status, _) = get(router_with(app), "/healthz").await;
        assert_eq!(status, 200);
    }

    #[tokio::test]
    async fn a_hanging_probe_times_out_as_not_ready() {
        let ops = Ops::new(Duration::from_millis(50))
            .probe("redis", || async {
                std::future::pending::<()>().await;
                true
            })
            .metrics(|| async { String::new() });
        let (status, body) = get(ops_router(ops), "/readyz").await;
        assert_eq!(status, 503);
        assert!(body.contains("redis"));
    }

    #[tokio::test]
    async fn metrics_serves_prometheus_text() {
        let app = ops_router(toggled(Arc::new(AtomicBool::new(true))));
        let response = app
            .oneshot(
                axum::http::Request::builder()
                    .uri("/metrics")
                    .body(axum::body::Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(response.status(), 200);
        let ct = response.headers()["content-type"]
            .to_str()
            .unwrap()
            .to_owned();
        assert!(ct.starts_with("text/plain; version=0.0.4"), "{ct}");
        let body = response.into_body().collect().await.unwrap().to_bytes();
        assert_eq!(&body[..], b"jobs_completed_total 1\n");
    }
}
