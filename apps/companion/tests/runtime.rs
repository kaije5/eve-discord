#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::time::Duration;

use base64::{engine::general_purpose::STANDARD, Engine};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};

use accounts::AccountsService;
use companion::config::AppConfig;
use companion::discord::{CommandServices, DiscordGateway, DiscordRunner};
use companion::error::RunError;
use companion::runtime;
use futures_util::future::BoxFuture;
use kernel::{DeliveryFailure, DirectMessage, DiscordUserId, NotificationSink};
use platform_discord::DiscordError;
use tempfile::TempDir;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio_util::sync::CancellationToken;

fn redis_url() -> String {
    std::env::var("REDIS_URL").expect("REDIS_URL must be set; see docs/development/testing.md")
}

fn config(redis: &str, db_path: &str) -> AppConfig {
    config_with_redirect(redis, db_path, "http://localhost:10000/auth/callback")
}

fn config_with_redirect(redis: &str, db_path: &str, redirect: &str) -> AppConfig {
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
        ("EVE__REDIRECT_URI", redirect.to_owned()),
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
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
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
    let err = runtime::start_with(&cfg, CancellationToken::new(), idle().0)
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
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .expect("services stopped in time")
        .unwrap();
}

#[tokio::test]
async fn unwritable_database_path_fails_with_storage_error() {
    let cfg = config(&redis_url(), "/proc/forbidden/companion.db");
    let err = runtime::start_with(&cfg, CancellationToken::new(), idle().0)
        .await
        .err()
        .expect("must fail");
    assert!(err.to_string().to_lowercase().contains("storage"), "{err}");
}

// ---- a fake Discord, so no test reaches the network ----

#[derive(Clone, Copy)]
enum Mode {
    /// Runs until shutdown, then records that it stopped.
    Idle,
    /// Fails to log in.
    FailConnect,
    /// Fails while running.
    FailRun,
}

struct FakeSink;
impl NotificationSink for FakeSink {
    fn send_direct(
        &self,
        _: DiscordUserId,
        _: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        Box::pin(async { Ok(()) })
    }
}

struct FakeGateway {
    mode: Mode,
    stopped: Arc<AtomicBool>,
    accounts: Mutex<Option<Arc<AccountsService>>>,
}

struct FakeRunner {
    mode: Mode,
    stopped: Arc<AtomicBool>,
}

impl DiscordRunner for FakeRunner {
    fn run(
        self: Box<Self>,
        shutdown: CancellationToken,
    ) -> BoxFuture<'static, Result<(), RunError>> {
        Box::pin(async move {
            if matches!(self.mode, Mode::FailRun) {
                return Err(RunError::Discord(DiscordError::Run(
                    "gateway closed".into(),
                )));
            }
            shutdown.cancelled().await;
            self.stopped.store(true, Ordering::SeqCst);
            Ok(())
        })
    }
}

impl DiscordGateway for FakeGateway {
    fn sink(&self) -> Arc<dyn NotificationSink> {
        Arc::new(FakeSink)
    }

    fn connect(
        &self,
        services: CommandServices,
    ) -> BoxFuture<'_, Result<Box<dyn DiscordRunner>, RunError>> {
        *self.accounts.lock().unwrap() = Some(services.accounts);
        let (mode, stopped) = (self.mode, self.stopped.clone());
        Box::pin(async move {
            if matches!(mode, Mode::FailConnect) {
                return Err(RunError::Discord(DiscordError::Login(
                    "registration was refused".into(),
                )));
            }
            Ok(Box::new(FakeRunner { mode, stopped }) as Box<dyn DiscordRunner>)
        })
    }
}

fn gateway(mode: Mode) -> (Arc<dyn DiscordGateway>, Arc<AtomicBool>) {
    let stopped = Arc::new(AtomicBool::new(false));
    (
        Arc::new(FakeGateway {
            mode,
            stopped: stopped.clone(),
            accounts: Mutex::new(None),
        }),
        stopped,
    )
}

fn idle() -> (Arc<dyn DiscordGateway>, Arc<AtomicBool>) {
    gateway(Mode::Idle)
}

async fn get(addr: std::net::SocketAddr, path: &str) -> String {
    let mut stream = TcpStream::connect(addr).await.unwrap();
    let request = format!("GET {path} HTTP/1.1\r\nHost: t\r\nConnection: close\r\n\r\n");
    stream.write_all(request.as_bytes()).await.unwrap();
    let mut out = String::new();
    stream.read_to_string(&mut out).await.unwrap();
    out
}

#[tokio::test]
async fn callback_route_is_served_on_the_configured_path() {
    let dir = TempDir::new().unwrap();
    let cfg = config_with_redirect(
        &redis_url(),
        dir.path().join("c.db").to_str().unwrap(),
        "http://localhost:10000/custom/return",
    );
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let addr = running.http_addr();
    // Reached the accounts handler: an unknown state is refused before any call to EVE.
    let hit = get(addr, "/custom/return?code=c&state=unknown").await;
    assert!(hit.starts_with("HTTP/1.1 400"), "{hit}");
    assert!(
        hit.to_lowercase().contains("cache-control: no-store"),
        "{hit}"
    );
    let miss = get(addr, "/auth/callback?code=c&state=unknown").await;
    assert!(miss.starts_with("HTTP/1.1 404"), "{miss}");
    assert!(get(addr, "/healthz").await.starts_with("HTTP/1.1 200"));
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
}

#[tokio::test]
async fn start_fails_fast_when_discord_login_fails_naming_discord() {
    let dir = TempDir::new().unwrap();
    let cfg = config(&redis_url(), dir.path().join("c.db").to_str().unwrap());
    let err = runtime::start_with(&cfg, CancellationToken::new(), gateway(Mode::FailConnect).0)
        .await
        .err()
        .expect("must fail");
    let text = err.to_string();
    assert!(text.to_lowercase().contains("discord"), "{text}");
    assert!(!text.contains("fake-bot-token"), "{text}");
}

#[tokio::test]
async fn discord_failure_stops_the_other_services_and_names_discord() {
    let dir = TempDir::new().unwrap();
    let cfg = config(&redis_url(), dir.path().join("c.db").to_str().unwrap());
    let running = runtime::start_with(&cfg, CancellationToken::new(), gateway(Mode::FailRun).0)
        .await
        .unwrap();
    let err = tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .expect("a failed gateway stops the app")
        .unwrap_err();
    assert!(err.to_string().to_lowercase().contains("discord"), "{err}");
}

#[tokio::test]
async fn shutdown_stops_the_discord_service() {
    let dir = TempDir::new().unwrap();
    let cfg = config(&redis_url(), dir.path().join("c.db").to_str().unwrap());
    let (gw, stopped) = gateway(Mode::Idle);
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), gw)
        .await
        .unwrap();
    assert!(!stopped.load(Ordering::SeqCst));
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
    assert!(
        stopped.load(Ordering::SeqCst),
        "the gateway was told to stop"
    );
}
