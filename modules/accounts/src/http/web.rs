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
use axum::routing::{any, delete, get, post, put};
use axum::{middleware, Json, Router};
use kernel::{
    EveCharacterId, GrantError, GrantId, GrantStatus, LocationClass, ManualLine, StockError,
    StockOverview, StockSource, SyncState, TypeId, UnixMillis, WorkspaceId,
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
pub(super) struct WebState {
    pub(super) service: Arc<AccountsService>,
    pub(super) settings: Arc<WebSettings>,
}

pub(super) fn api_error(status: StatusCode, code: &'static str) -> Response {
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
        "modules": {
            "grants": service.grants().is_some(),
            "inventory": service.stock().is_some(),
            "contracts": service.obligations().is_some(),
            "logistics": service.trips().is_some(),
            "finance": service.finance().is_some(),
            "today": service.today().is_some(),
            "industry": service.industry().is_some(),
            "colonies": service.colonies().is_some(),
            "planning": service.planning().is_some(),
        },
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

pub(super) async fn api_not_found() -> Response {
    api_error(StatusCode::NOT_FOUND, "not_found")
}

/// The token and workspace of the signed-in browser, or the response to send instead.
pub(super) async fn session_of(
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

// ---- stock (P03) ----------------------------------------------------------------------------

fn stock_failure(error: &StockError) -> Response {
    match error {
        StockError::NotFound => api_error(StatusCode::NOT_FOUND, "not_found"),
        StockError::Conflict => api_error(StatusCode::CONFLICT, "conflict"),
        // The text is one of the fixed, user-safe sentences of the inventory module.
        StockError::Invalid(message) => (
            StatusCode::BAD_REQUEST,
            Json(json!({ "error": "rejected", "message": message })),
        )
            .into_response(),
        StockError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
    }
}

/// Origin, session and anti-forgery checks of a state-changing request, in that order. The
/// workspace comes from the session, never from the request.
pub(super) async fn mutation_actor(
    state: &WebState,
    headers: &HeaderMap,
) -> Result<WorkspaceId, Response> {
    if !origin_ok(state, headers) {
        return Err(api_error(StatusCode::FORBIDDEN, "forbidden"));
    }
    let (token, actor) = session_of(state, headers).await?;
    if !csrf_ok(state, headers, &token) {
        return Err(api_error(StatusCode::FORBIDDEN, "forbidden"));
    }
    Ok(actor)
}

fn manual_json(line: &ManualLine) -> serde_json::Value {
    json!({
        "id": line.stock_id,
        "location_id": line.location_id.to_string(),
        "location_label": line.location_label,
        "type_id": line.type_id.get(),
        "type_name": line.type_name,
        "quantity": line.quantity,
        "author": line.author,
        "updated_at_unix_ms": line.updated_at.as_i64().to_string(),
        "version": line.version,
    })
}

fn overview_json(o: &StockOverview) -> serde_json::Value {
    let lines: Vec<_> = o
        .lines
        .iter()
        .map(|l| {
            let (source, character) = match l.source {
                StockSource::Character(c) => ("character", Some(c.get().to_string())),
                StockSource::Manual => ("manual", None),
            };
            json!({
                "source": source,
                "character_id": character,
                "location_id": l.location_id.to_string(),
                "location_class": match l.location_class {
                    LocationClass::Station => "station",
                    LocationClass::SolarSystem => "solar_system",
                    LocationClass::Other => "other",
                    LocationClass::Missing => "missing",
                },
                "location_label": l.location_label,
                "has_alias": l.has_alias,
                "type_id": l.type_id.get(),
                "type_name": l.type_name,
                "eligible": l.eligible,
                "assembled": l.assembled,
                "fitted": l.fitted,
                "hold": l.hold,
                "non_transferable": l.non_transferable,
                "unresolved": l.unresolved,
                "reserved": l.reserved,
                "available": l.available,
                "deficit": l.deficit,
                "floor": l.floor,
                "eligible_change": l.eligible_change,
                "eligible_volume_micro_m3": l.eligible_volume_micro_m3.map(|v| v.to_string()),
            })
        })
        .collect();
    let snapshots: Vec<_> = o
        .snapshots
        .iter()
        .map(|s| {
            json!({
                "character_id": s.character_id.get().to_string(),
                "committed_at_unix_ms": s.committed_at.as_i64().to_string(),
                "observed_at_unix_ms": unix_ms(s.observed_at),
                "skipped_invalid": s.skipped_invalid,
            })
        })
        .collect();
    let floors: Vec<_> = o
        .floors
        .iter()
        .map(|f| json!({ "type_id": f.type_id.get(), "type_name": f.type_name, "quantity": f.quantity }))
        .collect();
    json!({
        "lines": lines,
        "snapshots": snapshots,
        "manual": o.manual.iter().map(manual_json).collect::<Vec<_>>(),
        "floors": floors,
        "reservations_enabled": o.reservations_enabled,
    })
}

/// Stock ids are 32 lowercase hex characters; anything else cannot exist.
fn stock_id_ok(raw: &str) -> bool {
    raw.len() == 32
        && raw
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

async fn stock_overview(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(console) = state.service.stock() else {
        return api_not_found().await;
    };
    let (_, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    match console.overview(&actor).await {
        Ok(overview) => Json(overview_json(&overview)).into_response(),
        Err(error) => stock_failure(&error),
    }
}

#[derive(Deserialize)]
struct AddManual {
    location_id: String,
    type_id: u32,
    quantity: u64,
}

async fn stock_manual_add(
    State(state): State<WebState>,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.stock() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let parsed = serde_json::from_slice::<AddManual>(&body)
        .ok()
        .and_then(|r| Some((r.location_id.parse::<u64>().ok()?, r.type_id, r.quantity)));
    let Some((location, type_id, quantity)) = parsed else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console
        .add_manual(&actor, location, TypeId::new(type_id), quantity)
        .await
    {
        Ok(line) => Json(manual_json(&line)).into_response(),
        Err(error) => stock_failure(&error),
    }
}

#[derive(Deserialize)]
struct UpdateManual {
    quantity: u64,
    version: u64,
}

async fn stock_manual_update(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.stock() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    if !stock_id_ok(&id) {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    }
    let Ok(request) = serde_json::from_slice::<UpdateManual>(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console
        .update_manual(&actor, &id, request.quantity, request.version)
        .await
    {
        Ok(line) => Json(manual_json(&line)).into_response(),
        Err(error) => stock_failure(&error),
    }
}

async fn stock_manual_delete(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    RawQuery(query): RawQuery,
) -> Response {
    let Some(console) = state.service.stock() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    if !stock_id_ok(&id) {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    }
    let version = query.as_deref().and_then(|q| {
        url::form_urlencoded::parse(q.as_bytes())
            .find(|(k, _)| k == "version")
            .and_then(|(_, v)| v.parse::<u64>().ok())
    });
    let Some(version) = version else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.delete_manual(&actor, &id, version).await {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => stock_failure(&error),
    }
}

#[derive(Deserialize)]
struct AliasBody {
    alias: String,
}

async fn stock_alias_set(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(location): Path<String>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.stock() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Ok(location) = location.parse::<u64>() else {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    };
    let Ok(request) = serde_json::from_slice::<AliasBody>(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.set_alias(&actor, location, &request.alias).await {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => stock_failure(&error),
    }
}

async fn stock_alias_clear(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(location): Path<String>,
) -> Response {
    let Some(console) = state.service.stock() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Ok(location) = location.parse::<u64>() else {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    };
    match console.clear_alias(&actor, location).await {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => stock_failure(&error),
    }
}

#[derive(Deserialize)]
struct FloorBody {
    quantity: u64,
}

async fn stock_floor_set(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(type_id): Path<String>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.stock() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Ok(type_id) = type_id.parse::<u32>() else {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    };
    let Ok(request) = serde_json::from_slice::<FloorBody>(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console
        .set_floor(&actor, TypeId::new(type_id), request.quantity)
        .await
    {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => stock_failure(&error),
    }
}

async fn stock_floor_clear(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(type_id): Path<String>,
) -> Response {
    let Some(console) = state.service.stock() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Ok(type_id) = type_id.parse::<u32>() else {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    };
    match console.set_floor(&actor, TypeId::new(type_id), 0).await {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => stock_failure(&error),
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
        .route("/api/v1/stock", get(stock_overview))
        .route("/api/v1/stock/manual", post(stock_manual_add))
        .route(
            "/api/v1/stock/manual/{id}",
            put(stock_manual_update).delete(stock_manual_delete),
        )
        .route(
            "/api/v1/stock/aliases/{location_id}",
            put(stock_alias_set).delete(stock_alias_clear),
        )
        .route(
            "/api/v1/stock/floors/{type_id}",
            put(stock_floor_set).delete(stock_floor_clear),
        )
        .merge(super::obligations::routes())
        .merge(super::trips::routes())
        .merge(super::finance::routes())
        .merge(super::today::routes())
        .merge(super::pages::routes())
        .route("/api/{*rest}", any(api_not_found))
        .layer(middleware::map_response(
            |mut response: Response| async move {
                private_headers(&mut response);
                response
            },
        ))
        .with_state(WebState { service, settings })
}
