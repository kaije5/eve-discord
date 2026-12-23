//! The OAuth callback: a single GET route that finishes a login, for Discord and, when web is
//! enabled, for browser sign-in too. Every reply is a small private page or a redirect; it never
//! echoes the code, the state or any text from EVE. The browser API lives in [`web`].

mod finance;
mod obligations;
mod pages;
mod today;
mod trips;
mod web;

use std::sync::Arc;

use axum::extract::{RawQuery, State};
use axum::http::{header, HeaderMap, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Redirect, Response};
use axum::routing::get;
use axum::Router;
use kernel::{ErrorCategory, GrantCallback, GrantError};

use crate::{AccountsError, AccountsService, CallbackOutcome};

pub use web::WebSettings;

/// What the callback route needs; `web` is `None` when browser sign-in is disabled.
#[derive(Clone)]
struct CallbackState {
    service: Arc<AccountsService>,
    web: Option<Arc<WebSettings>>,
}

fn escape(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    for ch in text.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#39;"),
            c => out.push(c),
        }
    }
    out
}

/// `body_html` must already be escaped.
fn page(status: StatusCode, heading: &str, body_html: &str) -> Response {
    let html = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\
         <title>EVE Companion</title>\
         <style>body{{font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;line-height:1.5}}</style>\
         </head><body><h1>{}</h1><p>{body_html}</p></body></html>",
        escape(heading)
    );
    let mut response = (status, html).into_response();
    let headers = response.headers_mut();
    for (name, value) in [
        (header::CONTENT_TYPE, "text/html; charset=utf-8"),
        (header::CACHE_CONTROL, "no-store"),
        (header::REFERRER_POLICY, "no-referrer"),
        (
            header::CONTENT_SECURITY_POLICY,
            "default-src 'none'; style-src 'unsafe-inline'",
        ),
        (header::X_CONTENT_TYPE_OPTIONS, "nosniff"),
    ] {
        headers.insert(name, HeaderValue::from_static(value));
    }
    response
}

fn failure(error: &AccountsError) -> Response {
    failure_for(error, false)
}

/// `browser` selects wording for a failed browser sign-in, which must not send the user to
/// Discord commands.
fn failure_for(error: &AccountsError, browser: bool) -> Response {
    let status = match error {
        AccountsError::InvalidOrExpiredLogin | AccountsError::ConsentRequired => {
            StatusCode::BAD_REQUEST
        }
        AccountsError::CharacterOwnedByAnotherUser | AccountsError::WorkspaceMergeRefused => {
            StatusCode::CONFLICT
        }
        AccountsError::NeedsDiscordConfirmation => StatusCode::FORBIDDEN,
        AccountsError::Unauthenticated => StatusCode::UNAUTHORIZED,
        AccountsError::RateLimited | AccountsError::TestTooSoon { .. } => {
            StatusCode::TOO_MANY_REQUESTS
        }
        AccountsError::Identity(ErrorCategory::Authentication) => StatusCode::BAD_REQUEST,
        AccountsError::Identity(_) => StatusCode::BAD_GATEWAY,
        AccountsError::NotFound => StatusCode::NOT_FOUND,
        AccountsError::Store(_) => StatusCode::INTERNAL_SERVER_ERROR,
    };
    let message = match (browser, error) {
        (true, AccountsError::InvalidOrExpiredLogin) => {
            "This sign-in link has expired or was already used. Go back to the app and sign in again.".to_owned()
        }
        _ => error.user_message(),
    };
    page(status, "Login failed", &escape(&message))
}

async fn callback(
    State(state): State<CallbackState>,
    headers: HeaderMap,
    RawQuery(query): RawQuery,
) -> Response {
    // Only a browser that started a sign-in carries its login cookie.
    let binding = state
        .web
        .as_ref()
        .and_then(|web| web::cookie_value(&headers, &web.login_cookie));
    // Only a signed-in browser carries a session; a grant consent must be finished by it.
    let session = state
        .web
        .as_ref()
        .and_then(|web| web::cookie_value(&headers, &web.session_cookie));
    let mut response = finish_callback(
        &state,
        binding.as_deref(),
        session.as_deref(),
        query.as_deref(),
    )
    .await;
    if let (Some(web), Some(_)) = (&state.web, &binding) {
        // The login cookie is good for one attempt, whatever the outcome.
        web::append_cookie(&mut response, &web.clear_login_cookie());
    }
    response
}

/// The grant half of the callback: the state belongs to a permission consent, never to a login.
/// Whatever happens, the state is spent (by `complete` or `cancel`) and login state is untouched.
async fn finish_grant_callback(
    state: &CallbackState,
    grants: &Arc<dyn GrantCallback>,
    session: Option<&str>,
    oauth_state: &str,
    code: Option<&str>,
) -> Response {
    const HEADING: &str = "Permission request failed";
    let (true, Some(code)) = (state.web.is_some(), code) else {
        grants.cancel(oauth_state).await;
        return page(
            StatusCode::BAD_REQUEST,
            HEADING,
            &escape("The permission request did not complete. Go back to the app to start again."),
        );
    };
    // A session that is not live counts as signed out; grants then refuses the request.
    let workspace = match session {
        Some(token) => state.service.session_actor(token).await.ok(),
        None => None,
    };
    match grants.complete(oauth_state, code, workspace.as_ref()).await {
        Ok(_) => {
            let mut response = Redirect::to("/app/").into_response();
            web::private_headers(&mut response);
            response
        }
        Err(GrantError::Rejected(message)) => {
            page(StatusCode::BAD_REQUEST, HEADING, &escape(message))
        }
        Err(GrantError::NotFound) => page(
            StatusCode::BAD_REQUEST,
            HEADING,
            &escape(
                "This permission link has expired or was already used. Start again from the app.",
            ),
        ),
        Err(GrantError::Unavailable) => page(
            StatusCode::SERVICE_UNAVAILABLE,
            HEADING,
            &escape("Permissions are unavailable right now. Try again in a few minutes."),
        ),
    }
}

async fn finish_callback(
    state: &CallbackState,
    binding: Option<&str>,
    session: Option<&str>,
    query: Option<&str>,
) -> Response {
    let browser = binding.is_some();
    let service = &state.service;
    let mut code = None;
    let mut oauth_state = None;
    let mut error = false;
    for (key, value) in url::form_urlencoded::parse(query.unwrap_or("").as_bytes()) {
        match key.as_ref() {
            "code" => code = Some(value.into_owned()),
            "state" => oauth_state = Some(value.into_owned()),
            "error" => error = true,
            _ => {}
        }
    }
    let Some(oauth_state) = oauth_state else {
        return failure_for(&AccountsError::InvalidOrExpiredLogin, browser);
    };
    if let Some(grants) = service
        .grant_callback()
        .filter(|grants| grants.owns_state(&oauth_state))
    {
        let code = code.as_deref().filter(|c| !c.is_empty()).filter(|_| !error);
        return finish_grant_callback(state, grants, session, &oauth_state, code).await;
    }
    // The user cancelled at EVE, or EVE refused: burn the state so the link cannot be reused.
    let (true, Some(code)) = (!error, code.filter(|c| !c.is_empty())) else {
        service.cancel_login(&oauth_state).await;
        let message = match (browser, error) {
            (true, true) => "The sign-in was cancelled. Go back to the app to try again.",
            (true, false) => "The sign-in did not complete. Go back to the app to start again.",
            (false, true) => "The login was cancelled. Run /eve-login in Discord to try again.",
            (false, false) => {
                "The login did not complete. Run /eve-login in Discord to start again."
            }
        };
        return page(StatusCode::BAD_REQUEST, "Login failed", &escape(message));
    };
    let outcome = if state.web.is_some() {
        service
            .complete_callback(&oauth_state, &code, binding)
            .await
    } else {
        service
            .complete_login(&oauth_state, &code)
            .await
            .map(CallbackOutcome::Linked)
    };
    match (outcome, &state.web) {
        (Ok(CallbackOutcome::Linked(outcome)), _) => {
            tracing::info!(newly_linked = outcome.newly_linked, "eve character linked");
            page(
                StatusCode::OK,
                "EVE character linked",
                &format!(
                    "<strong>{}</strong> is now linked to Discord account {}. You can close this \
                     page and return to Discord. Run /eve-profile to see your account.",
                    escape(&outcome.name),
                    outcome.user.get()
                ),
            )
        }
        (Ok(CallbackOutcome::SignedIn(session)), Some(web)) => {
            tracing::info!(outcome = ?session.outcome, "browser signed in");
            web.signed_in(&session, service.session_ttl())
        }
        // A browser sign-in cannot complete without web settings; `complete_login` never
        // returns it, so this arm is unreachable by construction and fails closed.
        (Ok(CallbackOutcome::SignedIn(_)), None) => failure(&AccountsError::InvalidOrExpiredLogin),
        (Err(e), _) => {
            tracing::warn!(category = ?e.category(), "login callback failed");
            failure_for(&e, browser)
        }
    }
}

/// The routes of the accounts module: the OAuth callback at `path` (the path of the registered
/// redirect URI) and, when `web` is given, the browser sign-in and `/api/v1` routes (ADR 0028).
/// Without `web` nothing of the browser API exists, not even a 404 page of its own.
pub fn callback_router(
    service: Arc<AccountsService>,
    path: &str,
    web: Option<WebSettings>,
) -> Router {
    let web = web.map(Arc::new);
    let callback = Router::new()
        .route(path, get(callback))
        .with_state(CallbackState {
            service: service.clone(),
            web: web.clone(),
        });
    match web {
        Some(settings) => callback.merge(web::routes(service, settings)),
        None => callback,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testkit::*;
    use crate::{AccountStore, AccountsError};
    use axum::body::Body;
    use axum::http::{Request, StatusCode};
    use http_body_util::BodyExt;
    use kernel::{DiscordUserId, ErrorCategory, OneTimeStore};
    use std::time::Duration;
    use tower::ServiceExt;

    const PATH: &str = "/auth/callback";

    async fn get(app: &axum::Router, uri: &str) -> (StatusCode, axum::http::HeaderMap, String) {
        let res = app
            .clone()
            .oneshot(Request::get(uri).body(Body::empty()).unwrap())
            .await
            .unwrap();
        let (parts, body) = res.into_parts();
        let bytes = body.collect().await.unwrap().to_bytes();
        (
            parts.status,
            parts.headers,
            String::from_utf8(bytes.to_vec()).unwrap(),
        )
    }

    fn state_of(url: &url::Url) -> String {
        url.query_pairs()
            .find(|(k, _)| k == "state")
            .unwrap()
            .1
            .into_owned()
    }

    async fn app() -> (axum::Router, Harness) {
        let h = harness().await;
        (callback_router(h.svc.clone(), PATH, None), h)
    }

    /// Begins a login for Discord user 42.
    async fn callback_begin(h: &Harness) -> url::Url {
        h.svc.begin_login(DiscordUserId::new(42)).await.unwrap()
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn missing_state_is_400_and_never_calls_identity() {
        let (app, h) = app().await;
        let (status, _, _) = get(&app, "/auth/callback?code=abc").await;
        assert_eq!(status, StatusCode::BAD_REQUEST);
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn unknown_state_is_400() {
        let (app, h) = app().await;
        let (status, _, _) = get(&app, "/auth/callback?code=abc&state=unknown").await;
        assert_eq!(status, StatusCode::BAD_REQUEST);
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn replayed_callback_second_time_is_400() {
        let (app, h) = app().await;
        let state = state_of(&callback_begin(&h).await);
        let uri = format!("/auth/callback?code=abc&state={state}");
        assert_eq!(get(&app, &uri).await.0, StatusCode::OK);
        assert_eq!(get(&app, &uri).await.0, StatusCode::BAD_REQUEST);
        assert_eq!(h.identity.calls(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn missing_code_is_400_and_burns_the_state() {
        let (app, h) = app().await;
        let state = state_of(&callback_begin(&h).await);
        let (status, _, _) = get(&app, &format!("/auth/callback?state={state}")).await;
        assert_eq!(status, StatusCode::BAD_REQUEST);
        assert!(h.one_time.entries.lock().unwrap().is_empty());
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn state_longer_than_128_bytes_is_400_without_touching_the_store() {
        let (app, h) = app().await;
        let long = "a".repeat(129);
        h.one_time
            .put(&format!("login:{long}"), "{}", Duration::from_secs(5))
            .await
            .unwrap();
        let (status, _, _) = get(&app, &format!("/auth/callback?code=c&state={long}")).await;
        assert_eq!(status, StatusCode::BAD_REQUEST);
        assert_eq!(h.one_time.entries.lock().unwrap().len(), 1);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn access_denied_from_eve_is_400_and_consumes_state() {
        let (app, h) = app().await;
        let state = state_of(&callback_begin(&h).await);
        let (status, _, body) = get(
            &app,
            &format!(
                "/auth/callback?error=access_denied&error_description=secret-text&state={state}"
            ),
        )
        .await;
        assert_eq!(status, StatusCode::BAD_REQUEST);
        assert!(h.one_time.entries.lock().unwrap().is_empty());
        assert!(!body.contains("access_denied") && !body.contains("secret-text"));
        assert_eq!(h.identity.calls(), 0);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn success_links_and_shows_name_escaped() {
        let (app, h) = app().await;
        h.identity.set(Ok(crate::IdentityClaim {
            character_id: kernel::EveCharacterId::new(77),
            name: "<script>x</script>".into(),
            owner_hash: None,
        }));
        let state = state_of(&callback_begin(&h).await);
        let (status, _, body) = get(&app, &format!("/auth/callback?code=c&state={state}")).await;
        assert_eq!(status, StatusCode::OK);
        assert!(body.contains("&lt;script&gt;x&lt;/script&gt;"));
        assert!(!body.contains("<script>"));
        assert!(
            body.contains("is now linked to Discord account 42."),
            "page names the Discord account being linked"
        );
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
    async fn identity_failures_map_to_status_and_hide_details() {
        let cases = [
            (
                AccountsError::Identity(ErrorCategory::TransientInfra),
                StatusCode::BAD_GATEWAY,
            ),
            (
                AccountsError::Identity(ErrorCategory::UpstreamProtocol),
                StatusCode::BAD_GATEWAY,
            ),
            (
                AccountsError::Identity(ErrorCategory::Authentication),
                StatusCode::BAD_REQUEST,
            ),
            (
                AccountsError::CharacterOwnedByAnotherUser,
                StatusCode::CONFLICT,
            ),
        ];
        for (error, expected) in cases {
            let (app, h) = app().await;
            h.identity.set(Err(error.clone()));
            let state = state_of(&callback_begin(&h).await);
            let (status, _, body) =
                get(&app, &format!("/auth/callback?code=c&state={state}")).await;
            assert_eq!(status, expected, "{error:?}");
            assert!(
                body.contains(&error.user_message().replace('\'', "&#39;")),
                "{body}"
            );
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn security_headers_present_on_every_response() {
        let (app, h) = app().await;
        let state = state_of(&callback_begin(&h).await);
        for uri in [
            "/auth/callback".to_owned(),
            "/auth/callback?code=c&state=nope".to_owned(),
            format!("/auth/callback?code=c&state={state}"),
        ] {
            let (_, headers, _) = get(&app, &uri).await;
            assert!(headers["content-type"]
                .to_str()
                .unwrap()
                .starts_with("text/html; charset=utf-8"));
            assert_eq!(headers["cache-control"], "no-store");
            assert_eq!(headers["referrer-policy"], "no-referrer");
            assert!(headers["content-security-policy"]
                .to_str()
                .unwrap()
                .contains("default-src 'none'"));
            assert_eq!(headers["x-content-type-options"], "nosniff");
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn response_never_contains_code_state_or_secret() {
        let (app, h) = app().await;
        let state = state_of(&callback_begin(&h).await);
        let (_, _, ok) = get(
            &app,
            &format!("/auth/callback?code=CODE-VALUE-123&state={state}"),
        )
        .await;
        let (_, _, bad) = get(
            &app,
            "/auth/callback?code=CODE-VALUE-123&state=STATE-VALUE-456",
        )
        .await;
        for body in [ok, bad] {
            assert!(
                !body.contains("CODE-VALUE-123")
                    && !body.contains("STATE-VALUE-456")
                    && !body.contains(&state)
            );
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn callback_path_follows_the_configured_path() {
        let h = harness().await;
        let app = callback_router(h.svc.clone(), "/custom/return", None);
        assert_eq!(
            get(&app, "/custom/return?code=c&state=x").await.0,
            StatusCode::BAD_REQUEST
        );
        assert_eq!(
            get(&app, "/auth/callback?code=c&state=x").await.0,
            StatusCode::NOT_FOUND
        );
    }
}

#[cfg(test)]
mod finance_web_tests;
#[cfg(test)]
mod grants_web_tests;
#[cfg(test)]
mod obligations_web_tests;
#[cfg(test)]
mod today_web_tests;
#[cfg(test)]
mod web_tests;
