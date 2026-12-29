//! Parity harness server for G06.1. It is NOT a test of the Rust reference: it starts the Rust
//! reference application (the code at the pinned reference tag, built by `scripts/parity-rust.sh`
//! together with `clock-seam.patch`) with a manual clock and a recording Discord, then serves a
//! small control interface on `PARITY_CONTROL_ADDR` for the Go comparison runner:
//!
//! - `POST /clock?ms=N` sets the manual clock to N Unix milliseconds,
//! - `GET /dms` lists the private messages the application tried to send, in order,
//! - `POST /stop` stops the application.
//!
//! The application itself is configured through the same `EVE_COMPANION__*` environment variables
//! as production. Nothing here reaches Discord or EVE: the gateway is a recorder and the ESI and
//! SSO base URLs point at stand-ins the runner controls.
#![allow(clippy::unwrap_used, clippy::expect_used)]

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use axum::extract::{Query, State};
use axum::routing::{get, post};
use axum::{Json, Router};
use companion::config::AppConfig;
use companion::discord::{CommandServices, DiscordGateway, DiscordRunner};
use companion::error::RunError;
use futures_util::future::BoxFuture;
use kernel::{DeliveryFailure, DirectMessage, DiscordUserId, ManualClock, NotificationSink, UnixMillis};
use serde_json::{json, Value};
use tokio_util::sync::CancellationToken;

#[derive(Default)]
struct Recorder(Mutex<Vec<Value>>);

impl NotificationSink for Recorder {
    fn send_direct(
        &self,
        user: DiscordUserId,
        message: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        let entry = json!({
            "user": user.get().to_string(),
            "title": message.title,
            "body": message.body,
            "actions": message.actions.iter().map(|a| json!({"id": a.id, "label": a.label})).collect::<Vec<_>>(),
        });
        self.0.lock().unwrap().push(entry);
        Box::pin(async { Ok(()) })
    }
}

struct Gateway(Arc<Recorder>);

struct Idle;

impl DiscordRunner for Idle {
    fn run(
        self: Box<Self>,
        shutdown: CancellationToken,
    ) -> BoxFuture<'static, Result<(), RunError>> {
        Box::pin(async move {
            shutdown.cancelled().await;
            Ok(())
        })
    }
}

impl DiscordGateway for Gateway {
    fn sink(&self) -> Arc<dyn NotificationSink> {
        self.0.clone()
    }

    fn connect(
        &self,
        _services: CommandServices,
    ) -> BoxFuture<'_, Result<Box<dyn DiscordRunner>, RunError>> {
        Box::pin(async { Ok(Box::new(Idle) as Box<dyn DiscordRunner>) })
    }
}

#[derive(Clone)]
struct Control {
    clock: Arc<ManualClock>,
    dms: Arc<Recorder>,
    stop: CancellationToken,
}

#[tokio::test(flavor = "multi_thread")]
#[ignore = "started by the Go parity runner (scripts/parity-rust.sh), not a test"]
async fn serve_the_reference_for_the_parity_runner() {
    let _ = tracing_subscriber::fmt()
        .with_max_level(tracing::Level::INFO)
        .with_writer(std::io::stderr)
        .try_init();
    let control_addr = std::env::var("PARITY_CONTROL_ADDR").expect("PARITY_CONTROL_ADDR");
    let start: i64 = std::env::var("PARITY_CLOCK_MS")
        .expect("PARITY_CLOCK_MS")
        .parse()
        .unwrap();
    let clock = Arc::new(ManualClock::new(UnixMillis(start)));
    assert!(
        companion::runtime::CLOCK_OVERRIDE
            .set(clock.clone())
            .is_ok(),
        "the clock seam is set once"
    );
    let config = AppConfig::from_pairs(std::env::vars()).expect("configuration");
    let stop = CancellationToken::new();
    let dms = Arc::new(Recorder::default());
    let running =
        companion::runtime::start_with(&config, stop.clone(), Arc::new(Gateway(dms.clone())))
            .await
            .expect("start");

    let control = Control {
        clock,
        dms,
        stop: stop.clone(),
    };
    let router = Router::new()
        .route(
            "/clock",
            post(
                |State(c): State<Control>, Query(q): Query<HashMap<String, String>>| async move {
                    c.clock.set(UnixMillis(q["ms"].parse().unwrap()));
                    "ok"
                },
            ),
        )
        .route(
            "/dms",
            get(|State(c): State<Control>| async move {
                Json(Value::Array(c.dms.0.lock().unwrap().clone()))
            }),
        )
        .route(
            "/stop",
            post(|State(c): State<Control>| async move {
                c.stop.cancel();
                "stopping"
            }),
        )
        .with_state(control);
    let listener = tokio::net::TcpListener::bind(control_addr).await.unwrap();
    let stop_for_control = stop.clone();
    tokio::spawn(async move {
        axum::serve(listener, router)
            .with_graceful_shutdown(async move { stop_for_control.cancelled().await })
            .await
            .unwrap();
    });
    running.wait().await.expect("the reference stopped with an error");
}
