//! `/api/v1/obligations` (P04): the workspace comes from the session, changes need origin and an
//! anti-forgery token, and the module's fixed failure texts are all a browser ever sees.

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use axum::body::Body;
use axum::http::{header, Method, Request, StatusCode};
use axum::Router;
use futures_util::future::BoxFuture;
use http_body_util::BodyExt;
use kernel::{
    EveCharacterId, ManualRequest, ManualStatus, ObligationError, ObligationView,
    ObligationsConsole, ObligationsOverview, UnixMillis, WorkspaceId,
};
use secrecy::ExposeSecret;
use tower::ServiceExt;

use super::{callback_router, WebSettings};
use crate::testkit::*;
use crate::IdentityClaim;

const CALLBACK: &str = "/auth/callback";
const SESSION: &str = "__Host-eve_session";
const ORIGIN: &str = "https://companion.example.test";
const ID: &str = "cccccccccccccccccccccccccccccccc";

#[derive(Default)]
struct FakeObligations {
    calls: Mutex<Vec<(WorkspaceId, String)>>,
    views: Mutex<HashMap<WorkspaceId, Vec<ObligationView>>>,
    next_error: Mutex<Option<ObligationError>>,
}

impl FakeObligations {
    fn note(&self, w: &WorkspaceId, call: String) -> Result<(), ObligationError> {
        self.calls.lock().unwrap().push((w.clone(), call));
        match self.next_error.lock().unwrap().take() {
            Some(e) => Err(e),
            None => Ok(()),
        }
    }
    fn calls(&self) -> Vec<String> {
        self.calls
            .lock()
            .unwrap()
            .iter()
            .map(|(_, c)| c.clone())
            .collect()
    }
}

fn view(title: &str) -> ObligationView {
    ObligationView {
        id: ID.into(),
        origin: "manual",
        kind: "courier",
        role: None,
        phase: "open",
        title: title.into(),
        character_id: None,
        contract_id: None,
        start: Some(kernel::PlaceView {
            id: "60003760".into(),
            label: Some("Jita IV".into()),
        }),
        end: None,
        isk_in: 100_000_050,
        isk_out: 0,
        collateral: 5_000_000_000,
        volume_micro_m3: Some(5_000_500_000),
        deadline_at: Some(UnixMillis(1_800_000_000_000)),
        issued_at: None,
        accepted_at: None,
        completed_at: None,
        items_state: "sealed",
        items: Vec::new(),
        appraisal: None,
        appraisal_note: Some("sealed"),
        stock: Vec::new(),
        evidence: Vec::new(),
        evidence_conflict: false,
        vanished: false,
        reconciliation: "not_required",
        version: 1,
        updated_at: UnixMillis(1_700_000_000_000),
    }
}

impl ObligationsConsole for FakeObligations {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<ObligationsOverview, ObligationError>> {
        Box::pin(async move {
            Ok(ObligationsOverview {
                obligations: self
                    .views
                    .lock()
                    .unwrap()
                    .get(w)
                    .cloned()
                    .unwrap_or_default(),
                sources: Vec::new(),
                imports_enabled: true,
                reminders_enabled: false,
                committed_volume_micro_m3: 7,
            })
        })
    }
    fn add_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        r: ManualRequest,
    ) -> BoxFuture<'a, Result<ObligationView, ObligationError>> {
        Box::pin(async move {
            self.note(
                w,
                format!(
                    "add {} {:?} {:?} {} {} {} {:?} {:?} {:?} {}",
                    r.kind,
                    r.start_location_id,
                    r.end_location_id,
                    r.isk_in,
                    r.isk_out,
                    r.collateral,
                    r.volume_m3,
                    r.expires_at,
                    r.title,
                    r.items.len()
                ),
            )?;
            Ok(view(&r.title))
        })
    }
    fn set_manual_status<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        status: ManualStatus,
        v: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>> {
        Box::pin(async move { self.note(w, format!("status {id} {status:?} {v}")) })
    }
    fn delete_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        v: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>> {
        Box::pin(async move { self.note(w, format!("delete {id} {v}")) })
    }
    fn acknowledge<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        v: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>> {
        Box::pin(async move { self.note(w, format!("ack {id} {v}")) })
    }
}

struct Reply {
    status: StatusCode,
    headers: axum::http::HeaderMap,
    body: String,
}

impl Reply {
    fn json(&self) -> serde_json::Value {
        serde_json::from_str(&self.body).unwrap()
    }
}

async fn send(app: &Router, request: Request<Body>) -> Reply {
    let res = app.clone().oneshot(request).await.unwrap();
    let (parts, body) = res.into_parts();
    Reply {
        status: parts.status,
        headers: parts.headers,
        body: String::from_utf8(body.collect().await.unwrap().to_bytes().to_vec()).unwrap(),
    }
}

async fn rig() -> (Router, Harness, Arc<FakeObligations>) {
    let fake = Arc::new(FakeObligations::default());
    let inner = fake.clone();
    let h = harness_configured(100, move |svc| svc.with_obligations(inner)).await;
    let settings =
        WebSettings::from_public_url(&url::Url::parse("https://companion.example.test/").unwrap());
    (
        callback_router(h.svc.clone(), CALLBACK, Some(settings)),
        h,
        fake,
    )
}

/// Cookie, anti-forgery token and workspace of a signed-in browser.
async fn browser(h: &Harness, character: u64, owner: &str) -> (String, String, WorkspaceId) {
    h.identity.set(Ok(IdentityClaim {
        character_id: EveCharacterId::new(character),
        name: "Pilot".into(),
        owner_hash: Some(owner.into()),
    }));
    let start = h.svc.begin_web_login(None).await.unwrap();
    let state = start
        .url
        .query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned();
    let session = h
        .svc
        .complete_web_login(&state, "code", start.binding.expose_secret())
        .await
        .unwrap();
    let token = session.token.expose_secret().to_owned();
    (
        format!("{SESSION}={token}"),
        h.svc.csrf_token(&token),
        session.workspace,
    )
}

fn get(uri: &str, cookie: Option<&str>) -> Request<Body> {
    let mut r = Request::get(uri);
    if let Some(c) = cookie {
        r = r.header(header::COOKIE, c);
    }
    r.body(Body::empty()).unwrap()
}

fn change(
    method: Method,
    uri: &str,
    cookie: &str,
    csrf: &str,
    body: Option<&str>,
) -> Request<Body> {
    let mut r = Request::builder()
        .method(method)
        .uri(uri)
        .header(header::ORIGIN, ORIGIN)
        .header("x-csrf-token", csrf)
        .header(header::COOKIE, cookie);
    if body.is_some() {
        r = r.header(header::CONTENT_TYPE, "application/json");
    }
    r.body(Body::from(body.unwrap_or("").to_owned())).unwrap()
}

const COURIER: &str = r#"{"kind":"courier","title":"hand-off","start_location_id":"60003760","end_location_id":"60008494","isk_in":"1000000.50","isk_out":"0","collateral":"50000000","volume_m3":"5000.5","expires_at_unix_ms":"1800000000000","items":[]}"#;

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_routes_do_not_exist_until_the_module_is_on() {
    let h = harness().await;
    let settings =
        WebSettings::from_public_url(&url::Url::parse("https://companion.example.test/").unwrap());
    let app = callback_router(h.svc.clone(), CALLBACK, Some(settings));
    let (cookie, _, _) = browser(&h, 5, "A").await;
    let res = send(&app, get("/api/v1/obligations", Some(&cookie))).await;
    assert_eq!(res.status, StatusCode::NOT_FOUND);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn reading_needs_a_session_and_is_private() {
    let (app, h, fake) = rig().await;
    assert_eq!(
        send(&app, get("/api/v1/obligations", None)).await.status,
        StatusCode::UNAUTHORIZED
    );
    let (cookie, _, _) = browser(&h, 5, "A").await;
    let res = send(&app, get("/api/v1/obligations", Some(&cookie))).await;
    assert_eq!(res.status, StatusCode::OK);
    assert_eq!(res.headers[header::CACHE_CONTROL], "no-store");
    let body = res.json();
    assert_eq!(body["imports_enabled"], true);
    assert_eq!(body["reminders_enabled"], false);
    assert_eq!(body["committed_volume_micro_m3"], "7");
    assert!(fake.calls().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_workspace_reads_only_its_own_obligations_with_ids_and_money_as_text() {
    let (app, h, fake) = rig().await;
    let (cookie_a, _, a) = browser(&h, 5, "A").await;
    let (cookie_b, _, _) = browser(&h, 7, "B").await;
    fake.views.lock().unwrap().insert(a, vec![view("mine")]);
    let mine = send(&app, get("/api/v1/obligations", Some(&cookie_a)))
        .await
        .json();
    let theirs = send(&app, get("/api/v1/obligations", Some(&cookie_b)))
        .await
        .json();
    assert!(theirs["obligations"].as_array().unwrap().is_empty());
    let o = &mine["obligations"][0];
    assert_eq!(o["title"], "mine");
    assert_eq!(o["isk_in"], "100000050");
    assert_eq!(o["collateral"], "5000000000");
    assert_eq!(o["volume_micro_m3"], "5000500000");
    assert_eq!(o["deadline_at_unix_ms"], "1800000000000");
    assert_eq!(o["start"]["label"], "Jita IV");
    assert_eq!(o["appraisal_note"], "sealed");
    assert_eq!(o["version"], 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn changes_need_origin_session_and_token_and_do_nothing_otherwise() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let other = h.svc.csrf_token("another-session");
    for (origin, token) in [
        (None, Some(csrf.as_str())),
        (Some("https://evil.test"), Some(csrf.as_str())),
        (Some(ORIGIN), None),
        (Some(ORIGIN), Some(other.as_str())),
    ] {
        let mut r = Request::post("/api/v1/obligations/manual")
            .header(header::COOKIE, &cookie)
            .header(header::CONTENT_TYPE, "application/json");
        if let Some(o) = origin {
            r = r.header(header::ORIGIN, o);
        }
        if let Some(t) = token {
            r = r.header("x-csrf-token", t);
        }
        let res = send(&app, r.body(Body::from(COURIER)).unwrap()).await;
        assert_eq!(res.status, StatusCode::FORBIDDEN, "{origin:?} {token:?}");
    }
    let r = Request::post("/api/v1/obligations/manual")
        .header(header::ORIGIN, ORIGIN)
        .header("x-csrf-token", &csrf)
        .body(Body::from(COURIER))
        .unwrap();
    assert_eq!(send(&app, r).await.status, StatusCode::UNAUTHORIZED);
    assert!(fake.calls().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn manual_entries_are_added_changed_acknowledged_and_deleted() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, workspace) = browser(&h, 5, "A").await;
    let added = send(
        &app,
        change(
            Method::POST,
            "/api/v1/obligations/manual",
            &cookie,
            &csrf,
            Some(COURIER),
        ),
    )
    .await;
    assert_eq!(added.status, StatusCode::OK, "{}", added.body);
    assert_eq!(added.json()["title"], "hand-off");
    let uri = format!("/api/v1/obligations/{ID}");
    let put = |body: &str| change(Method::PUT, &uri, &cookie, &csrf, Some(body));
    assert_eq!(
        send(&app, put(r#"{"status":"done","version":1}"#))
            .await
            .status,
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        send(&app, put(r#"{"status":"open","version":2}"#))
            .await
            .status,
        StatusCode::NO_CONTENT
    );
    assert_eq!(
        send(&app, put(r#"{"status":"cancelled","version":3}"#))
            .await
            .status,
        StatusCode::NO_CONTENT
    );
    let ack = change(
        Method::POST,
        &format!("{uri}/acknowledge"),
        &cookie,
        &csrf,
        Some(r#"{"version":4}"#),
    );
    assert_eq!(send(&app, ack).await.status, StatusCode::NO_CONTENT);
    let del = change(
        Method::DELETE,
        &format!("{uri}?version=5"),
        &cookie,
        &csrf,
        None,
    );
    assert_eq!(send(&app, del).await.status, StatusCode::NO_CONTENT);
    let calls = fake.calls();
    assert!(calls[0].starts_with("add courier Some(60003760) Some(60008494) 1000000.50 0 50000000"));
    assert!(
        calls[0].contains("Some(\"5000.5\")") && calls[0].contains("UnixMillis(1800000000000)")
    );
    assert_eq!(
        calls[1..],
        [
            format!("status {ID} Done 1"),
            format!("status {ID} Open 2"),
            format!("status {ID} Cancelled 3"),
            format!("ack {ID} 4"),
            format!("delete {ID} 5"),
        ]
    );
    assert!(fake
        .calls
        .lock()
        .unwrap()
        .iter()
        .all(|(w, _)| *w == workspace));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn module_failures_become_fixed_replies() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let uri = format!("/api/v1/obligations/{ID}?version=1");
    for (error, status, code) in [
        (
            ObligationError::NotFound,
            StatusCode::NOT_FOUND,
            "not_found",
        ),
        (ObligationError::Conflict, StatusCode::CONFLICT, "conflict"),
        (
            ObligationError::Unavailable,
            StatusCode::SERVICE_UNAVAILABLE,
            "unavailable",
        ),
    ] {
        *fake.next_error.lock().unwrap() = Some(error);
        let res = send(&app, change(Method::DELETE, &uri, &cookie, &csrf, None)).await;
        assert_eq!(res.status, status);
        assert_eq!(res.json()["error"], code);
    }
    *fake.next_error.lock().unwrap() = Some(ObligationError::Invalid("choose an item"));
    let res = send(&app, change(Method::DELETE, &uri, &cookie, &csrf, None)).await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert_eq!(res.json()["error"], "rejected");
    assert_eq!(res.json()["message"], "choose an item");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn malformed_requests_never_reach_the_module() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let uri = format!("/api/v1/obligations/{ID}");
    let cases = [
        (
            Method::POST,
            "/api/v1/obligations/manual".to_owned(),
            "not json",
        ),
        (
            Method::POST,
            "/api/v1/obligations/manual".to_owned(),
            r#"{"kind":"courier"}"#,
        ),
        (
            Method::POST,
            "/api/v1/obligations/manual".to_owned(),
            r#"{"kind":"courier","title":"t","start_location_id":"abc","items":[]}"#,
        ),
        (Method::PUT, uri.clone(), r#"{"status":"sold","version":1}"#),
        (Method::PUT, uri.clone(), r#"{"status":"done"}"#),
        (Method::DELETE, uri.clone(), ""),
        (Method::DELETE, format!("{uri}?version=x"), ""),
        (Method::POST, format!("{uri}/acknowledge"), "{}"),
    ];
    for (method, uri, body) in cases {
        let b = (!body.is_empty()).then_some(body);
        let res = send(&app, change(method.clone(), &uri, &cookie, &csrf, b)).await;
        assert_eq!(res.status, StatusCode::BAD_REQUEST, "{method} {uri} {body}");
    }
    // An id that cannot exist is not found, whatever else is wrong.
    let res = send(
        &app,
        change(
            Method::DELETE,
            "/api/v1/obligations/not-an-id?version=1",
            &cookie,
            &csrf,
            None,
        ),
    )
    .await;
    assert_eq!(res.status, StatusCode::NOT_FOUND);
    assert!(fake.calls().is_empty());
}
