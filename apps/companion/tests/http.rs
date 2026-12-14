#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::net::SocketAddr;
use std::sync::Arc;
use std::time::Duration;

use axum::routing::get;
use axum::Router;
use companion::error::RunError;
use companion::http::{bind, router, serve, serve_router};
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

#[tokio::test]
async fn serve_stops_after_grace_when_request_hangs() {
    let started = Arc::new(Notify::new());
    let app = {
        let started = started.clone();
        Router::new().route(
            "/hang",
            get(move || {
                let started = started.clone();
                async move {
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
    let _client = tokio::spawn(raw_get(addr, "/hang"));
    started.notified().await;
    token.cancel();
    let result = tokio::time::timeout(Duration::from_secs(1), server)
        .await
        .unwrap()
        .unwrap();
    assert!(result.is_ok());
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
