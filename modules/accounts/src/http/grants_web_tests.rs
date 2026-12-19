//! The grant half of the shared OAuth callback. The grants module is replaced by `FakeGrants`;
//! what matters here is which state goes where and which workspace accounts hands over.

use axum::body::Body;
use axum::http::{header, Request, StatusCode};
use axum::Router;
use http_body_util::BodyExt;
use kernel::{DiscordUserId, EveCharacterId, GrantError, WorkspaceId};
use secrecy::ExposeSecret;
use tower::ServiceExt;

use super::{callback_router, WebSettings};
use crate::testkit::*;
use crate::IdentityClaim;

const CALLBACK: &str = "/auth/callback";
const SESSION: &str = "__Host-eve_session";
const GRANT_STATE: &str = "g1.0123456789abcdef";

struct Reply {
    status: StatusCode,
    headers: axum::http::HeaderMap,
    body: String,
}

async fn get(app: &Router, uri: &str, cookie: Option<&str>) -> Reply {
    let mut request = Request::get(uri);
    if let Some(cookie) = cookie {
        request = request.header(header::COOKIE, cookie);
    }
    let res = app
        .clone()
        .oneshot(request.body(Body::empty()).unwrap())
        .await
        .unwrap();
    let (parts, body) = res.into_parts();
    Reply {
        status: parts.status,
        headers: parts.headers,
        body: String::from_utf8(body.collect().await.unwrap().to_bytes().to_vec()).unwrap(),
    }
}

fn settings() -> WebSettings {
    WebSettings::from_public_url(&url::Url::parse("https://companion.example.test/").unwrap())
}

async fn app(h: &Harness) -> Router {
    callback_router(h.svc.clone(), CALLBACK, Some(settings()))
}

/// Signs a browser in through the service and returns its cookie pair and workspace.
async fn browser(h: &Harness, character: u64, owner: &str) -> (String, WorkspaceId) {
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
    (
        format!("{SESSION}={}", session.token.expose_secret()),
        session.workspace,
    )
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn grant_state_is_routed_to_grants_and_not_to_login() {
    let h = harness_with_grants().await;
    let app = app(&h).await;
    let (cookie, workspace) = browser(&h, 5, "A").await;
    let calls_before = h.identity.calls();
    let res = get(
        &app,
        &format!("{CALLBACK}?code=c&state={GRANT_STATE}"),
        Some(&cookie),
    )
    .await;
    assert_eq!(res.status, StatusCode::SEE_OTHER);
    assert_eq!(res.headers[header::LOCATION], "/app/");
    assert_eq!(res.headers[header::CACHE_CONTROL], "no-store");
    assert_eq!(
        h.grants.completes.lock().unwrap().clone(),
        vec![(GRANT_STATE.to_owned(), "c".to_owned(), Some(workspace))]
    );
    // Login was not touched: EVE identity was not asked and no login state was consumed.
    assert_eq!(h.identity.calls(), calls_before);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn login_state_never_reaches_grants() {
    let h = harness_with_grants().await;
    let app = app(&h).await;
    let state = h
        .svc
        .begin_login(DiscordUserId::new(42))
        .await
        .unwrap()
        .query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned();
    assert!(!state.starts_with("g1."));
    let res = get(&app, &format!("{CALLBACK}?code=c&state={state}"), None).await;
    assert_eq!(res.status, StatusCode::OK);
    assert!(h.grants.completes.lock().unwrap().is_empty());
    assert!(h.grants.cancels.lock().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn grant_callback_without_session_is_refused() {
    let h = harness_with_grants().await;
    let app = app(&h).await;
    *h.grants.complete_result.lock().unwrap() = Err(GrantError::Rejected(
        "Finish this from the same browser you started in. Nothing was saved.",
    ));
    let res = get(
        &app,
        &format!("{CALLBACK}?code=c&state={GRANT_STATE}"),
        None,
    )
    .await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert!(res.body.contains("Finish this from the same browser"));
    assert_eq!(
        h.grants.completes.lock().unwrap().clone(),
        vec![(GRANT_STATE.to_owned(), "c".to_owned(), None)]
    );
    assert!(!res.body.contains(GRANT_STATE));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_session_cookie_that_is_not_live_counts_as_signed_out() {
    let h = harness_with_grants().await;
    let app = app(&h).await;
    let cookie = format!("{SESSION}=not-a-real-session");
    get(
        &app,
        &format!("{CALLBACK}?code=c&state={GRANT_STATE}"),
        Some(&cookie),
    )
    .await;
    assert_eq!(h.grants.completes.lock().unwrap()[0].2, None);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn grant_callback_cancelled_burns_state() {
    let h = harness_with_grants().await;
    let app = app(&h).await;
    let (cookie, _) = browser(&h, 5, "A").await;
    let res = get(
        &app,
        &format!("{CALLBACK}?error=access_denied&error_description=secret&state={GRANT_STATE}"),
        Some(&cookie),
    )
    .await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert!(!res.body.contains("access_denied") && !res.body.contains("secret"));
    assert_eq!(
        h.grants.cancels.lock().unwrap().clone(),
        vec![GRANT_STATE.to_owned()]
    );
    assert!(h.grants.completes.lock().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn grant_callback_without_a_code_burns_state_too() {
    let h = harness_with_grants().await;
    let app = app(&h).await;
    let res = get(&app, &format!("{CALLBACK}?state={GRANT_STATE}"), None).await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert_eq!(h.grants.cancels.lock().unwrap().len(), 1);
    assert!(h.grants.completes.lock().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn grant_callback_other_workspace_session_is_refused() {
    let h = harness_with_grants().await;
    let app = app(&h).await;
    let (_, _started_in) = browser(&h, 5, "A").await;
    let (other_cookie, other) = browser(&h, 6, "B").await;
    *h.grants.complete_result.lock().unwrap() = Err(GrantError::Rejected(
        "Finish this from the same browser you started in. Nothing was saved.",
    ));
    let res = get(
        &app,
        &format!("{CALLBACK}?code=c&state={GRANT_STATE}"),
        Some(&other_cookie),
    )
    .await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    // Accounts hands over the workspace of the browser that finished it, nothing else.
    assert_eq!(h.grants.completes.lock().unwrap()[0].2, Some(other));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_expired_grant_link_and_an_unavailable_service_are_told_apart() {
    let h = harness_with_grants().await;
    let app = app(&h).await;
    *h.grants.complete_result.lock().unwrap() = Err(GrantError::NotFound);
    let gone = get(
        &app,
        &format!("{CALLBACK}?code=c&state={GRANT_STATE}"),
        None,
    )
    .await;
    assert_eq!(gone.status, StatusCode::BAD_REQUEST);
    assert!(gone.body.contains("expired"));
    *h.grants.complete_result.lock().unwrap() = Err(GrantError::Unavailable);
    let down = get(
        &app,
        &format!("{CALLBACK}?code=c&state={GRANT_STATE}"),
        None,
    )
    .await;
    assert_eq!(down.status, StatusCode::SERVICE_UNAVAILABLE);
    assert!(!down.body.contains("Unavailable") && !down.body.contains(GRANT_STATE));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn with_grants_absent_a_grant_looking_state_is_an_unknown_login_state() {
    let h = harness().await;
    let app = app(&h).await;
    let res = get(
        &app,
        &format!("{CALLBACK}?code=c&state={GRANT_STATE}"),
        None,
    )
    .await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert_eq!(h.identity.calls(), 0);
    assert!(h.grants.completes.lock().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn without_web_sign_in_a_grant_state_is_refused_and_burned() {
    let h = harness_with_grants().await;
    let app = callback_router(h.svc.clone(), CALLBACK, None);
    let res = get(
        &app,
        &format!("{CALLBACK}?code=c&state={GRANT_STATE}"),
        None,
    )
    .await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert!(h.grants.completes.lock().unwrap().is_empty());
    assert_eq!(h.grants.cancels.lock().unwrap().len(), 1);
}
