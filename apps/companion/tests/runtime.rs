#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::time::Duration;

use base64::{engine::general_purpose::STANDARD, Engine};
use companion::config::AppConfig;
use companion::runtime;
use tempfile::TempDir;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio_util::sync::CancellationToken;

fn redis_url() -> String {
    std::env::var("REDIS_URL").expect("REDIS_URL must be set; see docs/development/testing.md")
}

fn config(redis: &str, db_path: &str) -> AppConfig {
    let p = "EVE_COMPANION__";
    let pairs = [
        ("APP__ENVIRONMENT", "development".to_owned()),
        ("APP__BIND_ADDR", "127.0.0.1:0".to_owned()),
        ("APP__PUBLIC_BASE_URL", "http://localhost:10000".to_owned()),
        ("APP__SHUTDOWN_TIMEOUT_SECS", "2".to_owned()),
        ("DISCORD__APPLICATION_ID", "123456789012345678".to_owned()),
        ("DISCORD__BOT_TOKEN", "fake-bot-token".to_owned()),
        ("EVE__CLIENT_ID", "fake".to_owned()),
        ("EVE__CLIENT_SECRET", "fake-secret".to_owned()),
        (
            "EVE__REDIRECT_URI",
            "http://localhost:10000/auth/callback".to_owned(),
        ),
        ("SECURITY__ENCRYPTION_KEY", STANDARD.encode([7u8; 32])),
        ("REDIS__URL", redis.to_owned()),
        (
            "REDIS__KEY_NAMESPACE",
            format!("test-{}", uuid::Uuid::new_v4()),
        ),
        ("DATABASE__PATH", db_path.to_owned()),
    ]
    .into_iter()
    .map(|(k, v)| (format!("{p}{k}"), v));
    AppConfig::from_pairs(pairs).unwrap()
}

async fn healthz(addr: std::net::SocketAddr) -> String {
    let mut stream = TcpStream::connect(addr).await.unwrap();
    stream
        .write_all(b"GET /healthz HTTP/1.1\r\nHost: t\r\nConnection: close\r\n\r\n")
        .await
        .unwrap();
    let mut out = String::new();
    stream.read_to_string(&mut out).await.unwrap();
    out
}

#[tokio::test]
async fn start_runs_migrations_and_serves_healthz() {
    let dir = TempDir::new().unwrap();
    let db = dir.path().join("data/companion.db");
    let cfg = config(&redis_url(), db.to_str().unwrap());
    let shutdown = CancellationToken::new();
    let running = runtime::start(&cfg, shutdown.clone()).await.unwrap();
    let response = healthz(running.http_addr()).await;
    assert!(response.starts_with("HTTP/1.1 200"), "{response}");
    assert!(db.exists());
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
}

#[tokio::test]
async fn start_fails_naming_redis_when_unreachable() {
    let dir = TempDir::new().unwrap();
    let db = dir.path().join("c.db");
    let cfg = config("redis://:hunter2secret@127.0.0.1:1", db.to_str().unwrap());
    let err = runtime::start(&cfg, CancellationToken::new())
        .await
        .err()
        .expect("must fail");
    let text = err.to_string();
    assert!(text.to_lowercase().contains("redis"), "{text}");
    assert!(
        !text.contains("hunter2secret") && !text.contains("127.0.0.1"),
        "{text}"
    );
}

#[tokio::test]
async fn shutdown_cancels_all_services_and_returns() {
    let dir = TempDir::new().unwrap();
    let cfg = config(&redis_url(), dir.path().join("c.db").to_str().unwrap());
    let shutdown = CancellationToken::new();
    let running = runtime::start(&cfg, shutdown.clone()).await.unwrap();
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .expect("services stopped in time")
        .unwrap();
}

#[tokio::test]
async fn unwritable_database_path_fails_with_storage_error() {
    let cfg = config(&redis_url(), "/proc/forbidden/companion.db");
    let err = runtime::start(&cfg, CancellationToken::new())
        .await
        .err()
        .expect("must fail");
    assert!(err.to_string().to_lowercase().contains("storage"), "{err}");
}
