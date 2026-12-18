//! The browser API (ADR 0028): sign-in start, `/api/v1/me`, sign-out and the `/api` fallback.
//! Every reply is `no-store`; the session cookie is the only credential; state-changing requests
//! also need the configured origin and the session's anti-forgery token.

use std::sync::Arc;
use std::time::Duration;

use axum::extract::{RawQuery, State};
use axum::http::{header, HeaderMap, HeaderName, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Redirect, Response};
use axum::routing::{any, get, post};
use axum::{middleware, Json, Router};
use serde_json::json;
use url::Url;

use super::failure;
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
        }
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

async fn login(State(state): State<WebState>, RawQuery(query): RawQuery) -> Response {
    let return_to = url::form_urlencoded::parse(query.unwrap_or_default().as_bytes())
        .find(|(key, _)| key == "return")
        .map(|(_, value)| value.into_owned());
    match state.service.begin_web_login(return_to.as_deref()).await {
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

/// The browser routes. Every response, errors and fallbacks included, is private.
pub(super) fn routes(service: Arc<AccountsService>, settings: Arc<WebSettings>) -> Router {
    Router::new()
        .route("/api/v1/session/login", get(login))
        .route("/api/v1/session/logout", post(logout))
        .route("/api/v1/me", get(me))
        .route("/api/v1/dashboard", get(dashboard))
        .route("/api/{*rest}", any(api_not_found))
        .layer(middleware::map_response(
            |mut response: Response| async move {
                private_headers(&mut response);
                response
            },
        ))
        .with_state(WebState { service, settings })
}
