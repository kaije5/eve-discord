//! The Today routes (L02, ADR 0038): `/api/v1/today` and its snoozes. The workspace is the
//! session's, never the request's. A snooze key only names an item; the console answers
//! `NotFound` for a key that is not a current item of the workspace.

use axum::extract::{Path, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, put};
use axum::{Json, Router};
use kernel::{AttentionItem, Band, SourceState, TodayError};
use serde_json::json;

use super::web::{api_error, api_not_found, mutation_actor, session_of, WebState};

/// Longest key a snooze may name (matches the table's check).
const MAX_KEY: usize = 200;

fn failure(error: TodayError) -> Response {
    match error {
        TodayError::NotFound => api_error(StatusCode::NOT_FOUND, "not_found"),
        TodayError::TooMany => api_error(StatusCode::CONFLICT, "too_many"),
        TodayError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
    }
}

fn band(b: Band) -> &'static str {
    match b {
        Band::NeedsNow => "needs_now",
        Band::Blocked => "blocked",
        Band::WorthALook => "worth_a_look",
    }
}

fn item_json(i: &AttentionItem) -> serde_json::Value {
    json!({
        "key": i.key,
        "source": i.source,
        "band": band(i.band),
        "due_unix_ms": i.due.map(|d| d.as_i64().to_string()),
        "title": i.title,
        "detail": i.detail,
        "link": i.link,
        "observed_at_unix_ms": i.observed_at.map(|d| d.as_i64().to_string()),
    })
}

async fn overview(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(console) = state.service.today() else {
        return api_not_found().await;
    };
    let (_, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    match console.overview(&actor).await {
        Ok(view) => Json(json!({
            "items": view.items.iter().map(item_json).collect::<Vec<_>>(),
            "snoozed": view.snoozed.iter().map(item_json).collect::<Vec<_>>(),
            "sources": view.sources.iter().map(|s| json!({
                "module": s.module,
                "state": match s.state {
                    SourceState::Ok => "ok",
                    SourceState::Unavailable => "unavailable",
                },
            })).collect::<Vec<_>>(),
        }))
        .into_response(),
        Err(error) => failure(error),
    }
}

async fn snooze(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(key): Path<String>,
) -> Response {
    let Some(console) = state.service.today() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    if key.is_empty() || key.len() > MAX_KEY {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    }
    match console.snooze(&actor, &key).await {
        Ok(()) => Json(json!({})).into_response(),
        Err(error) => failure(error),
    }
}

async fn unsnooze(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(key): Path<String>,
) -> Response {
    let Some(console) = state.service.today() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    if key.is_empty() || key.len() > MAX_KEY {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    }
    match console.unsnooze(&actor, &key).await {
        Ok(()) => Json(json!({})).into_response(),
        Err(error) => failure(error),
    }
}

pub(super) fn routes() -> Router<WebState> {
    Router::new()
        .route("/api/v1/today", get(overview))
        .route("/api/v1/today/snoozes/{key}", put(snooze).delete(unsnooze))
}
