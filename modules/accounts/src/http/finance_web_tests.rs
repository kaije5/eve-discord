//! `/api/v1/finance` (P09): the workspace comes from the session, changes need origin and an
//! anti-forgery token, and money travels as text.

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use axum::body::Body;
use axum::http::{header, Method, Request, StatusCode};
use axum::Router;
use futures_util::future::BoxFuture;
use http_body_util::BodyExt;
use kernel::{
    EveCharacterId, FinanceConsole, FinanceError, FinanceOverview, FinanceRecord, LotRequest,
    SaleRequest, SaleView, TransferRequest, UnixMillis, WorkspaceId,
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
struct FakeFinance {
    calls: Mutex<Vec<String>>,
    sales: Mutex<HashMap<WorkspaceId, Vec<SaleView>>>,
    next_error: Mutex<Option<FinanceError>>,
}

impl FakeFinance {
    fn note(&self, call: String) -> Result<(), FinanceError> {
        self.calls.lock().unwrap().push(call);
        match self.next_error.lock().unwrap().take() {
            Some(e) => Err(e),
            None => Ok(()),
        }
    }
    fn calls(&self) -> Vec<String> {
        self.calls.lock().unwrap().clone()
    }
}

fn sale_view() -> SaleView {
    SaleView {
        id: ID.into(),
        origin: "wallet",
        type_id: 34,
        quantity: 40,
        unit_price: 800,
        gross: 32_000,
        fees: Some(1_000),
        basis: 20_000,
        unknown_quantity: 0,
        status: "realized",
        reason: None,
        profit: Some(11_000),
        category: "gas",
        character_id: Some("2112625428".into()),
        sold_at: UnixMillis(1_700_000_000_000),
        version: 3,
    }
}

impl FinanceConsole for FakeFinance {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<FinanceOverview, FinanceError>> {
        Box::pin(async move {
            Ok(FinanceOverview {
                sales: self
                    .sales
                    .lock()
                    .unwrap()
                    .get(w)
                    .cloned()
                    .unwrap_or_default(),
                lots: Vec::new(),
                transfers: Vec::new(),
                sources: Vec::new(),
                realized_total: 11_000,
                unresolved_gross: 99,
                unresolved_sales: 1,
                unsold_cost: 30_000,
                unsold_cost_unknown_quantity: 5,
                imports_enabled: true,
            })
        })
    }
    fn add_lot<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        r: LotRequest,
    ) -> BoxFuture<'a, Result<String, FinanceError>> {
        Box::pin(async move {
            self.note(format!(
                "lot {} {} {:?} {}",
                r.type_id, r.quantity, r.unit_cost, r.fees
            ))?;
            Ok(ID.into())
        })
    }
    fn add_sale<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        r: SaleRequest,
    ) -> BoxFuture<'a, Result<String, FinanceError>> {
        Box::pin(async move {
            self.note(format!(
                "sale {} {} {} {:?}",
                r.type_id, r.quantity, r.unit_price, r.fees
            ))?;
            Ok(ID.into())
        })
    }
    fn add_transfer<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        r: TransferRequest,
    ) -> BoxFuture<'a, Result<String, FinanceError>> {
        Box::pin(async move {
            self.note(format!(
                "transfer {} {} {} {:?}",
                r.kind, r.from_character, r.to_character, r.amount
            ))?;
            Ok(ID.into())
        })
    }
    fn classify<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        record: FinanceRecord,
        id: &'a str,
        category: &'a str,
        v: u64,
    ) -> BoxFuture<'a, Result<(), FinanceError>> {
        Box::pin(async move { self.note(format!("classify {record:?} {id} {category} {v}")) })
    }
    fn set_sale_fees<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        id: &'a str,
        fees: &'a str,
        v: u64,
    ) -> BoxFuture<'a, Result<(), FinanceError>> {
        Box::pin(async move { self.note(format!("fees {id} {fees} {v}")) })
    }
    fn delete<'a>(
        &'a self,
        _w: &'a WorkspaceId,
        record: FinanceRecord,
        id: &'a str,
    ) -> BoxFuture<'a, Result<(), FinanceError>> {
        Box::pin(async move { self.note(format!("delete {record:?} {id}")) })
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

async fn rig() -> (Router, Harness, Arc<FakeFinance>) {
    let fake = Arc::new(FakeFinance::default());
    let inner = fake.clone();
    let h = harness_configured(100, move |svc| svc.with_finance(inner)).await;
    let settings =
        WebSettings::from_public_url(&url::Url::parse("https://companion.example.test/").unwrap());
    (
        callback_router(h.svc.clone(), CALLBACK, Some(settings)),
        h,
        fake,
    )
}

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

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_routes_do_not_exist_until_the_module_is_on() {
    let h = harness().await;
    let settings =
        WebSettings::from_public_url(&url::Url::parse("https://companion.example.test/").unwrap());
    let app = callback_router(h.svc.clone(), CALLBACK, Some(settings));
    let (cookie, _, _) = browser(&h, 5, "A").await;
    let res = send(&app, get("/api/v1/finance", Some(&cookie))).await;
    assert_eq!(res.status, StatusCode::NOT_FOUND);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn reading_needs_a_session_and_shows_only_the_own_workspace_with_money_as_text() {
    let (app, h, fake) = rig().await;
    assert_eq!(
        send(&app, get("/api/v1/finance", None)).await.status,
        StatusCode::UNAUTHORIZED
    );
    let (cookie_a, _, a) = browser(&h, 5, "A").await;
    let (cookie_b, _, _) = browser(&h, 7, "B").await;
    fake.sales.lock().unwrap().insert(a, vec![sale_view()]);
    let mine = send(&app, get("/api/v1/finance", Some(&cookie_a))).await;
    assert_eq!(mine.status, StatusCode::OK);
    assert_eq!(mine.headers[header::CACHE_CONTROL], "no-store");
    let body = mine.json();
    assert_eq!(body["realized_total"], "11000");
    assert_eq!(body["unresolved_gross"], "99");
    assert_eq!(body["unsold_cost"], "30000");
    assert_eq!(body["unsold_cost_unknown_quantity"], "5");
    assert_eq!(body["imports_enabled"], true);
    let s = &body["sales"][0];
    assert_eq!(
        (
            s["gross"].as_str(),
            s["fees"].as_str(),
            s["profit"].as_str()
        ),
        (Some("32000"), Some("1000"), Some("11000"))
    );
    assert_eq!(s["status"], "realized");
    assert_eq!(s["sold_at_unix_ms"], "1700000000000");
    let theirs = send(&app, get("/api/v1/finance", Some(&cookie_b)))
        .await
        .json();
    assert!(theirs["sales"].as_array().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn changes_without_origin_or_token_do_nothing() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let body = r#"{"type_id":34,"quantity":1,"unit_price":"8"}"#;
    let no_origin = Request::post("/api/v1/finance/sales")
        .header(header::COOKIE, &cookie)
        .header("x-csrf-token", &csrf)
        .header(header::CONTENT_TYPE, "application/json")
        .body(Body::from(body))
        .unwrap();
    assert_eq!(send(&app, no_origin).await.status, StatusCode::FORBIDDEN);
    let bad_token = change(
        Method::POST,
        "/api/v1/finance/sales",
        &cookie,
        "nope",
        Some(body),
    );
    assert!(send(&app, bad_token).await.status.is_client_error());
    assert!(fake.calls().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn records_are_added_classified_priced_and_deleted() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let add = |uri: &str, body: &str| change(Method::POST, uri, &cookie, &csrf, Some(body));
    let lot = send(
        &app,
        add(
            "/api/v1/finance/lots",
            r#"{"type_id":34,"quantity":100,"unit_cost":"5.25","fees":"1"}"#,
        ),
    )
    .await;
    assert_eq!(
        (lot.status, lot.json()["id"].as_str().map(str::to_owned)),
        (StatusCode::OK, Some(ID.to_owned()))
    );
    let sale = send(
        &app,
        add(
            "/api/v1/finance/sales",
            r#"{"type_id":34,"quantity":40,"unit_price":"8","sold_at_unix_ms":"1700000000000"}"#,
        ),
    )
    .await;
    assert_eq!(sale.status, StatusCode::OK);
    let transfer = send(
        &app,
        add(
            "/api/v1/finance/transfers",
            r#"{"kind":"isk","from_character":"1","to_character":"2","amount":"500"}"#,
        ),
    )
    .await;
    assert_eq!(transfer.status, StatusCode::OK);
    let uri = format!("/api/v1/finance/sales/{ID}/category");
    let put = |uri: &str, body: &str| change(Method::PUT, uri, &cookie, &csrf, Some(body));
    assert_eq!(
        send(&app, put(&uri, r#"{"category":"gas","version":2}"#))
            .await
            .status,
        StatusCode::NO_CONTENT
    );
    let uri = format!("/api/v1/finance/sales/{ID}/fees");
    assert_eq!(
        send(&app, put(&uri, r#"{"fees":"3.20","version":3}"#))
            .await
            .status,
        StatusCode::NO_CONTENT
    );
    let uri = format!("/api/v1/finance/lots/{ID}");
    let del = send(&app, change(Method::DELETE, &uri, &cookie, &csrf, None)).await;
    assert_eq!(del.status, StatusCode::NO_CONTENT);
    assert_eq!(
        fake.calls(),
        vec![
            "lot 34 100 Some(\"5.25\") 1".to_owned(),
            "sale 34 40 8 None".to_owned(),
            "transfer isk 1 2 Some(\"500\")".to_owned(),
            format!("classify Sale {ID} gas 2"),
            format!("fees {ID} 3.20 3"),
            format!("delete Lot {ID}"),
        ]
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn bad_bodies_ids_and_failures_get_fixed_answers() {
    let (app, h, fake) = rig().await;
    let (cookie, csrf, _) = browser(&h, 5, "A").await;
    let post = |uri: &str, body: &str| change(Method::POST, uri, &cookie, &csrf, Some(body));
    // An unknown field and a malformed number never reach the console.
    for body in [
        r#"{"type_id":34,"quantity":1,"unit_price":"8","admin":true}"#,
        r#"{"type_id":"x","quantity":1,"unit_price":"8"}"#,
        r#"{"type_id":34,"quantity":1,"unit_price":"8","sold_at_unix_ms":"soon"}"#,
    ] {
        assert_eq!(
            send(&app, post("/api/v1/finance/sales", body)).await.status,
            StatusCode::BAD_REQUEST
        );
    }
    assert!(fake.calls().is_empty());
    let bad_id = format!("/api/v1/finance/sales/{}/category", "x".repeat(32));
    let put = change(
        Method::PUT,
        &bad_id,
        &cookie,
        &csrf,
        Some(r#"{"category":"gas","version":1}"#),
    );
    assert_eq!(send(&app, put).await.status, StatusCode::NOT_FOUND);
    // The console's own refusals: its fixed text and the right status codes.
    *fake.next_error.lock().unwrap() =
        Some(FinanceError::Invalid("Enter a quantity of at least 1."));
    let res = send(
        &app,
        post(
            "/api/v1/finance/sales",
            r#"{"type_id":34,"quantity":0,"unit_price":"8"}"#,
        ),
    )
    .await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert_eq!(res.json()["message"], "Enter a quantity of at least 1.");
    *fake.next_error.lock().unwrap() = Some(FinanceError::Conflict);
    let uri = format!("/api/v1/finance/sales/{ID}/category");
    let res = send(
        &app,
        change(
            Method::PUT,
            &uri,
            &cookie,
            &csrf,
            Some(r#"{"category":"gas","version":1}"#),
        ),
    )
    .await;
    assert_eq!(res.status, StatusCode::CONFLICT);
    *fake.next_error.lock().unwrap() = Some(FinanceError::NotFound);
    let uri = format!("/api/v1/finance/transfers/{ID}");
    let res = send(&app, change(Method::DELETE, &uri, &cookie, &csrf, None)).await;
    assert_eq!(res.status, StatusCode::NOT_FOUND);
}
