//! The browser API (ADR 0028): sign-in start, `/api/v1/me`, sign-out and the `/api` fallback.
//! Every reply is `no-store`; the session cookie is the only credential; state-changing requests
//! also need the configured origin and the session's anti-forgery token.

use std::net::{IpAddr, SocketAddr};
use std::sync::Arc;
use std::time::Duration;

use axum::body::Bytes;
use axum::extract::{ConnectInfo, Path, RawQuery, Request, State};
use axum::http::{header, HeaderMap, HeaderName, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Redirect, Response};
use axum::routing::{any, delete, get, post};
use axum::{middleware, Json, Router};
use kernel::{
    EveCharacterId, GrantError, GrantId, GrantStatus, SyncState, UnixMillis, WorkspaceId,
};
use serde::Deserialize;
use serde_json::json;
use url::Url;

use super::failure;
use crate::client_address::{client_address, TrustedProxies};
use crate::{AccountsError, AccountsService, DeliveryFailureCode, DeliveryState, WebSession};

const CSRF_HEADER: &str = "x-csrf-token";

/// How the browser routes behave for one deployment.
#[derive(Debug, Clone)]
pub struct WebSettings {
    /// `scheme://host[:port]` of the public address; the only `Origin` a sign-out accepts.
    origin: String,
    /// Cookies are `Secure` and use the `__Host-` prefix over https. Plain http is for local
    /// development only; configuration rejects it in production.
    secure: bool,
    pub(super) session_cookie: String,
    pub(super) login_cookie: String,
    /// Proxies whose `X-Forwarded-For` is believed when counting sign-in starts. Empty by
    /// default: the connection's own address is used.
    trusted_proxies: TrustedProxies,
}

impl WebSettings {
    #[must_use]
    pub fn from_public_url(public_base_url: &Url) -> Self {
        let secure = public_base_url.scheme() == "https";
        let prefix = if secure { "__Host-" } else { "" };
        Self {
            origin: public_base_url.origin().ascii_serialization(),
            secure,
            session_cookie: format!("{prefix}eve_session"),
            login_cookie: format!("{prefix}eve_login"),
            trusted_proxies: TrustedProxies::default(),
        }
    }

    /// Believes `X-Forwarded-For` from these proxies when it names the client of a sign-in
    /// start. Only for counting; the address never identifies or authorizes anyone.
    #[must_use]
    pub fn with_trusted_proxies(mut self, trusted: TrustedProxies) -> Self {
        self.trusted_proxies = trusted;
        self
    }

    fn cookie(&self, name: &str, value: &str, max_age: Duration) -> String {
        let secure = if self.secure { "; Secure" } else { "" };
        format!(
            "{name}={value}; Path=/; Max-Age={}; HttpOnly; SameSite=Lax{secure}",
            max_age.as_secs()
        )
    }

    fn clear(&self, name: &str) -> String {
        self.cookie(name, "", Duration::ZERO)
    }

    pub(super) fn clear_login_cookie(&self) -> String {
        self.clear(&self.login_cookie)
    }

    /// The response to a finished browser sign-in: the session cookie and a redirect to the
    /// app. Nothing secret is in the body or the redirect target.
    pub(super) fn signed_in(&self, session: &WebSession, ttl: Duration) -> Response {
        use secrecy::ExposeSecret;
        let mut response = Redirect::to(&session.return_to).into_response();
        private_headers(&mut response);
        append_cookie(
            &mut response,
            &self.cookie(&self.session_cookie, session.token.expose_secret(), ttl),
        );
        response
    }
}

/// The value of the named cookie, from any `Cookie` header, if present and not empty.
pub(super) fn cookie_value(headers: &HeaderMap, name: &str) -> Option<String> {
    headers
        .get_all(header::COOKIE)
        .iter()
        .filter_map(|value| value.to_str().ok())
        .flat_map(|line| line.split(';'))
        .filter_map(|part| part.trim().split_once('='))
        .find(|(cookie, value)| *cookie == name && !value.is_empty())
        .map(|(_, value)| value.to_owned())
}

pub(super) fn append_cookie(response: &mut Response, cookie: &str) {
    // Token characters are URL-safe, so this only fails for a bug; the cookie is then dropped
    // rather than the response.
    if let Ok(value) = HeaderValue::from_str(cookie) {
        response.headers_mut().append(header::SET_COOKIE, value);
    } else {
        tracing::error!("a cookie could not be encoded as a header");
    }
}

pub(super) fn private_headers(response: &mut Response) {
    let headers = response.headers_mut();
    headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    headers.insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    headers.insert(
        header::REFERRER_POLICY,
        HeaderValue::from_static("no-referrer"),
    );
}

#[derive(Clone)]
struct WebState {
    service: Arc<AccountsService>,
    settings: Arc<WebSettings>,
}

fn api_error(status: StatusCode, code: &'static str) -> Response {
    (status, Json(json!({ "error": code }))).into_response()
}

fn unauthenticated(state: &WebState, had_cookie: bool) -> Response {
    let mut response = api_error(StatusCode::UNAUTHORIZED, "unauthenticated");
    if had_cookie {
        append_cookie(
            &mut response,
            &state.settings.clear(&state.settings.session_cookie),
        );
    }
    response
}

/// Maps a failure to its stable code. A store failure is `unavailable` (the caller keeps its
/// cookie and can retry); everything else that reaches here means the session is not usable.
fn session_failure(state: &WebState, error: &AccountsError, had_cookie: bool) -> Response {
    match error {
        AccountsError::Store(_) => {
            tracing::warn!(category = ?error.category(), "browser request failed on storage");
            api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable")
        }
        _ => unauthenticated(state, had_cookie),
    }
}

/// The address a request came from, for rate limits only; `None` when the server did not record
/// the connection (tests that call the router directly).
fn client_of(state: &WebState, request: &Request) -> Option<IpAddr> {
    let peer = request
        .extensions()
        .get::<ConnectInfo<SocketAddr>>()?
        .0
        .ip();
    // Several header lines count as one comma-separated list (RFC 9110, section 5.3).
    let forwarded = request
        .headers()
        .get_all("x-forwarded-for")
        .iter()
        .filter_map(|value| value.to_str().ok())
        .collect::<Vec<_>>()
        .join(",");
    Some(client_address(
        peer,
        Some(forwarded.as_str()).filter(|h| !h.is_empty()),
        &state.settings.trusted_proxies,
    ))
}

async fn login(
    State(state): State<WebState>,
    RawQuery(query): RawQuery,
    request: Request,
) -> Response {
    let client = client_of(&state, &request);
    let return_to = url::form_urlencoded::parse(query.unwrap_or_default().as_bytes())
        .find(|(key, _)| key == "return")
        .map(|(_, value)| value.into_owned());
    match state
        .service
        .begin_web_login_from(client, return_to.as_deref())
        .await
    {
        Ok(start) => {
            use secrecy::ExposeSecret;
            let mut response = Redirect::to(start.url.as_str()).into_response();
            private_headers(&mut response);
            append_cookie(
                &mut response,
                &state.settings.cookie(
                    &state.settings.login_cookie,
                    start.binding.expose_secret(),
                    state.service.login_ttl(),
                ),
            );
            response
        }
        Err(error) => {
            tracing::warn!(category = ?error.category(), "browser sign-in could not start");
            failure(&error)
        }
    }
}

async fn me(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(token) = cookie_value(&headers, &state.settings.session_cookie) else {
        return unauthenticated(&state, false);
    };
    let service = &state.service;
    let actor = match service.session_actor(&token).await {
        Ok(actor) => actor,
        Err(error) => return session_failure(&state, &error, true),
    };
    let view = match service.workspace_view(&actor, &actor).await {
        Ok(view) => view,
        Err(error) => return session_failure(&state, &error, true),
    };
    let characters: Vec<_> = view
        .characters
        .iter()
        .map(|c| {
            json!({
                "id": c.character_id.get().to_string(),
                "name": c.name,
                "primary": c.is_primary,
            })
        })
        .collect();
    Json(json!({
        "workspace": {
            "id": view.id.as_str(),
            "created_at_unix_ms": view.created_at.as_i64().to_string(),
        },
        "characters": characters,
        "discord_connected": view.discord_user.is_some(),
        "csrf_token": service.csrf_token(&token),
    }))
    .into_response()
}

async fn dashboard(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(token) = cookie_value(&headers, &state.settings.session_cookie) else {
        return unauthenticated(&state, false);
    };
    let service = &state.service;
    let actor = match service.session_actor(&token).await {
        Ok(actor) => actor,
        Err(error) => return session_failure(&state, &error, true),
    };
    let view = match service.dashboard(&actor, &actor).await {
        Ok(view) => view,
        Err(error) => return session_failure(&state, &error, true),
    };
    let discord = view.discord.map(|d| {
        let (delivery, reason) = match d.delivery {
            DeliveryState::Unknown => ("unknown", None),
            DeliveryState::Ok => ("ok", None),
            DeliveryState::NeedsAttention(code) => (
                "needs_attention",
                Some(match code {
                    DeliveryFailureCode::AppUninstalled => "app_uninstalled",
                    DeliveryFailureCode::Blocked => "blocked",
                    DeliveryFailureCode::Other => "other",
                }),
            ),
        };
        json!({
            "consent_at_unix_ms": d.consent_at.map(|at| at.as_i64().to_string()),
            "delivery": delivery,
            "delivery_reason": reason,
            "active_alerts": d.active_alerts,
        })
    });
    Json(json!({ "discord": discord })).into_response()
}

async fn logout(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let forbidden = || api_error(StatusCode::FORBIDDEN, "forbidden");
    // The browser sends `Origin` on every cross-site POST; a request without it, or from
    // anywhere else, is refused before the session is looked at.
    let origin_ok = headers
        .get(header::ORIGIN)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|origin| origin == state.settings.origin);
    if !origin_ok {
        return forbidden();
    }
    let Some(token) = cookie_value(&headers, &state.settings.session_cookie) else {
        return unauthenticated(&state, false);
    };
    let csrf_ok = headers
        .get(HeaderName::from_static(CSRF_HEADER))
        .and_then(|v| v.to_str().ok())
        .is_some_and(|presented| state.service.csrf_matches(&token, presented));
    if !csrf_ok {
        return forbidden();
    }
    match state.service.end_session(&token).await {
        Ok(()) => {
            let mut response = StatusCode::NO_CONTENT.into_response();
            append_cookie(
                &mut response,
                &state.settings.clear(&state.settings.session_cookie),
            );
            response
        }
        Err(error) => session_failure(&state, &error, false),
    }
}

async fn api_not_found() -> Response {
    api_error(StatusCode::NOT_FOUND, "not_found")
}

/// The token and workspace of the signed-in browser, or the response to send instead.
async fn session_of(
    state: &WebState,
    headers: &HeaderMap,
) -> Result<(String, WorkspaceId), Response> {
    let Some(token) = cookie_value(headers, &state.settings.session_cookie) else {
        return Err(unauthenticated(state, false));
    };
    match state.service.session_actor(&token).await {
        Ok(actor) => Ok((token, actor)),
        Err(error) => Err(session_failure(state, &error, true)),
    }
}

/// The browser sends `Origin` on every cross-site POST or DELETE; one without it, or from
/// anywhere else, is refused before the session is looked at.
fn origin_ok(state: &WebState, headers: &HeaderMap) -> bool {
    headers
        .get(header::ORIGIN)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|origin| origin == state.settings.origin)
}

fn csrf_ok(state: &WebState, headers: &HeaderMap, token: &str) -> bool {
    headers
        .get(HeaderName::from_static(CSRF_HEADER))
        .and_then(|v| v.to_str().ok())
        .is_some_and(|presented| state.service.csrf_matches(token, presented))
}

fn grant_failure(error: &GrantError) -> Response {
    match error {
        GrantError::NotFound => api_error(StatusCode::NOT_FOUND, "not_found"),
        // The text is one of the fixed, user-safe sentences of the grants module.
        GrantError::Rejected(message) => (
            StatusCode::BAD_REQUEST,
            Json(json!({ "error": "rejected", "message": message })),
        )
            .into_response(),
        GrantError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
    }
}

fn unix_ms(at: Option<UnixMillis>) -> Option<String> {
    at.map(|at| at.as_i64().to_string())
}

async fn grants_list(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(console) = state.service.grants() else {
        return api_not_found().await;
    };
    let (_, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    let grants = match console.list(&actor).await {
        Ok(grants) => grants,
        Err(error) => return grant_failure(&error),
    };
    let offers: Vec<_> = console
        .offers()
        .iter()
        .map(|o| json!({ "id": o.id, "scopes": o.scopes }))
        .collect();
    let grants: Vec<_> = grants
        .iter()
        .map(|g| {
            let sources: Vec<_> = g
                .sources
                .iter()
                .map(|s| {
                    json!({
                        "source": s.source,
                        "last_complete_at_unix_ms": unix_ms(s.last_complete_at),
                        "next_eligible_at_unix_ms": unix_ms(s.next_eligible_at),
                        "state": match s.state {
                            SyncState::Ok => "ok",
                            SyncState::Stale => "stale",
                            SyncState::RateLimited => "rate_limited",
                            SyncState::ReauthRequired => "reauth_required",
                            SyncState::UpstreamError => "upstream_error",
                        },
                    })
                })
                .collect();
            json!({
                "id": g.grant_id.as_str(),
                "character_id": g.character_id.get().to_string(),
                "scopes": g.scopes,
                "features": g.features,
                "status": match g.status {
                    GrantStatus::Active => "active",
                    GrantStatus::NeedsReauth => "needs_reauth",
                },
                "sources": sources,
            })
        })
        .collect();
    Json(json!({ "offers": offers, "grants": grants })).into_response()
}

#[derive(Deserialize)]
struct StartGrant {
    character_id: String,
    features: Vec<String>,
}

async fn grants_start(State(state): State<WebState>, headers: HeaderMap, body: Bytes) -> Response {
    let Some(console) = state.service.grants() else {
        return api_not_found().await;
    };
    if !origin_ok(&state, &headers) {
        return api_error(StatusCode::FORBIDDEN, "forbidden");
    }
    let (token, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    if !csrf_ok(&state, &headers, &token) {
        return api_error(StatusCode::FORBIDDEN, "forbidden");
    }
    let parsed = serde_json::from_slice::<StartGrant>(&body)
        .ok()
        .and_then(|request| {
            let character = request.character_id.parse::<u64>().ok()?;
            Some((EveCharacterId::new(character), request.features))
        });
    let Some((character, features)) = parsed else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.start_consent(&actor, character, features).await {
        Ok(url) => Json(json!({ "authorize_url": url.as_str() })).into_response(),
        Err(error) => grant_failure(&error),
    }
}

async fn grants_delete(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(raw): Path<String>,
) -> Response {
    let Some(console) = state.service.grants() else {
        return api_not_found().await;
    };
    if !origin_ok(&state, &headers) {
        return api_error(StatusCode::FORBIDDEN, "forbidden");
    }
    let (token, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    if !csrf_ok(&state, &headers, &token) {
        return api_error(StatusCode::FORBIDDEN, "forbidden");
    }
    // A malformed id is the same answer as someone else's grant.
    let Ok(grant) = raw.parse::<GrantId>() else {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    };
    match console.disconnect(&actor, &grant).await {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => grant_failure(&error),
    }
}

/// The browser routes. Every response, errors and fallbacks included, is private.
pub(super) fn routes(service: Arc<AccountsService>, settings: Arc<WebSettings>) -> Router {
    Router::new()
        .route("/api/v1/session/login", get(login))
        .route("/api/v1/session/logout", post(logout))
        .route("/api/v1/me", get(me))
        .route("/api/v1/dashboard", get(dashboard))
        .route("/api/v1/grants", get(grants_list).post(grants_start))
        .route("/api/v1/grants/{grant_id}", delete(grants_delete))
        .route("/api/{*rest}", any(api_not_found))
        .layer(middleware::map_response(
            |mut response: Response| async move {
                private_headers(&mut response);
                response
            },
        ))
        .with_state(WebState { service, settings })
}
