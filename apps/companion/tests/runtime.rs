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
use platform_storage::testing::TestDb;
use secrecy::ExposeSecret;
use tempfile::TempDir;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio_util::sync::CancellationToken;

fn redis_url() -> String {
    std::env::var("REDIS_URL").expect("REDIS_URL must be set; see docs/development/testing.md")
}

/// Connection URL of a disposable database that the runtime migrates itself.
fn url(db: &TestDb) -> String {
    db.url().expose_secret().to_owned()
}

fn config(redis: &str, db_url: &str) -> AppConfig {
    config_with_redirect(redis, db_url, "http://localhost:10000/auth/callback")
}

fn config_with_redirect(redis: &str, db_url: &str, redirect: &str) -> AppConfig {
    config_full(redis, db_url, redirect, None)
}

/// `web` is the assets directory of the built shell; `Some` also turns the web API on.
fn config_full(redis: &str, db_url: &str, redirect: &str, web: Option<&str>) -> AppConfig {
    config_grants(redis, db_url, redirect, web, false)
}

/// Like [`config_grants`] with inventory (stock) switched on or off.
fn config_inventory(
    redis: &str,
    db_url: &str,
    web: &str,
    grants: bool,
    inventory: bool,
) -> AppConfig {
    let mut pairs: Vec<(String, String)> = config_pairs(
        redis,
        db_url,
        "http://localhost:10000/auth/callback",
        Some(web),
        grants,
    );
    pairs.push((
        "EVE_COMPANION__INVENTORY__ENABLED".to_owned(),
        inventory.to_string(),
    ));
    AppConfig::from_pairs(pairs).unwrap()
}

fn config_grants(
    redis: &str,
    db_url: &str,
    redirect: &str,
    web: Option<&str>,
    grants: bool,
) -> AppConfig {
    AppConfig::from_pairs(config_pairs(redis, db_url, redirect, web, grants)).unwrap()
}

fn config_pairs(
    redis: &str,
    db_url: &str,
    redirect: &str,
    web: Option<&str>,
    grants: bool,
) -> Vec<(String, String)> {
    let p = "EVE_COMPANION__";
    [
        ("GRANTS__ENABLED", grants.to_string()),
        ("WEB__ENABLED", web.is_some().to_string()),
        ("WEB__ASSETS_DIR", web.unwrap_or("web").to_owned()),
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
        ("DATABASE__URL", db_url.to_owned()),
    ]
    .into_iter()
    .map(|(k, v)| (format!("{p}{k}"), v))
    .collect()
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
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn start_runs_migrations_and_serves_healthz() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let response = healthz(running.http_addr()).await;
    assert!(response.starts_with("HTTP/1.1 200"), "{response}");
    // The runtime applied the migrations itself: the readiness check compares the history.
    let migrated = platform_storage::Database::connect(&runtime::storage_config(&cfg))
        .await
        .unwrap();
    migrated.ping().await.unwrap();
    migrated.close().await;
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn start_fails_naming_redis_when_unreachable() {
    let dir = TestDb::empty().await;
    let cfg = config("redis://:hunter2secret@127.0.0.1:1", &url(&dir));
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
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn shutdown_cancels_all_services_and_returns() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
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
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn an_unreachable_database_fails_with_a_storage_error_that_hides_the_password() {
    let cfg = config(
        &redis_url(),
        "postgres://eve:hunter2secret@127.0.0.1:1/eve_companion",
    );
    let err = runtime::start_with(&cfg, CancellationToken::new(), idle().0)
        .await
        .err()
        .expect("must fail");
    let text = err.to_string();
    assert!(text.to_lowercase().contains("storage"), "{text}");
    assert!(!text.contains("hunter2secret"), "{text}");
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
    /// The dashboard link Discord was offered: `None` until connected, then `Some(link)`.
    dashboard: Arc<Mutex<Option<Option<String>>>>,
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
        *self.dashboard.lock().unwrap() = Some(services.dashboard.map(|d| d.as_str().to_owned()));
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
            dashboard: Arc::default(),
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
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn callback_route_is_served_on_the_configured_path() {
    let dir = TestDb::empty().await;
    let cfg = config_with_redirect(
        &redis_url(),
        &url(&dir),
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
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn start_fails_fast_when_discord_login_fails_naming_discord() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
    let err = runtime::start_with(&cfg, CancellationToken::new(), gateway(Mode::FailConnect).0)
        .await
        .err()
        .expect("must fail");
    let text = err.to_string();
    assert!(text.to_lowercase().contains("discord"), "{text}");
    assert!(!text.contains("fake-bot-token"), "{text}");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn discord_failure_stops_the_other_services_and_names_discord() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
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
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn shutdown_stops_the_discord_service() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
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

async fn get_path(addr: std::net::SocketAddr, path: &str) -> String {
    let mut stream = TcpStream::connect(addr).await.unwrap();
    let req = format!("GET {path} HTTP/1.1\r\nHost: t\r\nConnection: close\r\n\r\n");
    stream.write_all(req.as_bytes()).await.unwrap();
    let mut out = String::new();
    stream.read_to_string(&mut out).await.unwrap();
    out
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn readyz_and_metrics_expose_the_full_inventory() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let ready = get_path(running.http_addr(), "/readyz").await;
    assert!(ready.starts_with("HTTP/1.1 200"), "{ready}");
    let metrics = get_path(running.http_addr(), "/metrics").await;
    assert!(metrics.starts_with("HTTP/1.1 200"), "{metrics}");
    for name in [
        "jobs_queued_total",
        "jobs_completed_total",
        "jobs_failed_total",
        "job_duration_seconds_bucket",
        "job_queue_depth",
        "workers_active",
        "esi_requests_total",
        "esi_rate_limited_total",
        "market_data_age_seconds",
        "cache_hits_total",
        "alerts_triggered_total",
        "notifications_sent_total",
        "notifications_failed_total",
        "outbox_pending",
        "db_acquire_duration_seconds_bucket",
        "db_pool_connections",
        "monitoring_sample_age_seconds",
        "monitoring_status",
        "monitoring_open_incidents",
    ] {
        assert!(metrics.contains(name), "missing {name}\n{metrics}");
    }
    for forbidden in [
        "redis://",
        "http://",
        "https://",
        "fake-secret",
        "fake-bot-token",
    ] {
        assert!(
            !metrics.contains(forbidden),
            "{forbidden} leaked\n{metrics}"
        );
    }
    // Repeated scrapes keep working.
    let again = get_path(running.http_addr(), "/metrics").await;
    assert!(again.starts_with("HTTP/1.1 200"));
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn callback_path_colliding_with_an_operational_route_fails_start() {
    let dir = TestDb::empty().await;
    let cfg = config_with_redirect(&redis_url(), &url(&dir), "http://localhost:10000/metrics");
    let err = runtime::start_with(&cfg, CancellationToken::new(), idle().0)
        .await
        .err()
        .expect("must fail");
    assert!(err.to_string().contains("/metrics"), "{err}");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn the_web_api_exists_only_when_web_is_enabled_and_never_disturbs_the_operational_routes() {
    let site = TempDir::new().unwrap();
    std::fs::write(
        site.path().join("index.html"),
        "<title>EVE Companion</title>",
    )
    .unwrap();
    for web in [false, true] {
        let dir = TestDb::empty().await;
        let cfg = config_full(
            &redis_url(),
            &url(&dir),
            "http://localhost:10000/auth/callback",
            web.then(|| site.path().to_str().unwrap()),
        );
        let shutdown = CancellationToken::new();
        let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
            .await
            .unwrap();
        let addr = running.http_addr();
        let me = get_path(addr, "/api/v1/me").await;
        let expected = if web { "HTTP/1.1 401" } else { "HTTP/1.1 404" };
        assert!(me.starts_with(expected), "web={web}: {me}");
        for path in ["/healthz", "/readyz", "/metrics"] {
            let response = get_path(addr, path).await;
            assert!(
                response.starts_with("HTTP/1.1 200"),
                "web={web} {path}: {response}"
            );
        }
        // The EVE callback answers either way: an unknown state is refused, not missing.
        let callback = get_path(addr, "/auth/callback?code=c&state=unknown").await;
        assert!(
            callback.starts_with("HTTP/1.1 400"),
            "web={web}: {callback}"
        );
        // The shell exists only with web: any path under /app/ reloads into it, while an unknown
        // API path stays a JSON 404 and never turns into the shell.
        for path in ["/app/", "/app/anything/deep"] {
            let page = get_path(addr, path).await;
            if web {
                assert!(page.starts_with("HTTP/1.1 200"), "{path}: {page}");
                assert!(page.contains("<title>EVE Companion</title>"), "{page}");
            } else {
                assert!(page.starts_with("HTTP/1.1 404"), "{path}: {page}");
            }
        }
        if web {
            let unknown = get_path(addr, "/api/v1/nope").await;
            assert!(unknown.starts_with("HTTP/1.1 404"), "{unknown}");
            assert!(!unknown.contains("EVE Companion"), "{unknown}");
            let login = get_path(addr, "/api/v1/session/login").await;
            assert!(login.starts_with("HTTP/1.1 303"), "{login}");
            let lowered = login.to_lowercase();
            assert!(
                lowered.contains("location: https://login.eveonline.com/"),
                "{login}"
            );
            assert!(lowered.contains("set-cookie: eve_login="), "{login}");
        }
        shutdown.cancel();
        tokio::time::timeout(Duration::from_secs(10), running.wait())
            .await
            .unwrap()
            .unwrap();
    }
}

async fn get_with_header(addr: std::net::SocketAddr, path: &str, header: Option<&str>) -> String {
    let mut stream = TcpStream::connect(addr).await.unwrap();
    let extra = header.map(|h| format!("{h}\r\n")).unwrap_or_default();
    let req = format!("GET {path} HTTP/1.1\r\nHost: t\r\n{extra}Connection: close\r\n\r\n");
    stream.write_all(req.as_bytes()).await.unwrap();
    let mut out = String::new();
    stream.read_to_string(&mut out).await.unwrap();
    out
}

/// Starts the real server with web on, two sign-in starts allowed per address and a minute, and
/// the given trusted proxies.
async fn start_limited(proxies: &[&str]) -> (runtime::Running, CancellationToken, TempDir, TestDb) {
    let site = TempDir::new().unwrap();
    std::fs::write(site.path().join("index.html"), "<title>x</title>").unwrap();
    let dir = TestDb::empty().await;
    let mut cfg = config_full(
        &redis_url(),
        &url(&dir),
        "http://localhost:10000/auth/callback",
        Some(site.path().to_str().unwrap()),
    );
    cfg.web.sign_in_per_address_per_minute = 2;
    cfg.web.trusted_proxies = proxies.iter().map(|p| p.parse().unwrap()).collect();
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    wait_out_the_minute_boundary().await;
    (running, shutdown, site, dir)
}

/// The sign-in budget counts in wall-clock minutes. A burst that straddles a minute boundary sees
/// two fresh windows and is not refused, so a test of the limit starts only when the whole burst
/// fits before the next boundary. Costs at most ten seconds, and only in the last seconds of a
/// minute.
async fn wait_out_the_minute_boundary() {
    let into_minute_ms = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_millis()
        % 60_000;
    if into_minute_ms > 50_000 {
        let wait = u64::try_from(60_000 - into_minute_ms).unwrap() + 200;
        tokio::time::sleep(Duration::from_millis(wait)).await;
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn sign_in_starts_are_limited_per_connection_address_and_a_forged_header_changes_nothing() {
    let (running, shutdown, _site, _dir) = start_limited(&[]).await;
    let addr = running.http_addr();
    for forged in [None, Some("X-Forwarded-For: 198.51.100.1")] {
        let login = get_with_header(addr, "/api/v1/session/login", forged).await;
        assert!(login.starts_with("HTTP/1.1 303"), "{login}");
    }
    for forged in [None, Some("X-Forwarded-For: 198.51.100.2")] {
        let login = get_with_header(addr, "/api/v1/session/login", forged).await;
        assert!(login.starts_with("HTTP/1.1 429"), "{login}");
    }
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn behind_a_configured_proxy_clients_have_separate_sign_in_budgets() {
    let (running, shutdown, _site, _dir) = start_limited(&["127.0.0.1"]).await;
    let addr = running.http_addr();
    for client in ["198.51.100.1", "198.51.100.1", "198.51.100.2"] {
        let header = format!("X-Forwarded-For: {client}");
        let login = get_with_header(addr, "/api/v1/session/login", Some(&header)).await;
        assert!(login.starts_with("HTTP/1.1 303"), "{client}: {login}");
    }
    // Client 1 used its two starts; client 2 still has one, and a client that adds an address of
    // its own in front gains nothing.
    let header = "X-Forwarded-For: 9.9.9.9, 198.51.100.1";
    let login = get_with_header(addr, "/api/v1/session/login", Some(header)).await;
    assert!(login.starts_with("HTTP/1.1 429"), "{login}");
    let header = "X-Forwarded-For: 198.51.100.2";
    let login = get_with_header(addr, "/api/v1/session/login", Some(header)).await;
    assert!(login.starts_with("HTTP/1.1 303"), "{login}");
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
}

/// Starts the app with web on and returns the response of `/api/v1/grants`, of a grant callback
/// state and the metrics text.
async fn grants_probe(grants: bool) -> (String, String, String) {
    let site = TempDir::new().unwrap();
    std::fs::write(site.path().join("index.html"), "<title>x</title>").unwrap();
    let dir = TestDb::empty().await;
    let cfg = config_grants(
        &redis_url(),
        &url(&dir),
        "http://localhost:10000/auth/callback",
        Some(site.path().to_str().unwrap()),
        grants,
    );
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let addr = running.http_addr();
    let api = get_path(addr, "/api/v1/grants").await;
    let callback = get_path(addr, "/auth/callback?code=c&state=g1.unknown").await;
    let metrics = get_path(addr, "/metrics").await;
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
    (api, callback, metrics)
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn grants_off_registers_no_routes_metrics_or_callback_routing() {
    let (api, callback, metrics) = grants_probe(false).await;
    assert!(api.starts_with("HTTP/1.1 404"), "{api}");
    // Without grants a `g1.` state is an unknown state like any other.
    assert!(callback.starts_with("HTTP/1.1 400"), "{callback}");
    assert!(!metrics.contains("grants_"), "{metrics}");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn grants_on_serves_the_api_behind_a_session_and_exposes_metrics() {
    let (api, callback, metrics) = grants_probe(true).await;
    assert!(api.starts_with("HTTP/1.1 401"), "{api}");
    assert!(callback.starts_with("HTTP/1.1 400"), "{callback}");
    assert!(metrics.contains("grants_total"), "{metrics}");
    assert!(
        metrics.contains("grants_key_rows{state=\"old\"} 0"),
        "{metrics}"
    );
}

/// Starts the app with web on and returns the status line of `/api/v1/stock` and the metrics.
async fn stock_probe(grants: bool, inventory: bool) -> String {
    let site = TempDir::new().unwrap();
    std::fs::write(site.path().join("index.html"), "<title>x</title>").unwrap();
    let dir = TestDb::empty().await;
    let cfg = config_inventory(
        &redis_url(),
        &url(&dir),
        site.path().to_str().unwrap(),
        grants,
        inventory,
    );
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let stock = get_path(running.http_addr(), "/api/v1/stock").await;
    shutdown.cancel();
    tokio::time::timeout(Duration::from_secs(10), running.wait())
        .await
        .unwrap()
        .unwrap();
    stock
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn inventory_off_registers_no_stock_routes() {
    let stock = stock_probe(false, false).await;
    assert!(stock.starts_with("HTTP/1.1 404"), "{stock}");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn inventory_on_serves_stock_behind_a_session_with_or_without_grants() {
    for grants in [false, true] {
        let stock = stock_probe(grants, true).await;
        assert!(
            stock.starts_with("HTTP/1.1 401"),
            "grants={grants}: {stock}"
        );
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn web_enabled_without_a_built_shell_stops_start_up_with_a_clear_error() {
    let dir = TestDb::empty().await;
    let empty = TempDir::new().unwrap();
    let cfg = config_full(
        &redis_url(),
        &url(&dir),
        "http://localhost:10000/auth/callback",
        Some(empty.path().to_str().unwrap()),
    );
    let error = runtime::start_with(&cfg, CancellationToken::new(), idle().0)
        .await
        .err()
        .expect("start-up must fail")
        .to_string();
    assert!(error.contains("index.html"), "{error}");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn discord_is_offered_the_dashboard_link_only_when_web_is_enabled() {
    let site = TempDir::new().unwrap();
    std::fs::write(site.path().join("index.html"), "<title>x</title>").unwrap();
    for web in [false, true] {
        let dir = TestDb::empty().await;
        let cfg = config_full(
            &redis_url(),
            &url(&dir),
            "http://localhost:10000/auth/callback",
            web.then(|| site.path().to_str().unwrap()),
        );
        let seen = Arc::new(Mutex::new(None));
        let gateway = Arc::new(FakeGateway {
            mode: Mode::Idle,
            stopped: Arc::new(AtomicBool::new(false)),
            accounts: Mutex::new(None),
            dashboard: seen.clone(),
        });
        let shutdown = CancellationToken::new();
        let running = runtime::start_with(&cfg, shutdown.clone(), gateway)
            .await
            .unwrap();
        let expected = web.then(|| "http://localhost:10000/app/".to_owned());
        assert_eq!(*seen.lock().unwrap(), Some(expected), "web={web}");
        shutdown.cancel();
        tokio::time::timeout(Duration::from_secs(10), running.wait())
            .await
            .unwrap()
            .unwrap();
    }
}

/// A TCP forwarder in front of Redis that can be cut and restored, to simulate an outage.
struct RedisProxy {
    addr: std::net::SocketAddr,
    cut: Arc<AtomicBool>,
}

impl RedisProxy {
    async fn start(target: String) -> Self {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let cut = Arc::new(AtomicBool::new(false));
        let flag = cut.clone();
        tokio::spawn(async move {
            loop {
                let Ok((mut client, _)) = listener.accept().await else {
                    return;
                };
                if flag.load(Ordering::SeqCst) {
                    drop(client); // refuse while cut
                    continue;
                }
                let target = target.clone();
                let flag = flag.clone();
                tokio::spawn(async move {
                    let Ok(mut upstream) = TcpStream::connect(&target).await else {
                        return;
                    };
                    tokio::select! {
                        _ = tokio::io::copy_bidirectional(&mut client, &mut upstream) => {}
                        () = async { while !flag.load(Ordering::SeqCst) {
                            tokio::time::sleep(Duration::from_millis(10)).await;
                        } } => {}
                    }
                });
            }
        });
        Self { addr, cut }
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn redis_outage_makes_readyz_fail_but_metrics_and_healthz_stay_responsive() {
    let target = redis_url().trim_start_matches("redis://").to_owned();
    let proxy = RedisProxy::start(target).await;
    let dir = TestDb::empty().await;
    let cfg = config(&format!("redis://{}", proxy.addr), &url(&dir));
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let addr = running.http_addr();
    assert!(get_path(addr, "/readyz").await.starts_with("HTTP/1.1 200"));

    proxy.cut.store(true, Ordering::SeqCst);
    let started = std::time::Instant::now();
    // The proxy drops open connections on its next poll; readiness must turn 503 promptly.
    let mut down = get_path(addr, "/readyz").await;
    for _ in 0..40 {
        if down.starts_with("HTTP/1.1 503") {
            break;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
        down = get_path(addr, "/readyz").await;
    }
    assert!(down.starts_with("HTTP/1.1 503"), "{down}");
    assert!(down.contains("redis") && !down.contains("sqlite"), "{down}");
    assert!(!down.contains("127.0.0.1"), "address leaked: {down}");
    let metrics = get_path(addr, "/metrics").await;
    assert!(metrics.starts_with("HTTP/1.1 200"), "{metrics}");
    assert!(metrics.contains("outbox_pending"));
    assert!(get_path(addr, "/healthz").await.starts_with("HTTP/1.1 200"));
    assert!(
        started.elapsed() < Duration::from_secs(8),
        "scrapes took {:?}",
        started.elapsed()
    );

    proxy.cut.store(false, Ordering::SeqCst);
    let mut recovered = false;
    for _ in 0..50 {
        if get_path(addr, "/readyz").await.starts_with("HTTP/1.1 200") {
            recovered = true;
            break;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    assert!(recovered, "readyz did not recover without a restart");
    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), running.wait()).await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn start_schedules_retention_every_ten_minutes() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let db = platform_storage::Database::connect(&runtime::storage_config(&cfg))
        .await
        .unwrap();
    let mut conn = db.pool().acquire().await.unwrap();
    let retention = platform_storage::schedule::get_enabled(&mut conn, "retention")
        .await
        .unwrap()
        .expect("retention schedule");
    assert_eq!(retention.job_type, "RunRetention");
    assert_eq!(retention.interval, Some(Duration::from_secs(600)));
    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), running.wait()).await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn start_schedules_the_monitoring_sample_every_minute() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let db = platform_storage::Database::connect(&runtime::storage_config(&cfg))
        .await
        .unwrap();
    let mut conn = db.pool().acquire().await.unwrap();
    let sample = platform_storage::schedule::get_enabled(&mut conn, "monitoring-sample")
        .await
        .unwrap()
        .expect("monitoring schedule");
    assert_eq!(sample.job_type, "SampleMonitoring");
    assert_eq!(sample.interval, Some(Duration::from_secs(60)));
    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), running.wait()).await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn the_scheduled_sampler_records_a_sample() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    let db = platform_storage::Database::connect(&runtime::storage_config(&cfg))
        .await
        .unwrap();
    let mut sampled = None;
    for _ in 0..100 {
        sampled = platform_storage::monitoring::current(&db).await.unwrap();
        if sampled.is_some() {
            break;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    let sampled = sampled.expect("the scheduler ran the sampler");
    // A new system with no demand is idle or unknown (the gateway has not reported), never an error.
    assert_ne!(sampled.assessment.status, kernel::Status::Failing);
    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), running.wait()).await;
}

/// Injected for tests only: `x-test-role: admin` is an administrator, any other value is denied.
struct TestAdmin;

impl companion::monitoring_api::AdminAuthorizer for TestAdmin {
    fn authorize<'a>(
        &'a self,
        headers: &'a axum::http::HeaderMap,
    ) -> BoxFuture<'a, companion::monitoring_api::Decision> {
        use companion::monitoring_api::Decision;
        let decision = match headers.get("x-test-role").and_then(|v| v.to_str().ok()) {
            Some("admin") => Decision::Allowed,
            Some(_) => Decision::Denied,
            None => Decision::Unauthenticated,
        };
        Box::pin(async move { decision })
    }
}

async fn get_as(addr: std::net::SocketAddr, path: &str, role: Option<&str>) -> String {
    let mut stream = TcpStream::connect(addr).await.unwrap();
    let header = role.map_or(String::new(), |r| format!("x-test-role: {r}\r\n"));
    let request = format!("GET {path} HTTP/1.1\r\nHost: t\r\n{header}Connection: close\r\n\r\n");
    stream.write_all(request.as_bytes()).await.unwrap();
    let mut out = String::new();
    stream.read_to_string(&mut out).await.unwrap();
    out
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn the_monitoring_api_is_absent_without_an_administrator_authorizer() {
    let dir = TestDb::empty().await;
    let cfg = config(&redis_url(), &url(&dir));
    let shutdown = CancellationToken::new();
    let running = runtime::start_with(&cfg, shutdown.clone(), idle().0)
        .await
        .unwrap();
    for path in [
        "/api/v1/monitoring/overview",
        "/api/v1/monitoring/history",
        "/api/v1/monitoring/incidents",
    ] {
        // Not even a header that looks like an administrator opens anything.
        let response = get_as(running.http_addr(), path, Some("admin")).await;
        assert!(response.starts_with("HTTP/1.1 404"), "{path}: {response}");
    }
    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), running.wait()).await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn the_monitoring_api_is_mounted_only_behind_an_injected_authorizer_and_beside_the_web_api() {
    let site = TempDir::new().unwrap();
    std::fs::write(
        site.path().join("index.html"),
        "<title>EVE Companion</title>",
    )
    .unwrap();
    for web in [false, true] {
        let dir = TestDb::empty().await;
        let cfg = config_full(
            &redis_url(),
            &url(&dir),
            "http://localhost:10000/auth/callback",
            web.then(|| site.path().to_str().unwrap()),
        );
        let shutdown = CancellationToken::new();
        let running =
            runtime::start_with_admin(&cfg, shutdown.clone(), idle().0, Some(Arc::new(TestAdmin)))
                .await
                .unwrap();
        let addr = running.http_addr();
        let path = "/api/v1/monitoring/overview";
        assert!(
            get_as(addr, path, None).await.starts_with("HTTP/1.1 401"),
            "web={web}"
        );
        assert!(get_as(addr, path, Some("member"))
            .await
            .starts_with("HTTP/1.1 403"));
        let ok = get_as(addr, path, Some("admin")).await;
        assert!(ok.starts_with("HTTP/1.1 200"), "web={web}: {ok}");
        assert!(
            ok.to_lowercase().contains("cache-control: no-store"),
            "{ok}"
        );
        // The other routes keep their behavior.
        let me = get_path(addr, "/api/v1/me").await;
        assert!(
            me.starts_with(if web { "HTTP/1.1 401" } else { "HTTP/1.1 404" }),
            "web={web}: {me}"
        );
        for ops in ["/healthz", "/readyz", "/metrics"] {
            assert!(
                get_path(addr, ops).await.starts_with("HTTP/1.1 200"),
                "{ops}"
            );
        }
        shutdown.cancel();
        let _ = tokio::time::timeout(Duration::from_secs(10), running.wait()).await;
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn the_eve_callback_cannot_sit_on_the_monitoring_prefix() {
    for redirect in [
        "http://localhost:10000/api/v1/monitoring",
        "http://localhost:10000/api/v1/monitoring/overview",
    ] {
        for admin in [false, true] {
            let dir = TestDb::empty().await;
            let cfg = config_with_redirect(&redis_url(), &url(&dir), redirect);
            let admin: Option<Arc<dyn companion::monitoring_api::AdminAuthorizer>> =
                admin.then(|| Arc::new(TestAdmin) as _);
            let result =
                runtime::start_with_admin(&cfg, CancellationToken::new(), idle().0, admin).await;
            let err = result.err().expect("start must fail").to_string();
            assert!(err.contains("collides"), "{redirect}: {err}");
        }
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL and REDIS_URL"]
async fn production_refuses_an_injected_administrator_authorizer() {
    let p = "EVE_COMPANION__";
    let dir = TestDb::empty().await;
    let pairs = [
        ("APP__ENVIRONMENT", "production".to_owned()),
        ("APP__BIND_ADDR", "127.0.0.1:0".to_owned()),
        (
            "APP__PUBLIC_BASE_URL",
            "https://companion.example".to_owned(),
        ),
        ("DISCORD__APPLICATION_ID", "123456789012345678".to_owned()),
        ("DISCORD__BOT_TOKEN", "fake-bot-token".to_owned()),
        ("EVE__CLIENT_ID", "fake".to_owned()),
        ("EVE__CLIENT_SECRET", "fake-secret".to_owned()),
        (
            "EVE__USER_AGENT",
            "eve-companion/0.1 (ops@companion.example)".to_owned(),
        ),
        (
            "EVE__REDIRECT_URI",
            "https://companion.example/auth/callback".to_owned(),
        ),
        ("SECURITY__ENCRYPTION_KEY", STANDARD.encode([7u8; 32])),
        ("REDIS__URL", redis_url()),
        (
            "REDIS__KEY_NAMESPACE",
            format!("test-{}", uuid::Uuid::new_v4()),
        ),
        ("DATABASE__URL", url(&dir)),
    ]
    .into_iter()
    .map(|(k, v)| (format!("{p}{k}"), v));
    let cfg = AppConfig::from_pairs(pairs).unwrap();
    let result = runtime::start_with_admin(
        &cfg,
        CancellationToken::new(),
        idle().0,
        Some(Arc::new(TestAdmin)),
    )
    .await;
    let err = result.err().expect("start must fail").to_string();
    assert!(err.contains("production"), "{err}");
}
