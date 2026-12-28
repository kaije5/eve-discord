//! Runs the frozen HTTP examples of `contracts/cases/http/*.json` through the real router with
//! the real accounts service (the Go migration's behavioral reference). The expected bodies are
//! written by hand from `docs/integrations/web-api.md`; any change to a status, a header, a
//! cookie attribute or a body field fails here. The Go suite validates the same files against
//! `contracts/http/v1.openapi.yaml` and checks its own encoder against them.

use std::sync::Arc;
use std::sync::Mutex;

use futures_util::future::BoxFuture;
use kernel::{
    AttentionItem, Band, EveCharacterId, FloorLine, LocationClass, ManualLine, SnapshotInfo,
    SourceReport, SourceState, StockConsole, StockError, StockLine, StockOverview, StockSource,
    TodayConsole, TodayError, TodayView, TypeId, UnixMillis, WorkspaceId,
};
use serde_json::Value;

use super::*;

fn read(rel: &str) -> Value {
    let path = format!(
        "{}/../../contracts/cases/http/{rel}",
        env!("CARGO_MANIFEST_DIR")
    );
    serde_json::from_str(&std::fs::read_to_string(&path).unwrap_or_else(|e| panic!("{path}: {e}")))
        .unwrap()
}

fn text<'a>(v: &'a Value, key: &str) -> &'a str {
    v[key].as_str().unwrap_or_else(|| panic!("{key} in {v}"))
}

fn leak(s: &str) -> &'static str {
    Box::leak(s.to_owned().into_boxed_str())
}

fn ms(v: &Value) -> Option<UnixMillis> {
    v.as_str().map(|s| UnixMillis(s.parse().unwrap()))
}

fn item(v: &Value) -> AttentionItem {
    AttentionItem {
        key: text(v, "key").to_owned(),
        source: leak(text(v, "source")),
        band: match text(v, "band") {
            "needs_now" => Band::NeedsNow,
            "blocked" => Band::Blocked,
            _ => Band::WorthALook,
        },
        rank: v["rank"].as_u64().unwrap().try_into().unwrap(),
        due: ms(&v["due_unix_ms"]),
        title: text(v, "title").to_owned(),
        detail: v["detail"].as_str().map(str::to_owned),
        link: text(v, "link").to_owned(),
        observed_at: ms(&v["observed_at_unix_ms"]),
        evidence: text(v, "evidence").to_owned(),
    }
}

fn today_view(v: &Value) -> TodayView {
    TodayView {
        items: v["items"].as_array().unwrap().iter().map(item).collect(),
        snoozed: v["snoozed"].as_array().unwrap().iter().map(item).collect(),
        sources: v["sources"]
            .as_array()
            .unwrap()
            .iter()
            .map(|s| SourceReport {
                module: leak(text(s, "module")),
                state: if text(s, "state") == "ok" {
                    SourceState::Ok
                } else {
                    SourceState::Unavailable
                },
            })
            .collect(),
    }
}

fn stock_overview(v: &Value) -> StockOverview {
    let line = |l: &Value| StockLine {
        source: match text(l, "source") {
            "manual" => StockSource::Manual,
            c => StockSource::Character(EveCharacterId::new(
                c.strip_prefix("character:").unwrap().parse().unwrap(),
            )),
        },
        location_id: text(l, "location_id").parse().unwrap(),
        location_class: match text(l, "location_class") {
            "station" => LocationClass::Station,
            "solar_system" => LocationClass::SolarSystem,
            "other" => LocationClass::Other,
            _ => LocationClass::Missing,
        },
        location_label: l["location_label"].as_str().map(str::to_owned),
        has_alias: l["has_alias"].as_bool().unwrap(),
        type_id: TypeId::new(l["type_id"].as_u64().unwrap().try_into().unwrap()),
        type_name: l["type_name"].as_str().map(str::to_owned),
        eligible: l["eligible"].as_u64().unwrap(),
        assembled: l["assembled"].as_u64().unwrap(),
        fitted: l["fitted"].as_u64().unwrap(),
        hold: l["hold"].as_u64().unwrap(),
        non_transferable: l["non_transferable"].as_u64().unwrap(),
        unresolved: l["unresolved"].as_u64().unwrap(),
        reserved: l["reserved"].as_u64().unwrap(),
        available: l["available"].as_u64().unwrap(),
        deficit: l["deficit"].as_u64().unwrap(),
        floor: l["floor"].as_u64().unwrap(),
        eligible_change: l["eligible_change"].as_i64(),
        eligible_volume_micro_m3: l["eligible_volume_micro_m3"]
            .as_str()
            .and_then(|v| v.parse().ok()),
    };
    StockOverview {
        lines: v["lines"].as_array().unwrap().iter().map(line).collect(),
        snapshots: v["snapshots"]
            .as_array()
            .unwrap()
            .iter()
            .map(|s| SnapshotInfo {
                character_id: EveCharacterId::new(text(s, "character_id").parse().unwrap()),
                committed_at: ms(&s["committed_at_unix_ms"]).unwrap(),
                observed_at: ms(&s["observed_at_unix_ms"]),
                skipped_invalid: s["skipped_invalid"].as_u64().unwrap().try_into().unwrap(),
            })
            .collect(),
        manual: v["manual"]
            .as_array()
            .unwrap()
            .iter()
            .map(|m| ManualLine {
                stock_id: text(m, "id").to_owned(),
                location_id: text(m, "location_id").parse().unwrap(),
                location_label: m["location_label"].as_str().map(str::to_owned),
                type_id: TypeId::new(m["type_id"].as_u64().unwrap().try_into().unwrap()),
                type_name: m["type_name"].as_str().map(str::to_owned),
                quantity: m["quantity"].as_u64().unwrap(),
                author: text(m, "author").to_owned(),
                updated_at: ms(&m["updated_at_unix_ms"]).unwrap(),
                version: m["version"].as_u64().unwrap(),
            })
            .collect(),
        floors: v["floors"]
            .as_array()
            .unwrap()
            .iter()
            .map(|f| FloorLine {
                type_id: TypeId::new(f["type_id"].as_u64().unwrap().try_into().unwrap()),
                type_name: f["type_name"].as_str().map(str::to_owned),
                quantity: f["quantity"].as_u64().unwrap(),
            })
            .collect(),
        reservations_enabled: v["reservations_enabled"].as_bool().unwrap(),
    }
}

/// A console whose answers each example sets.
#[derive(Default)]
struct Console {
    today: Mutex<Option<Result<TodayView, TodayError>>>,
    action: Mutex<Option<TodayError>>,
    stock: Mutex<Option<StockOverview>>,
    calls: Mutex<Vec<String>>,
}

impl TodayConsole for Console {
    fn overview<'a>(&'a self, _w: &'a WorkspaceId) -> BoxFuture<'a, Result<TodayView, TodayError>> {
        Box::pin(async move {
            self.today
                .lock()
                .unwrap()
                .clone()
                .expect("no today view set")
        })
    }
    fn snooze<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        key: &'a str,
    ) -> BoxFuture<'a, Result<(), TodayError>> {
        Box::pin(async move {
            self.calls.lock().unwrap().push(format!("snooze {key}"));
            self.action.lock().unwrap().map_or(Ok(()), Err)
        })
    }
    fn unsnooze<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        key: &'a str,
    ) -> BoxFuture<'a, Result<(), TodayError>> {
        Box::pin(async move {
            self.calls.lock().unwrap().push(format!("unsnooze {key}"));
            self.action.lock().unwrap().map_or(Ok(()), Err)
        })
    }
}

impl StockConsole for Console {
    fn overview<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<StockOverview, StockError>> {
        Box::pin(async move {
            self.stock
                .lock()
                .unwrap()
                .clone()
                .ok_or(StockError::Unavailable)
        })
    }
    fn add_manual<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _l: u64,
        _t: TypeId,
        _q: u64,
    ) -> BoxFuture<'a, Result<kernel::ManualLine, StockError>> {
        Box::pin(async { Err(StockError::Unavailable) })
    }
    fn update_manual<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _q: u64,
        _v: u64,
    ) -> BoxFuture<'a, Result<kernel::ManualLine, StockError>> {
        Box::pin(async { Err(StockError::Unavailable) })
    }
    fn delete_manual<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _id: &'a str,
        _v: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        Box::pin(async { Err(StockError::Unavailable) })
    }
    fn set_alias<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _l: u64,
        _a: &'a str,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        Box::pin(async { Err(StockError::Unavailable) })
    }
    fn clear_alias<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _l: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        Box::pin(async { Err(StockError::Unavailable) })
    }
    fn set_floor<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        _t: TypeId,
        _q: u64,
    ) -> BoxFuture<'a, Result<(), StockError>> {
        Box::pin(async { Err(StockError::Unavailable) })
    }
}

fn normalize_location(l: &str) -> String {
    l.split('&')
        .map(|part| match part.rsplit_once("state=") {
            Some((head, _)) => format!("{head}state=<state>"),
            None => part.to_owned(),
        })
        .collect::<Vec<_>>()
        .join("&")
}

fn normalize_cookie(c: &str) -> String {
    let (pair, rest) = c.split_once(';').map_or((c, ""), |(p, r)| (p, r));
    let (name, value) = pair.split_once('=').unwrap();
    let value = if value.is_empty() { "" } else { "<token>" };
    format!("{name}={value};{rest}")
}

fn normalize_body(v: &mut Value, workspace: &str, csrf: &str) {
    match v {
        Value::String(s) if s == workspace => *s = "<workspace_id>".into(),
        Value::String(s) if !csrf.is_empty() && s == csrf => *s = "<csrf_token>".into(),
        Value::Array(a) => a
            .iter_mut()
            .for_each(|x| normalize_body(x, workspace, csrf)),
        Value::Object(o) => {
            for (k, x) in o.iter_mut() {
                if k == "created_at_unix_ms" {
                    let ok = x
                        .as_str()
                        .is_some_and(|t| !t.is_empty() && t.bytes().all(|b| b.is_ascii_digit()));
                    assert!(ok, "created_at_unix_ms must be decimal text, got {x}");
                    *x = "<unix_ms>".into();
                } else {
                    normalize_body(x, workspace, csrf);
                }
            }
        }
        _ => {}
    }
}

async fn app() -> (Router, Harness, Arc<Console>) {
    let console = Arc::new(Console::default());
    let c = console.clone();
    let h = harness_configured(100, move |svc| svc.with_today(c.clone()).with_stock(c)).await;
    (
        callback_router(h.svc.clone(), CALLBACK, Some(settings())),
        h,
        console,
    )
}

struct Session {
    cookie: String,
    csrf: String,
    workspace: String,
}

async fn signed_in(app: &Router, h: &Harness) -> Session {
    let cookie = sign_in(app, h, claim(5, "Test Pilot", "A")).await;
    let me = get(app, "/api/v1/me", Some(&cookie)).await.json();
    Session {
        csrf: text(&me, "csrf_token").to_owned(),
        workspace: text(&me["workspace"], "id").to_owned(),
        cookie,
    }
}

/// Plays one example against the router and compares status, selected headers, cookies, body.
async fn play(app: &Router, h: &Harness, console: &Console, ex: &Value) {
    let name = text(ex, "name");
    *console.today.lock().unwrap() = ex["console"]["today"].as_object().map(|t| {
        t.get("error").and_then(Value::as_str).map_or_else(
            || Ok(today_view(&Value::Object(t.clone()))),
            |e| Err(error_of(e)),
        )
    });
    *console.action.lock().unwrap() = ex["console"]["action_error"].as_str().map(error_of);
    *console.stock.lock().unwrap() = ex["console"]["stock"]
        .as_object()
        .map(|s| stock_overview(&Value::Object(s.clone())));
    console.calls.lock().unwrap().clear();

    let req = &ex["request"];
    let mut path = text(req, "path").to_owned();
    let mut cookie: Option<String> = None;
    let mut session = None;
    match ex["as"].as_str().unwrap_or("anonymous") {
        "signed_in" => {
            let s = signed_in(app, h).await;
            cookie = Some(s.cookie.clone());
            session = Some(s);
        }
        "login_started" => {
            h.identity.set(Ok(claim(5, "Test Pilot", "A")));
            let (state, login) = start(app, "?return=/app/today").await;
            path = path.replace("<state>", &state);
            cookie = Some(login);
        }
        _ => {}
    }
    if let Some(c) = ex["cookie"].as_str() {
        cookie = Some(c.to_owned());
    }
    let method = Method::from_bytes(text(req, "method").as_bytes()).unwrap();
    let mut request = Request::builder().method(method.clone()).uri(&path);
    if let Some(c) = &cookie {
        request = request.header(header::COOKIE, c);
    }
    if method != Method::GET {
        let csrf_mode = req["csrf"].as_str().unwrap_or("valid");
        let origin_mode = req["origin"].as_str().unwrap_or("valid");
        if origin_mode == "valid" {
            request = request.header(header::ORIGIN, ORIGIN);
        } else if origin_mode == "wrong" {
            request = request.header(header::ORIGIN, "https://evil.example.test");
        }
        match (csrf_mode, &session) {
            ("valid", Some(s)) => request = request.header("x-csrf-token", &s.csrf),
            ("wrong", _) => request = request.header("x-csrf-token", "0".repeat(64)),
            _ => {}
        }
    }
    let res = send(app, request.body(Body::empty()).unwrap()).await;

    let want = &ex["response"];
    assert_eq!(
        u64::from(res.status.as_u16()),
        want["status"].as_u64().unwrap(),
        "{name}: status; body {}",
        res.body
    );
    for (header_name, expected) in want["headers"].as_object().into_iter().flatten() {
        let got = res
            .headers
            .get(header_name.as_str())
            .map(|v| v.to_str().unwrap().to_owned());
        let got = if header_name == "location" {
            got.map(|l| normalize_location(&l))
        } else {
            got
        };
        assert_eq!(
            got.as_deref(),
            expected.as_str(),
            "{name}: header {header_name}"
        );
    }
    if let Some(cookies) = want["set_cookie"].as_array() {
        let got: Vec<String> = res.cookies().iter().map(|c| normalize_cookie(c)).collect();
        let wanted: Vec<&str> = cookies.iter().map(|c| c.as_str().unwrap()).collect();
        assert_eq!(got, wanted, "{name}: set-cookie");
    }
    match want.get("body") {
        Some(expected) => {
            let mut body = res.json();
            let (ws, csrf) = session
                .as_ref()
                .map_or((String::new(), String::new()), |s| {
                    (s.workspace.clone(), s.csrf.clone())
                });
            normalize_body(&mut body, &ws, &csrf);
            assert_eq!(&body, expected, "{name}: body");
        }
        None => assert!(
            res.body.is_empty(),
            "{name}: body should be empty, got {}",
            res.body
        ),
    }
    if let Some(calls) = want["console_calls"].as_array() {
        let wanted: Vec<String> = calls
            .iter()
            .map(|c| c.as_str().unwrap().to_owned())
            .collect();
        assert_eq!(
            *console.calls.lock().unwrap(),
            wanted,
            "{name}: console calls"
        );
    }
}

fn error_of(e: &str) -> TodayError {
    match e {
        "not_found" => TodayError::NotFound,
        "too_many" => TodayError::TooMany,
        _ => TodayError::Unavailable,
    }
}

async fn run(file: &str) {
    let doc = read(file);
    let (app, h, console) = app().await;
    let examples = doc["examples"].as_array().unwrap();
    assert!(!examples.is_empty());
    for ex in examples {
        play(&app, &h, &console, ex).await;
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn frozen_session_examples() {
    run("session.json").await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn frozen_today_examples() {
    run("today.json").await;
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn frozen_stock_examples() {
    run("stock.json").await;
}
