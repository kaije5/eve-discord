//! The browser routes: sign-in start, the shared callback, `/api/v1/me`, sign-out and the
//! `/api` fallback. Every request goes through the real router with the real service.

use axum::body::Body;
use axum::http::{header, Method, Request, StatusCode};
use axum::Router;
use http_body_util::BodyExt;
use kernel::{DiscordUserId, EveCharacterId};
use tower::ServiceExt;

use super::{callback_router, WebSettings};
use crate::testkit::*;
use crate::{AccountStore, IdentityClaim};

const CALLBACK: &str = "/auth/callback";
const ORIGIN: &str = "https://companion.example.test";
const SESSION: &str = "__Host-eve_session";
const LOGIN: &str = "__Host-eve_login";

struct Response {
    status: StatusCode,
    headers: axum::http::HeaderMap,
    body: String,
}

impl Response {
    fn cookies(&self) -> Vec<String> {
        self.headers
            .get_all(header::SET_COOKIE)
            .iter()
            .map(|v| v.to_str().unwrap().to_owned())
            .collect()
    }
    fn cookie(&self, name: &str) -> Option<String> {
        self.cookies()
            .into_iter()
            .find(|c| c.starts_with(&format!("{name}=")))
    }
    fn header(&self, name: header::HeaderName) -> Option<&str> {
        self.headers.get(name).map(|v| v.to_str().unwrap())
    }
    fn json(&self) -> serde_json::Value {
        serde_json::from_str(&self.body).unwrap()
    }
}

async fn send(app: &Router, request: Request<Body>) -> Response {
    let res = app.clone().oneshot(request).await.unwrap();
    let (parts, body) = res.into_parts();
    Response {
        status: parts.status,
        headers: parts.headers,
        body: String::from_utf8(body.collect().await.unwrap().to_bytes().to_vec()).unwrap(),
    }
}

async fn get(app: &Router, uri: &str, cookie: Option<&str>) -> Response {
    let mut request = Request::get(uri);
    if let Some(cookie) = cookie {
        request = request.header(header::COOKIE, cookie);
    }
    send(app, request.body(Body::empty()).unwrap()).await
}

fn settings() -> WebSettings {
    WebSettings::from_public_url(&url::Url::parse(&format!("{ORIGIN}/")).unwrap())
}

async fn web_app() -> (Router, Harness) {
    let h = harness().await;
    (
        callback_router(h.svc.clone(), CALLBACK, Some(settings())),
        h,
    )
}

/// A router whose sign-in starts are limited to `per_minute` per address.
async fn limited_app(per_minute: u32, settings: WebSettings) -> (Router, Harness) {
    let counter = std::sync::Arc::new(FakeCounter::default());
    let h = harness_configured(100, move |svc| svc.with_sign_in_limit(counter, per_minute)).await;
    (callback_router(h.svc.clone(), CALLBACK, Some(settings)), h)
}

/// A sign-in start from `peer`, with the given `X-Forwarded-For` header lines.
async fn start_from(app: &Router, peer: &str, forwarded: &[&str]) -> StatusCode {
    let mut request = Request::get("/api/v1/session/login");
    for value in forwarded {
        request = request.header("x-forwarded-for", *value);
    }
    let mut request = request.body(Body::empty()).unwrap();
    request.extensions_mut().insert(axum::extract::ConnectInfo(
        format!("{peer}:50000")
            .parse::<std::net::SocketAddr>()
            .unwrap(),
    ));
    send(app, request).await.status
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn sign_in_starts_are_limited_per_peer_address() {
    let (app, _h) = limited_app(2, settings()).await;
    assert_eq!(
        start_from(&app, "203.0.113.9", &[]).await,
        StatusCode::SEE_OTHER
    );
    assert_eq!(
        start_from(&app, "203.0.113.9", &[]).await,
        StatusCode::SEE_OTHER
    );
    assert_eq!(
        start_from(&app, "203.0.113.9", &[]).await,
        StatusCode::TOO_MANY_REQUESTS
    );
    assert_eq!(
        start_from(&app, "203.0.113.10", &[]).await,
        StatusCode::SEE_OTHER
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_forwarded_header_is_not_believed_unless_the_peer_is_a_trusted_proxy() {
    let (app, _h) = limited_app(1, settings()).await;
    assert_eq!(
        start_from(&app, "203.0.113.9", &["198.51.100.1"]).await,
        StatusCode::SEE_OTHER
    );
    // Same peer, a different claimed client: still the same budget.
    assert_eq!(
        start_from(&app, "203.0.113.9", &["198.51.100.2"]).await,
        StatusCode::TOO_MANY_REQUESTS
    );
    // A peer in the trusted list is not enough when the list is empty, and a trusted list does
    // not help a peer outside it.
    let trusted =
        settings().with_trusted_proxies(["10.0.0.0/8".parse().unwrap()].into_iter().collect());
    let (app, _h) = limited_app(1, trusted).await;
    assert_eq!(
        start_from(&app, "203.0.113.9", &["198.51.100.1"]).await,
        StatusCode::SEE_OTHER
    );
    assert_eq!(
        start_from(&app, "203.0.113.9", &["198.51.100.2"]).await,
        StatusCode::TOO_MANY_REQUESTS
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn behind_a_trusted_proxy_each_client_has_its_own_budget() {
    let trusted =
        settings().with_trusted_proxies(["10.0.0.1".parse().unwrap()].into_iter().collect());
    let (app, _h) = limited_app(1, trusted).await;
    assert_eq!(
        start_from(&app, "10.0.0.1", &["198.51.100.1"]).await,
        StatusCode::SEE_OTHER
    );
    assert_eq!(
        start_from(&app, "10.0.0.1", &["198.51.100.2"]).await,
        StatusCode::SEE_OTHER
    );
    assert_eq!(
        start_from(&app, "10.0.0.1", &["198.51.100.1"]).await,
        StatusCode::TOO_MANY_REQUESTS
    );
    // A client that prepends addresses of its own, even over several header lines, gains nothing.
    assert_eq!(
        start_from(&app, "10.0.0.1", &["9.9.9.9", "198.51.100.1"]).await,
        StatusCode::TOO_MANY_REQUESTS
    );
    assert_eq!(
        start_from(&app, "10.0.0.1", &["9.9.9.9, 198.51.100.1"]).await,
        StatusCode::TOO_MANY_REQUESTS
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_request_without_a_known_peer_is_only_limited_globally() {
    let (app, _h) = limited_app(1, settings()).await;
    for _ in 0..3 {
        let res = get(&app, "/api/v1/session/login", None).await;
        assert_eq!(res.status, StatusCode::SEE_OTHER);
    }
}

fn claim(id: u64, name: &str, owner: &str) -> IdentityClaim {
    IdentityClaim {
        character_id: EveCharacterId::new(id),
        name: name.into(),
        owner_hash: Some(owner.into()),
    }
}

fn state_of(location: &str) -> String {
    url::Url::parse(location)
        .unwrap()
        .query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned()
}

/// `name=value` from a Set-Cookie line.
fn pair(set_cookie: &str) -> &str {
    set_cookie.split(';').next().unwrap()
}

fn token_of(cookie_pair: &str) -> &str {
    cookie_pair.split_once('=').unwrap().1
}

/// Starts a sign-in and returns the state and the login cookie pair the browser would send back.
async fn start(app: &Router, query: &str) -> (String, String) {
    let res = get(app, &format!("/api/v1/session/login{query}"), None).await;
    assert_eq!(res.status, StatusCode::SEE_OTHER, "{}", res.body);
    let state = state_of(res.header(header::LOCATION).unwrap());
    (state, pair(&res.cookie(LOGIN).unwrap()).to_owned())
}

/// A full sign-in through the routes; returns the session cookie pair.
async fn sign_in(app: &Router, h: &Harness, who: IdentityClaim) -> String {
    h.identity.set(Ok(who));
    let (state, login) = start(app, "").await;
    let res = get(
        app,
        &format!("{CALLBACK}?code=c&state={state}"),
        Some(&login),
    )
    .await;
    assert_eq!(res.status, StatusCode::SEE_OTHER, "{}", res.body);
    pair(&res.cookie(SESSION).unwrap()).to_owned()
}

fn assert_private(res: &Response) {
    assert_eq!(res.header(header::CACHE_CONTROL), Some("no-store"));
    assert_eq!(res.header(header::X_CONTENT_TYPE_OPTIONS), Some("nosniff"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn sign_in_start_sends_the_browser_to_eve_and_binds_it_with_a_login_cookie() {
    let (app, h) = web_app().await;
    let res = get(&app, "/api/v1/session/login", None).await;
    assert_eq!(res.status, StatusCode::SEE_OTHER);
    let location = res.header(header::LOCATION).unwrap();
    assert!(location.starts_with("https://login.example.test/authorize"));
    let cookie = res.cookie(LOGIN).unwrap();
    for attribute in [
        "Path=/",
        "Max-Age=600",
        "HttpOnly",
        "SameSite=Lax",
        "Secure",
    ] {
        assert!(
            cookie.contains(attribute),
            "{attribute} missing in {cookie}"
        );
    }
    assert!(!cookie.contains("Domain"));
    assert_private(&res);
    assert_eq!(h.one_time.entries.lock().unwrap().len(), 1);
    // The binding is in the cookie only, never in the state or the redirect.
    assert!(!location.contains(token_of(pair(&cookie))));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_web_routes_do_not_exist_unless_web_is_enabled() {
    let h = harness().await;
    let app = callback_router(h.svc.clone(), CALLBACK, None);
    for uri in ["/api/v1/session/login", "/api/v1/me", "/api/v1/anything"] {
        assert_eq!(get(&app, uri, None).await.status, StatusCode::NOT_FOUND);
    }
    assert!(h.one_time.entries.lock().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_callback_opens_a_session_cookie_and_redirects_to_the_app() {
    let (app, h) = web_app().await;
    h.identity.set(Ok(claim(5, "Five", "A")));
    let (state, login) = start(&app, "?return=/app/alerts").await;
    let res = get(
        &app,
        &format!("{CALLBACK}?code=c&state={state}"),
        Some(&login),
    )
    .await;
    assert_eq!(res.status, StatusCode::SEE_OTHER);
    assert_eq!(res.header(header::LOCATION), Some("/app/alerts"));
    let session = res.cookie(SESSION).unwrap();
    for attribute in [
        "Path=/",
        "Max-Age=43200",
        "HttpOnly",
        "SameSite=Lax",
        "Secure",
    ] {
        assert!(
            session.contains(attribute),
            "{attribute} missing in {session}"
        );
    }
    assert!(!session.contains("Domain"));
    // The one-use login cookie is cleared.
    assert!(res.cookie(LOGIN).unwrap().contains("Max-Age=0"));
    assert_private(&res);
    let token = token_of(pair(&session));
    assert!(!res.body.contains(token));
    assert!(!res.header(header::LOCATION).unwrap().contains(token));
    assert!(h.svc.session_actor(token).await.is_ok());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_hostile_return_target_lands_on_the_app_home() {
    let (app, h) = web_app().await;
    for (index, ret) in ["https://evil.test/", "//evil.test", "/app/../api/v1/me"]
        .into_iter()
        .enumerate()
    {
        h.identity.set(Ok(claim(10 + index as u64, "Pilot", "A")));
        let encoded: String = url::form_urlencoded::byte_serialize(ret.as_bytes()).collect();
        let (state, login) = start(&app, &format!("?return={encoded}")).await;
        let res = get(
            &app,
            &format!("{CALLBACK}?code=c&state={state}"),
            Some(&login),
        )
        .await;
        assert_eq!(res.header(header::LOCATION), Some("/app/"), "{ret}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_callback_from_a_browser_without_the_login_cookie_signs_nobody_in() {
    let (app, h) = web_app().await;
    h.identity.set(Ok(claim(5, "Five", "A")));
    let (state, _login) = start(&app, "").await;
    let res = get(&app, &format!("{CALLBACK}?code=c&state={state}"), None).await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert!(res.cookie(SESSION).is_none());
    assert_eq!(h.identity.calls(), 0);
    assert_eq!(h.sessions.count(), 0);
    assert_private(&res);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_browsers_login_cookie_does_not_complete_the_sign_in() {
    let (app, h) = web_app().await;
    h.identity.set(Ok(claim(5, "Five", "A")));
    let (state, _mine) = start(&app, "").await;
    let (_other_state, theirs) = start(&app, "").await;
    let res = get(
        &app,
        &format!("{CALLBACK}?code=c&state={state}"),
        Some(&theirs),
    )
    .await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert_eq!(h.identity.calls(), 0);
    assert_eq!(h.sessions.count(), 0);
    // The failure page is about signing in again, not about Discord.
    assert!(!res.body.contains("/eve-login"), "{}", res.body);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_cancelled_web_sign_in_burns_its_state() {
    let (app, h) = web_app().await;
    let (state, login) = start(&app, "").await;
    let res = get(
        &app,
        &format!("{CALLBACK}?error=access_denied&state={state}"),
        Some(&login),
    )
    .await;
    assert_eq!(res.status, StatusCode::BAD_REQUEST);
    assert!(h.one_time.entries.lock().unwrap().is_empty());
    assert!(res.cookie(LOGIN).unwrap().contains("Max-Age=0"));
    assert_eq!(h.identity.calls(), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn discord_login_still_links_when_web_is_enabled_and_a_stale_login_cookie_is_sent() {
    let (app, h) = web_app().await;
    h.identity.set(Ok(claim(77, "Linked", "A")));
    let state = state_of(
        h.svc
            .begin_login(DiscordUserId::new(42))
            .await
            .unwrap()
            .as_str(),
    );
    let res = get(
        &app,
        &format!("{CALLBACK}?code=c&state={state}"),
        Some(&format!("{LOGIN}=stale-cookie")),
    )
    .await;
    assert_eq!(res.status, StatusCode::OK);
    assert!(res.body.contains("is now linked to Discord account 42."));
    assert!(res.cookie(SESSION).is_none());
    assert_eq!(
        h.store
            .characters(DiscordUserId::new(42))
            .await
            .unwrap()
            .len(),
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn me_needs_a_session() {
    let (app, _h) = web_app().await;
    for cookie in [
        None,
        Some(format!("{SESSION}=not-a-session")),
        Some(format!("{SESSION}=")),
        Some(format!("{SESSION}={}", "x".repeat(500))),
        Some("other=1".to_owned()),
    ] {
        let res = get(&app, "/api/v1/me", cookie.as_deref()).await;
        assert_eq!(res.status, StatusCode::UNAUTHORIZED, "{cookie:?}");
        assert_eq!(res.json()["error"], "unauthenticated");
        assert_private(&res);
        assert_eq!(res.header(header::CONTENT_TYPE), Some("application/json"));
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn me_shows_only_the_signed_in_workspace() {
    let (app, h) = web_app().await;
    let first = sign_in(&app, &h, claim(5, "Same Name", "A")).await;
    let second = sign_in(&app, &h, claim(6, "Same Name", "B")).await;
    let one = get(&app, "/api/v1/me", Some(&first)).await;
    let two = get(&app, "/api/v1/me", Some(&second)).await;
    assert_eq!(one.status, StatusCode::OK);
    assert_private(&one);
    let (one, two) = (one.json(), two.json());
    assert_ne!(one["workspace"]["id"], two["workspace"]["id"]);
    assert_eq!(one["characters"].as_array().unwrap().len(), 1);
    assert_eq!(one["characters"][0]["id"], "5");
    assert_eq!(two["characters"][0]["id"], "6");
    assert_eq!(one["characters"][0]["primary"], true);
    assert_eq!(one["discord_connected"], false);
    assert_eq!(
        one["modules"],
        serde_json::json!({
            "grants": false,
            "inventory": false,
            "contracts": false,
            "logistics": false,
            "finance": false,
            "today": false,
            "industry": false,
            "colonies": false,
            "planning": false,
        })
    );
    assert_eq!(one["csrf_token"].as_str().unwrap().len(), 64);
    assert_ne!(one["csrf_token"], two["csrf_token"]);
    let text = one.to_string();
    assert!(
        !text.contains(token_of(&first)),
        "cookie value must not be echoed"
    );
    assert!(
        !text.contains("owner"),
        "the owner claim must not be exposed"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn me_reports_a_connected_discord_account_without_its_id() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    h.store
        .link_character(
            DiscordUserId::new(987_654_321),
            &claim(5, "Five", "A"),
            kernel::UnixMillis(1),
        )
        .await
        .unwrap();
    let res = get(&app, "/api/v1/me", Some(&cookie)).await;
    assert_eq!(res.json()["discord_connected"], true);
    assert!(!res.body.contains("987654321"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_expired_session_is_refused_and_its_cookie_cleared() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    h.clock
        .advance(std::time::Duration::from_secs(12 * 3600 + 1));
    let res = get(&app, "/api/v1/me", Some(&cookie)).await;
    assert_eq!(res.status, StatusCode::UNAUTHORIZED);
    assert!(res.cookie(SESSION).unwrap().contains("Max-Age=0"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failing_session_store_is_unavailable_not_signed_out() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    h.sessions
        .down
        .store(true, std::sync::atomic::Ordering::SeqCst);
    let res = get(&app, "/api/v1/me", Some(&cookie)).await;
    assert_eq!(res.status, StatusCode::SERVICE_UNAVAILABLE);
    assert_eq!(res.json()["error"], "unavailable");
    assert!(
        res.cookie(SESSION).is_none(),
        "the cookie is kept for when Redis returns"
    );
    assert!(!res.body.contains("sessions down"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_session_cookie_is_found_among_several_cookies() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let res = get(
        &app,
        "/api/v1/me",
        Some(&format!("theme=dark; {cookie}; other=1")),
    )
    .await;
    assert_eq!(res.status, StatusCode::OK);
}

fn logout(origin: Option<&str>, csrf: Option<&str>, cookie: Option<&str>) -> Request<Body> {
    let mut request = Request::builder()
        .method(Method::POST)
        .uri("/api/v1/session/logout");
    if let Some(origin) = origin {
        request = request.header(header::ORIGIN, origin);
    }
    if let Some(csrf) = csrf {
        request = request.header("x-csrf-token", csrf);
    }
    if let Some(cookie) = cookie {
        request = request.header(header::COOKIE, cookie);
    }
    request.body(Body::empty()).unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn logout_needs_the_right_origin_and_the_csrf_token_and_changes_nothing_otherwise() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let csrf = get(&app, "/api/v1/me", Some(&cookie)).await.json()["csrf_token"]
        .as_str()
        .unwrap()
        .to_owned();
    let other_csrf = h.svc.csrf_token("another-session");
    for (origin, token) in [
        (None, Some(csrf.as_str())),
        (Some("https://evil.test"), Some(csrf.as_str())),
        (
            Some("https://companion.example.test.evil.test"),
            Some(csrf.as_str()),
        ),
        (Some("null"), Some(csrf.as_str())),
        (Some(ORIGIN), None),
        (Some(ORIGIN), Some("")),
        (Some(ORIGIN), Some(other_csrf.as_str())),
        (Some(ORIGIN), Some(token_of(&cookie))),
    ] {
        let res = send(&app, logout(origin, token, Some(&cookie))).await;
        assert_eq!(res.status, StatusCode::FORBIDDEN, "{origin:?} {token:?}");
        assert_eq!(res.json()["error"], "forbidden");
        assert_eq!(h.sessions.count(), 1, "{origin:?} {token:?}");
    }
    assert_eq!(
        get(&app, "/api/v1/me", Some(&cookie)).await.status,
        StatusCode::OK
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn logout_without_a_session_cookie_is_unauthenticated() {
    let (app, _h) = web_app().await;
    let res = send(&app, logout(Some(ORIGIN), Some(&"0".repeat(64)), None)).await;
    assert_eq!(res.status, StatusCode::UNAUTHORIZED);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn logout_ends_the_session_clears_the_cookie_and_keeps_the_character() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let me = get(&app, "/api/v1/me", Some(&cookie)).await.json();
    let csrf = me["csrf_token"].as_str().unwrap();
    let res = send(&app, logout(Some(ORIGIN), Some(csrf), Some(&cookie))).await;
    assert_eq!(res.status, StatusCode::NO_CONTENT);
    assert!(res.cookie(SESSION).unwrap().contains("Max-Age=0"));
    assert_private(&res);
    assert_eq!(
        get(&app, "/api/v1/me", Some(&cookie)).await.status,
        StatusCode::UNAUTHORIZED
    );
    // Signing out of the browser is not unlinking EVE: the same character signs in again to
    // the same workspace.
    let again = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let me_again = get(&app, "/api/v1/me", Some(&again)).await.json();
    assert_eq!(me_again["workspace"]["id"], me["workspace"]["id"]);
    // A repeated logout of the dead session is still a success.
    let res = send(&app, logout(Some(ORIGIN), Some(csrf), Some(&cookie))).await;
    assert_eq!(res.status, StatusCode::NO_CONTENT);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn logout_by_get_is_not_allowed() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let res = get(&app, "/api/v1/session/logout", Some(&cookie)).await;
    assert_eq!(res.status, StatusCode::METHOD_NOT_ALLOWED);
    assert_private(&res);
    assert_eq!(h.sessions.count(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn unknown_api_paths_are_json_404s_and_never_html() {
    let (app, _h) = web_app().await;
    for uri in [
        "/api/v1/nothing",
        "/api/v2/me",
        "/api/v1/me/extra",
        "/api/x/y/z",
    ] {
        let res = get(&app, uri, None).await;
        assert_eq!(res.status, StatusCode::NOT_FOUND, "{uri}");
        assert_eq!(res.json()["error"], "not_found");
        assert_private(&res);
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn too_many_sign_in_starts_are_answered_with_a_page_not_a_redirect() {
    let (app, _h) = web_app().await;
    for _ in 0..60 {
        get(&app, "/api/v1/session/login", None).await;
    }
    let res = get(&app, "/api/v1/session/login", None).await;
    assert_eq!(res.status, StatusCode::TOO_MANY_REQUESTS);
    assert!(res.cookie(LOGIN).is_none());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn over_plain_http_for_development_the_cookies_drop_secure_and_the_host_prefix() {
    let h = harness().await;
    let app = callback_router(
        h.svc.clone(),
        CALLBACK,
        Some(WebSettings::from_public_url(
            &url::Url::parse("http://localhost:8080/").unwrap(),
        )),
    );
    let res = get(&app, "/api/v1/session/login", None).await;
    let cookie = res.cookie("eve_login").unwrap();
    assert!(!cookie.contains("Secure"), "{cookie}");
    assert!(cookie.contains("HttpOnly") && cookie.contains("SameSite=Lax"));
    assert!(res.cookie(LOGIN).is_none());
    // The origin check follows the configured origin, port included.
    h.identity.set(Ok(claim(5, "Five", "A")));
    let state = state_of(res.header(header::LOCATION).unwrap());
    let done = get(
        &app,
        &format!("{CALLBACK}?code=c&state={state}"),
        Some(pair(&cookie)),
    )
    .await;
    let session = pair(&done.cookie("eve_session").unwrap()).to_owned();
    let csrf = get(&app, "/api/v1/me", Some(&session)).await.json()["csrf_token"]
        .as_str()
        .unwrap()
        .to_owned();
    let denied = send(
        &app,
        logout(Some("http://localhost:9999"), Some(&csrf), Some(&session)),
    )
    .await;
    assert_eq!(denied.status, StatusCode::FORBIDDEN);
    let ok = send(
        &app,
        logout(Some("http://localhost:8080"), Some(&csrf), Some(&session)),
    )
    .await;
    assert_eq!(ok.status, StatusCode::NO_CONTENT);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn dashboard_needs_a_session_and_is_never_cached() {
    let (app, h) = web_app().await;
    let res = get(&app, "/api/v1/dashboard", None).await;
    assert_eq!(res.status, StatusCode::UNAUTHORIZED);
    assert_eq!(res.json()["error"], "unauthenticated");
    assert_private(&res);
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let ok = get(&app, "/api/v1/dashboard", Some(&cookie)).await;
    assert_eq!(ok.status, StatusCode::OK);
    assert_private(&ok);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn dashboard_of_a_web_only_workspace_has_no_discord_data() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let res = get(&app, "/api/v1/dashboard", Some(&cookie)).await;
    assert_eq!(res.json(), serde_json::json!({ "discord": null }));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn dashboard_shows_consent_delivery_and_alerts_without_the_discord_id() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let user = DiscordUserId::new(987_654_321);
    h.store
        .link_character(user, &claim(5, "Five", "A"), kernel::UnixMillis(1))
        .await
        .unwrap();
    let before = get(&app, "/api/v1/dashboard", Some(&cookie)).await.json();
    assert_eq!(
        before["discord"],
        serde_json::json!({
            "consent_at_unix_ms": null,
            "delivery": "unknown",
            "delivery_reason": null,
            "active_alerts": 0
        })
    );
    h.store
        .record_consent(user, kernel::UnixMillis(5))
        .await
        .unwrap();
    h.store
        .record_delivery(
            user,
            crate::DeliveryState::NeedsAttention(crate::DeliveryFailureCode::Blocked),
            kernel::UnixMillis(6),
        )
        .await
        .unwrap();
    *h.alerts.0.lock().unwrap() = Ok(4);
    let res = get(&app, "/api/v1/dashboard", Some(&cookie)).await;
    assert_eq!(
        res.json()["discord"],
        serde_json::json!({
            "consent_at_unix_ms": "5",
            "delivery": "needs_attention",
            "delivery_reason": "blocked",
            "active_alerts": 4
        })
    );
    assert!(!res.body.contains("987654321"));
    // An alert count that cannot be read is reported as unknown, not as zero.
    *h.alerts.0.lock().unwrap() = Err(());
    let res = get(&app, "/api/v1/dashboard", Some(&cookie)).await;
    assert_eq!(
        res.json()["discord"]["active_alerts"],
        serde_json::Value::Null
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_account_never_sees_the_dashboard_data_of_another() {
    let (app, h) = web_app().await;
    let first = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let second = sign_in(&app, &h, claim(6, "Six", "B")).await;
    h.store
        .link_character(
            DiscordUserId::new(111),
            &claim(5, "Five", "A"),
            kernel::UnixMillis(1),
        )
        .await
        .unwrap();
    h.store
        .record_consent(DiscordUserId::new(111), kernel::UnixMillis(5))
        .await
        .unwrap();
    // The first account has Discord and consent; the second signed in separately and has neither.
    let one = get(&app, "/api/v1/dashboard", Some(&first)).await.json();
    let two = get(&app, "/api/v1/dashboard", Some(&second)).await.json();
    assert_eq!(one["discord"]["consent_at_unix_ms"], "5");
    assert_eq!(two, serde_json::json!({ "discord": null }));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn dashboard_after_sign_out_or_redis_loss_asks_for_a_new_sign_in() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    h.sessions.entries.lock().unwrap().clear();
    let res = get(&app, "/api/v1/dashboard", Some(&cookie)).await;
    assert_eq!(res.status, StatusCode::UNAUTHORIZED);
    assert!(res.cookie(SESSION).unwrap().contains("Max-Age=0"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn dashboard_during_a_session_store_outage_is_unavailable() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    h.sessions
        .down
        .store(true, std::sync::atomic::Ordering::SeqCst);
    let res = get(&app, "/api/v1/dashboard", Some(&cookie)).await;
    assert_eq!(res.status, StatusCode::SERVICE_UNAVAILABLE);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn deleting_the_account_ends_its_browser_sessions() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let user = DiscordUserId::new(321);
    h.store
        .link_character(user, &claim(5, "Five", "A"), kernel::UnixMillis(1))
        .await
        .unwrap();
    assert_eq!(
        get(&app, "/api/v1/dashboard", Some(&cookie)).await.status,
        StatusCode::OK
    );
    h.svc.delete_account(user).await.unwrap();
    for path in ["/api/v1/me", "/api/v1/dashboard"] {
        assert_eq!(
            get(&app, path, Some(&cookie)).await.status,
            StatusCode::UNAUTHORIZED,
            "{path}"
        );
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn losing_every_session_forces_a_new_sign_in_but_loses_no_data() {
    let (app, h) = web_app().await;
    let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let before = get(&app, "/api/v1/me", Some(&cookie)).await.json();
    // What a Redis reset does to the session store.
    h.sessions.entries.lock().unwrap().clear();
    assert_eq!(
        get(&app, "/api/v1/me", Some(&cookie)).await.status,
        StatusCode::UNAUTHORIZED
    );
    let again = sign_in(&app, &h, claim(5, "Five", "A")).await;
    let after = get(&app, "/api/v1/me", Some(&again)).await.json();
    assert_eq!(after["workspace"], before["workspace"]);
    assert_eq!(after["characters"], before["characters"]);
}

// ---- /api/v1/grants (P02) -------------------------------------------------------------------

mod grants_api {
    use super::*;
    use kernel::{
        GrantId, GrantStatus, GrantView, SourceStatusView, SyncState, UnixMillis, WorkspaceId,
    };

    const GRANT_A: &str = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa";
    const GRANT_B: &str = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb";

    async fn grants_app() -> (Router, Harness) {
        let h = harness_with_grants().await;
        (
            callback_router(h.svc.clone(), CALLBACK, Some(settings())),
            h,
        )
    }

    fn view(id: &str, character: u64) -> GrantView {
        GrantView {
            grant_id: id.parse().unwrap(),
            character_id: EveCharacterId::new(character),
            scopes: vec!["esi-assets.read_assets.v1".into()],
            features: vec!["assets".into()],
            status: GrantStatus::Active,
            sources: vec![SourceStatusView {
                source: "assets".into(),
                last_complete_at: Some(UnixMillis(1_765_000_000_000)),
                next_eligible_at: None,
                state: SyncState::Ok,
            }],
        }
    }

    /// Signs a browser in and gives its workspace a character and one grant.
    async fn member(
        app: &Router,
        h: &Harness,
        character: u64,
        owner: &str,
        grant: &str,
    ) -> (String, String, WorkspaceId) {
        let cookie = sign_in(app, h, claim(character, "Pilot", owner)).await;
        let me = get(app, "/api/v1/me", Some(&cookie)).await.json();
        let csrf = me["csrf_token"].as_str().unwrap().to_owned();
        let workspace: WorkspaceId = me["workspace"]["id"].as_str().unwrap().parse().unwrap();
        h.grants
            .characters
            .lock()
            .unwrap()
            .insert((workspace.clone(), character));
        h.grants
            .views
            .lock()
            .unwrap()
            .insert(workspace.clone(), vec![view(grant, character)]);
        (cookie, csrf, workspace)
    }

    fn json_request(
        method: Method,
        uri: &str,
        origin: Option<&str>,
        csrf: Option<&str>,
        cookie: Option<&str>,
        body: Option<&str>,
    ) -> Request<Body> {
        let mut request = Request::builder().method(method).uri(uri);
        if let Some(origin) = origin {
            request = request.header(header::ORIGIN, origin);
        }
        if let Some(csrf) = csrf {
            request = request.header("x-csrf-token", csrf);
        }
        if let Some(cookie) = cookie {
            request = request.header(header::COOKIE, cookie);
        }
        if body.is_some() {
            request = request.header(header::CONTENT_TYPE, "application/json");
        }
        request
            .body(Body::from(body.unwrap_or_default().to_owned()))
            .unwrap()
    }

    fn post_body(character: u64) -> String {
        format!(r#"{{"character_id":"{character}","features":["assets"]}}"#)
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn list_requires_session() {
        let (app, _h) = grants_app().await;
        let res = get(&app, "/api/v1/grants", None).await;
        assert_eq!(res.status, StatusCode::UNAUTHORIZED);
        assert_eq!(res.json()["error"], "unauthenticated");
        assert_private(&res);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn list_shows_only_own_grants_and_the_offers() {
        let (app, h) = grants_app().await;
        let (cookie_a, ..) = member(&app, &h, 5, "A", GRANT_A).await;
        member(&app, &h, 6, "B", GRANT_B).await;
        let res = get(&app, "/api/v1/grants", Some(&cookie_a)).await;
        assert_eq!(res.status, StatusCode::OK);
        assert_private(&res);
        let body = res.json();
        let grants = body["grants"].as_array().unwrap();
        assert_eq!(grants.len(), 1);
        assert_eq!(grants[0]["id"], GRANT_A);
        assert_eq!(grants[0]["character_id"], "5");
        assert_eq!(grants[0]["status"], "active");
        assert_eq!(grants[0]["features"][0], "assets");
        assert_eq!(grants[0]["sources"][0]["source"], "assets");
        assert_eq!(grants[0]["sources"][0]["state"], "ok");
        assert_eq!(
            grants[0]["sources"][0]["last_complete_at_unix_ms"],
            "1765000000000"
        );
        assert!(grants[0]["sources"][0]["next_eligible_at_unix_ms"].is_null());
        assert_eq!(body["offers"][0]["id"], "assets");
        assert_eq!(body["offers"][0]["scopes"][0], "esi-assets.read_assets.v1");
        assert!(!res.body.contains(GRANT_B));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn list_contains_no_token_or_ciphertext_text() {
        let (app, h) = grants_app().await;
        let (cookie, ..) = member(&app, &h, 5, "A", GRANT_A).await;
        let body = get(&app, "/api/v1/grants", Some(&cookie)).await.body;
        for forbidden in ["token", "refresh", "cipher", "secret", "owner", "key_id"] {
            assert!(
                !body.to_lowercase().contains(forbidden),
                "{forbidden}: {body}"
            );
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn post_requires_origin_and_csrf() {
        let (app, h) = grants_app().await;
        let (cookie, csrf, _) = member(&app, &h, 5, "A", GRANT_A).await;
        let body = post_body(5);
        let other_csrf = h.svc.csrf_token("another-session");
        for (origin, token) in [
            (None, Some(csrf.as_str())),
            (Some("https://evil.test"), Some(csrf.as_str())),
            (Some(ORIGIN), None),
            (Some(ORIGIN), Some(other_csrf.as_str())),
        ] {
            let res = send(
                &app,
                json_request(
                    Method::POST,
                    "/api/v1/grants",
                    origin,
                    token,
                    Some(&cookie),
                    Some(&body),
                ),
            )
            .await;
            assert_eq!(res.status, StatusCode::FORBIDDEN, "{origin:?} {token:?}");
        }
        assert!(h.grants.consents.lock().unwrap().is_empty());
        let res = send(
            &app,
            json_request(
                Method::POST,
                "/api/v1/grants",
                Some(ORIGIN),
                Some(&csrf),
                Some(&cookie),
                Some(&body),
            ),
        )
        .await;
        assert_eq!(res.status, StatusCode::OK, "{}", res.body);
        assert_private(&res);
        assert!(res.json()["authorize_url"]
            .as_str()
            .unwrap()
            .starts_with("https://login.example.test/authorize"));
        assert_eq!(h.grants.consents.lock().unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn post_without_a_session_is_401() {
        let (app, _h) = grants_app().await;
        let res = send(
            &app,
            json_request(
                Method::POST,
                "/api/v1/grants",
                Some(ORIGIN),
                Some("x"),
                None,
                Some(&post_body(5)),
            ),
        )
        .await;
        assert_eq!(res.status, StatusCode::UNAUTHORIZED);
    }

    async fn post(app: &Router, cookie: &str, csrf: &str, body: &str) -> Response {
        send(
            app,
            json_request(
                Method::POST,
                "/api/v1/grants",
                Some(ORIGIN),
                Some(csrf),
                Some(cookie),
                Some(body),
            ),
        )
        .await
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn post_unknown_feature_is_400() {
        let (app, h) = grants_app().await;
        let (cookie, csrf, _) = member(&app, &h, 5, "A", GRANT_A).await;
        let res = post(
            &app,
            &cookie,
            &csrf,
            r#"{"character_id":"5","features":["everything"]}"#,
        )
        .await;
        assert_eq!(res.status, StatusCode::BAD_REQUEST);
        assert_eq!(res.json()["error"], "rejected");
        assert_eq!(res.json()["message"], "That permission is not available.");
        assert!(h.grants.consents.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn post_other_users_character_is_404() {
        let (app, h) = grants_app().await;
        let (cookie_a, csrf_a, _) = member(&app, &h, 5, "A", GRANT_A).await;
        member(&app, &h, 6, "B", GRANT_B).await;
        let res = post(&app, &cookie_a, &csrf_a, &post_body(6)).await;
        assert_eq!(res.status, StatusCode::NOT_FOUND);
        assert_eq!(res.json()["error"], "not_found");
        assert!(h.grants.consents.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn post_with_a_malformed_body_is_400_and_never_reaches_grants() {
        let (app, h) = grants_app().await;
        let (cookie, csrf, _) = member(&app, &h, 5, "A", GRANT_A).await;
        for body in [
            "",
            "not json",
            r#"{"character_id":"abc","features":["assets"]}"#,
            r#"{"character_id":"5"}"#,
            r#"{"character_id":"5","features":"assets"}"#,
            r#"{"character_id":"-1","features":["assets"]}"#,
        ] {
            let res = post(&app, &cookie, &csrf, body).await;
            assert_eq!(res.status, StatusCode::BAD_REQUEST, "{body}");
            assert_eq!(res.json()["error"], "bad_request", "{body}");
        }
        assert!(h.grants.consents.lock().unwrap().is_empty());
    }

    fn delete(
        grant: &str,
        origin: Option<&str>,
        csrf: Option<&str>,
        cookie: Option<&str>,
    ) -> Request<Body> {
        json_request(
            Method::DELETE,
            &format!("/api/v1/grants/{grant}"),
            origin,
            csrf,
            cookie,
            None,
        )
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn delete_requires_origin_and_csrf() {
        let (app, h) = grants_app().await;
        let (cookie, csrf, _) = member(&app, &h, 5, "A", GRANT_A).await;
        let other_csrf = h.svc.csrf_token("another-session");
        for (origin, token) in [
            (None, Some(csrf.as_str())),
            (Some("https://evil.test"), Some(csrf.as_str())),
            (Some(ORIGIN), None),
            (Some(ORIGIN), Some(other_csrf.as_str())),
        ] {
            let res = send(&app, delete(GRANT_A, origin, token, Some(&cookie))).await;
            assert_eq!(res.status, StatusCode::FORBIDDEN, "{origin:?} {token:?}");
        }
        assert!(h.grants.disconnects.lock().unwrap().is_empty());
        let res = send(&app, delete(GRANT_A, Some(ORIGIN), None, None)).await;
        assert_eq!(res.status, StatusCode::UNAUTHORIZED);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn delete_other_workspace_grant_is_404_and_unchanged() {
        let (app, h) = grants_app().await;
        let (cookie_a, csrf_a, _) = member(&app, &h, 5, "A", GRANT_A).await;
        let (cookie_b, ..) = member(&app, &h, 6, "B", GRANT_B).await;
        for target in [
            GRANT_B,
            "not-a-grant-id",
            "0000000000000000000000000000000f",
        ] {
            let res = send(
                &app,
                delete(target, Some(ORIGIN), Some(&csrf_a), Some(&cookie_a)),
            )
            .await;
            assert_eq!(res.status, StatusCode::NOT_FOUND, "{target}");
            assert_eq!(res.json()["error"], "not_found", "{target}");
        }
        let b = get(&app, "/api/v1/grants", Some(&cookie_b)).await.json();
        assert_eq!(b["grants"].as_array().unwrap().len(), 1);
        assert!(h.grants.disconnects.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn delete_removes_grant_and_204() {
        let (app, h) = grants_app().await;
        let (cookie, csrf, workspace) = member(&app, &h, 5, "A", GRANT_A).await;
        let res = send(
            &app,
            delete(GRANT_A, Some(ORIGIN), Some(&csrf), Some(&cookie)),
        )
        .await;
        assert_eq!(res.status, StatusCode::NO_CONTENT);
        assert_private(&res);
        let id: GrantId = GRANT_A.parse().unwrap();
        assert_eq!(
            h.grants.disconnects.lock().unwrap().clone(),
            vec![(workspace, id)]
        );
        let after = get(&app, "/api/v1/grants", Some(&cookie)).await.json();
        assert!(after["grants"].as_array().unwrap().is_empty());
        // Deleting it again says it is gone.
        let again = send(
            &app,
            delete(GRANT_A, Some(ORIGIN), Some(&csrf), Some(&cookie)),
        )
        .await;
        assert_eq!(again.status, StatusCode::NOT_FOUND);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn routes_are_404_when_grants_off() {
        let (app, h) = web_app().await;
        let cookie = sign_in(&app, &h, claim(5, "Five", "A")).await;
        let csrf = get(&app, "/api/v1/me", Some(&cookie)).await.json()["csrf_token"]
            .as_str()
            .unwrap()
            .to_owned();
        let list = get(&app, "/api/v1/grants", Some(&cookie)).await;
        assert_eq!(list.status, StatusCode::NOT_FOUND);
        assert_eq!(list.json()["error"], "not_found");
        let post = post(&app, &cookie, &csrf, &post_body(5)).await;
        assert_eq!(post.status, StatusCode::NOT_FOUND);
        let del = send(
            &app,
            delete(GRANT_A, Some(ORIGIN), Some(&csrf), Some(&cookie)),
        )
        .await;
        assert_eq!(del.status, StatusCode::NOT_FOUND);
    }
}

// ---- /api/v1/stock (P03) --------------------------------------------------------------------

mod stock_api {
    use super::*;
    use kernel::{
        LocationClass, ManualLine, SnapshotInfo, StockError, StockLine, StockOverview, StockSource,
        TypeId, UnixMillis, WorkspaceId,
    };

    async fn stock_app() -> (Router, Harness) {
        let h = harness_with_stock().await;
        (
            callback_router(h.svc.clone(), CALLBACK, Some(settings())),
            h,
        )
    }

    /// A signed-in browser: cookie, anti-forgery token and workspace.
    async fn member(
        app: &Router,
        h: &Harness,
        character: u64,
        owner: &str,
    ) -> (String, String, WorkspaceId) {
        let cookie = sign_in(app, h, claim(character, "Pilot", owner)).await;
        let me = get(app, "/api/v1/me", Some(&cookie)).await.json();
        (
            cookie,
            me["csrf_token"].as_str().unwrap().to_owned(),
            me["workspace"]["id"].as_str().unwrap().parse().unwrap(),
        )
    }

    fn request(
        method: Method,
        uri: &str,
        origin: Option<&str>,
        csrf: Option<&str>,
        cookie: Option<&str>,
        body: Option<&str>,
    ) -> Request<Body> {
        let mut request = Request::builder().method(method).uri(uri);
        if let Some(origin) = origin {
            request = request.header(header::ORIGIN, origin);
        }
        if let Some(csrf) = csrf {
            request = request.header("x-csrf-token", csrf);
        }
        if let Some(cookie) = cookie {
            request = request.header(header::COOKIE, cookie);
        }
        if body.is_some() {
            request = request.header(header::CONTENT_TYPE, "application/json");
        }
        request
            .body(Body::from(body.unwrap_or_default().to_owned()))
            .unwrap()
    }

    fn overview() -> StockOverview {
        StockOverview {
            lines: vec![StockLine {
                source: StockSource::Character(EveCharacterId::new(5)),
                location_id: 60_003_760,
                location_class: LocationClass::Station,
                location_label: Some("Jita IV - Moon 4".into()),
                has_alias: false,
                type_id: TypeId::new(34),
                type_name: Some("Tritanium".into()),
                eligible: 100,
                assembled: 0,
                fitted: 0,
                hold: 7,
                non_transferable: 0,
                unresolved: 2,
                reserved: 30,
                available: 60,
                deficit: 0,
                floor: 10,
                eligible_change: Some(-20),
                eligible_volume_micro_m3: Some(1_000_000),
            }],
            snapshots: vec![SnapshotInfo {
                character_id: EveCharacterId::new(5),
                committed_at: UnixMillis(1_765_000_000_000),
                observed_at: None,
                skipped_invalid: 0,
            }],
            manual: vec![ManualLine {
                stock_id: "cccccccccccccccccccccccccccccccc".into(),
                location_id: 60_003_760,
                location_label: None,
                type_id: TypeId::new(34),
                type_name: Some("Tritanium".into()),
                quantity: 25,
                author: "web".into(),
                updated_at: UnixMillis(1_765_000_000_000),
                version: 3,
            }],
            floors: Vec::new(),
            reservations_enabled: true,
        }
    }

    const STOCK_ID: &str = "cccccccccccccccccccccccccccccccc";

    async fn mutate(
        app: &Router,
        method: Method,
        uri: &str,
        csrf: &str,
        cookie: &str,
        body: Option<&str>,
    ) -> Response {
        send(
            app,
            request(method, uri, Some(ORIGIN), Some(csrf), Some(cookie), body),
        )
        .await
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn stock_requires_a_session() {
        let (app, _h) = stock_app().await;
        let res = get(&app, "/api/v1/stock", None).await;
        assert_eq!(res.status, StatusCode::UNAUTHORIZED);
        assert_eq!(res.json()["error"], "unauthenticated");
        assert_private(&res);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn overview_is_json_with_ids_as_strings() {
        let (app, h) = stock_app().await;
        let (cookie, _, workspace) = member(&app, &h, 5, "A").await;
        h.stock
            .overviews
            .lock()
            .unwrap()
            .insert(workspace, overview());
        let res = get(&app, "/api/v1/stock", Some(&cookie)).await;
        assert_eq!(res.status, StatusCode::OK, "{}", res.body);
        assert_private(&res);
        let body = res.json();
        let line = &body["lines"][0];
        assert_eq!(line["source"], "character");
        assert_eq!(line["character_id"], "5");
        assert_eq!(line["location_id"], "60003760");
        assert_eq!(line["location_class"], "station");
        assert_eq!(line["type_id"], 34);
        assert_eq!(line["type_name"], "Tritanium");
        assert_eq!(
            (
                line["eligible"].as_u64(),
                line["available"].as_u64(),
                line["unresolved"].as_u64()
            ),
            (Some(100), Some(60), Some(2))
        );
        assert_eq!(line["eligible_change"], -20);
        assert_eq!(line["eligible_volume_micro_m3"], "1000000");
        assert_eq!(
            body["snapshots"][0]["committed_at_unix_ms"],
            "1765000000000"
        );
        assert!(body["snapshots"][0]["observed_at_unix_ms"].is_null());
        assert_eq!(body["manual"][0]["id"], STOCK_ID);
        assert_eq!(body["manual"][0]["version"], 3);
        assert_eq!(body["reservations_enabled"], true);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_workspace_sees_only_its_own_stock() {
        let (app, h) = stock_app().await;
        let (cookie_a, _, wa) = member(&app, &h, 5, "A").await;
        let (cookie_b, ..) = member(&app, &h, 6, "B").await;
        h.stock.overviews.lock().unwrap().insert(wa, overview());
        let a = get(&app, "/api/v1/stock", Some(&cookie_a)).await.json();
        let b = get(&app, "/api/v1/stock", Some(&cookie_b)).await.json();
        assert_eq!(a["lines"].as_array().unwrap().len(), 1);
        assert!(b["lines"].as_array().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn changes_need_origin_and_csrf_and_do_nothing_otherwise() {
        let (app, h) = stock_app().await;
        let (cookie, csrf, _) = member(&app, &h, 5, "A").await;
        let body = r#"{"location_id":"60003760","type_id":34,"quantity":25}"#;
        let other = h.svc.csrf_token("another-session");
        for (origin, token) in [
            (None, Some(csrf.as_str())),
            (Some("https://evil.test"), Some(csrf.as_str())),
            (Some(ORIGIN), None),
            (Some(ORIGIN), Some(other.as_str())),
        ] {
            let res = send(
                &app,
                request(
                    Method::POST,
                    "/api/v1/stock/manual",
                    origin,
                    token,
                    Some(&cookie),
                    Some(body),
                ),
            )
            .await;
            assert_eq!(res.status, StatusCode::FORBIDDEN, "{origin:?} {token:?}");
        }
        assert!(h.stock.calls.lock().unwrap().is_empty());
        let none = send(
            &app,
            request(
                Method::POST,
                "/api/v1/stock/manual",
                Some(ORIGIN),
                Some("x"),
                None,
                Some(body),
            ),
        )
        .await;
        assert_eq!(none.status, StatusCode::UNAUTHORIZED);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn manual_entries_are_added_updated_and_deleted() {
        let (app, h) = stock_app().await;
        let (cookie, csrf, workspace) = member(&app, &h, 5, "A").await;
        let added = mutate(
            &app,
            Method::POST,
            "/api/v1/stock/manual",
            &csrf,
            &cookie,
            Some(r#"{"location_id":"60003760","type_id":34,"quantity":25}"#),
        )
        .await;
        assert_eq!(added.status, StatusCode::OK, "{}", added.body);
        assert_private(&added);
        assert_eq!(added.json()["quantity"], 25);
        assert_eq!(added.json()["id"], STOCK_ID);
        let updated = mutate(
            &app,
            Method::PUT,
            &format!("/api/v1/stock/manual/{STOCK_ID}"),
            &csrf,
            &cookie,
            Some(r#"{"quantity":30,"version":1}"#),
        )
        .await;
        assert_eq!(updated.status, StatusCode::OK, "{}", updated.body);
        assert_eq!(updated.json()["version"], 2);
        let deleted = mutate(
            &app,
            Method::DELETE,
            &format!("/api/v1/stock/manual/{STOCK_ID}?version=2"),
            &csrf,
            &cookie,
            None,
        )
        .await;
        assert_eq!(deleted.status, StatusCode::NO_CONTENT);
        let calls: Vec<String> = h
            .stock
            .calls
            .lock()
            .unwrap()
            .iter()
            .map(|(w, c)| {
                assert_eq!(*w, workspace);
                c.clone()
            })
            .collect();
        assert_eq!(
            calls,
            vec![
                "add_manual 60003760 34 25".to_owned(),
                format!("update_manual {STOCK_ID} 30 1"),
                format!("delete_manual {STOCK_ID} 2"),
            ]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn console_errors_map_to_stable_statuses() {
        let (app, h) = stock_app().await;
        let (cookie, csrf, _) = member(&app, &h, 5, "A").await;
        let uri = format!("/api/v1/stock/manual/{STOCK_ID}");
        for (error, status, code) in [
            (StockError::Conflict, StatusCode::CONFLICT, "conflict"),
            (StockError::NotFound, StatusCode::NOT_FOUND, "not_found"),
            (
                StockError::Unavailable,
                StatusCode::SERVICE_UNAVAILABLE,
                "unavailable",
            ),
        ] {
            *h.stock.next_error.lock().unwrap() = Some(error);
            let res = mutate(
                &app,
                Method::PUT,
                &uri,
                &csrf,
                &cookie,
                Some(r#"{"quantity":1,"version":1}"#),
            )
            .await;
            assert_eq!(res.status, status);
            assert_eq!(res.json()["error"], code);
        }
        *h.stock.next_error.lock().unwrap() = Some(StockError::Invalid("choose an item"));
        let res = mutate(
            &app,
            Method::PUT,
            &uri,
            &csrf,
            &cookie,
            Some(r#"{"quantity":1,"version":1}"#),
        )
        .await;
        assert_eq!(res.status, StatusCode::BAD_REQUEST);
        assert_eq!(res.json()["error"], "rejected");
        assert_eq!(res.json()["message"], "choose an item");
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn malformed_requests_are_400_and_never_reach_the_console() {
        let (app, h) = stock_app().await;
        let (cookie, csrf, _) = member(&app, &h, 5, "A").await;
        for (method, uri, body) in [
            (Method::POST, "/api/v1/stock/manual", "not json"),
            (
                Method::POST,
                "/api/v1/stock/manual",
                r#"{"location_id":"abc","type_id":34,"quantity":1}"#,
            ),
            (
                Method::POST,
                "/api/v1/stock/manual",
                r#"{"location_id":"1","type_id":-3,"quantity":1}"#,
            ),
            (
                Method::POST,
                "/api/v1/stock/manual",
                r#"{"location_id":"1","type_id":34,"quantity":-1}"#,
            ),
            (
                Method::PUT,
                "/api/v1/stock/floors/34",
                r#"{"quantity":"many"}"#,
            ),
            (
                Method::PUT,
                "/api/v1/stock/aliases/60003760",
                r#"{"alias":5}"#,
            ),
        ] {
            let res = mutate(&app, method, uri, &csrf, &cookie, Some(body)).await;
            assert_eq!(res.status, StatusCode::BAD_REQUEST, "{uri} {body}");
        }
        // A malformed id is the same answer as someone else's entry.
        let res = mutate(
            &app,
            Method::DELETE,
            "/api/v1/stock/manual/not-an-id?version=1",
            &csrf,
            &cookie,
            None,
        )
        .await;
        assert_eq!(res.status, StatusCode::NOT_FOUND);
        let res = mutate(
            &app,
            Method::DELETE,
            &format!("/api/v1/stock/manual/{STOCK_ID}"),
            &csrf,
            &cookie,
            None,
        )
        .await;
        assert_eq!(res.status, StatusCode::BAD_REQUEST, "missing version");
        assert!(h.stock.calls.lock().unwrap().is_empty());
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn aliases_and_floors_round_trip() {
        let (app, h) = stock_app().await;
        let (cookie, csrf, _) = member(&app, &h, 5, "A").await;
        for (method, uri, body) in [
            (
                Method::PUT,
                "/api/v1/stock/aliases/1030000000001",
                Some(r#"{"alias":"Home"}"#),
            ),
            (Method::DELETE, "/api/v1/stock/aliases/1030000000001", None),
            (
                Method::PUT,
                "/api/v1/stock/floors/34",
                Some(r#"{"quantity":500}"#),
            ),
            (Method::DELETE, "/api/v1/stock/floors/34", None),
        ] {
            let res = mutate(&app, method, uri, &csrf, &cookie, body).await;
            assert_eq!(res.status, StatusCode::NO_CONTENT, "{uri}");
        }
        let calls: Vec<String> = h
            .stock
            .calls
            .lock()
            .unwrap()
            .iter()
            .map(|(_, c)| c.clone())
            .collect();
        assert_eq!(
            calls,
            vec![
                "set_alias 1030000000001 Home",
                "clear_alias 1030000000001",
                "set_floor 34 500",
                "set_floor 34 0",
            ]
        );
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn without_inventory_there_are_no_stock_routes() {
        let h = harness().await;
        let app = callback_router(h.svc.clone(), CALLBACK, Some(settings()));
        let cookie = sign_in(&app, &h, claim(5, "Pilot", "A")).await;
        let res = get(&app, "/api/v1/stock", Some(&cookie)).await;
        assert_eq!(res.status, StatusCode::NOT_FOUND);
        assert_eq!(res.json()["error"], "not_found");
    }
}

#[cfg(test)]
mod contract_tests;
mod trips_web_tests;
