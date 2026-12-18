//! The obligations routes (P04): `/api/v1/obligations`. The workspace is the signed-in session's,
//! never the request's. Money and volumes travel as text (ISK hundredths, micro m³) so a browser
//! number never rounds them; ids and times are text as in the stock routes.

use axum::body::Bytes;
use axum::extract::{Path, RawQuery, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post, put};
use axum::{Json, Router};
use kernel::{
    AppraisalView, ManualItemRequest, ManualRequest, ManualStatus, ObligationError, ObligationView,
    ObligationsOverview, UnixMillis,
};
use serde::Deserialize;
use serde_json::json;

use super::web::{api_error, api_not_found, mutation_actor, session_of, WebState};

fn failure(error: &ObligationError) -> Response {
    match error {
        ObligationError::NotFound => api_error(StatusCode::NOT_FOUND, "not_found"),
        ObligationError::Conflict => api_error(StatusCode::CONFLICT, "conflict"),
        // One of the fixed, user-safe sentences of the contracts module.
        ObligationError::Invalid(message) => (
            StatusCode::BAD_REQUEST,
            Json(json!({ "error": "rejected", "message": message })),
        )
            .into_response(),
        ObligationError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
    }
}

fn ms(at: Option<UnixMillis>) -> Option<String> {
    at.map(|at| at.as_i64().to_string())
}

fn appraisal_json(a: &AppraisalView) -> serde_json::Value {
    let lines: Vec<_> = a
        .lines
        .iter()
        .map(|l| {
            json!({
                "type_id": l.type_id,
                "type_name": l.type_name,
                "quantity": l.quantity,
                "side": l.side,
                "basis": l.basis,
                "status": l.status,
                "priced_quantity": l.priced_quantity,
                "value": l.value.to_string(),
                "ladder_cut": l.ladder_cut,
                "observed_at_unix_ms": ms(l.observed_at),
            })
        })
        .collect();
    json!({
        "lines": lines,
        "receive_liquidation": a.receive_liquidation.to_string(),
        "give_replacement": a.give_replacement.to_string(),
        "isk_in": a.isk_in.to_string(),
        "isk_out": a.isk_out.to_string(),
        "complete": a.complete,
        "net_estimate": a.net_estimate.map(|n| n.to_string()),
    })
}

fn view_json(o: &ObligationView) -> serde_json::Value {
    let place =
        |p: &Option<kernel::PlaceView>| p.as_ref().map(|p| json!({ "id": p.id, "label": p.label }));
    json!({
        "id": o.id,
        "origin": o.origin,
        "kind": o.kind,
        "role": o.role,
        "phase": o.phase,
        "title": o.title,
        "character_id": o.character_id,
        "contract_id": o.contract_id,
        "start": place(&o.start),
        "end": place(&o.end),
        "isk_in": o.isk_in.to_string(),
        "isk_out": o.isk_out.to_string(),
        "collateral": o.collateral.to_string(),
        "volume_micro_m3": o.volume_micro_m3.map(|v| v.to_string()),
        "deadline_at_unix_ms": ms(o.deadline_at),
        "issued_at_unix_ms": ms(o.issued_at),
        "accepted_at_unix_ms": ms(o.accepted_at),
        "completed_at_unix_ms": ms(o.completed_at),
        "items_state": o.items_state,
        "items": o.items.iter().map(|i| json!({
            "type_id": i.type_id,
            "type_name": i.type_name,
            "quantity": i.quantity,
            "side": i.side,
            "kind": i.kind,
        })).collect::<Vec<_>>(),
        "appraisal": o.appraisal.as_ref().map(appraisal_json),
        "appraisal_note": o.appraisal_note,
        "stock": o.stock.iter().map(|s| json!({
            "type_id": s.type_id,
            "type_name": s.type_name,
            "needed": s.needed,
            "available": s.available,
        })).collect::<Vec<_>>(),
        "evidence": o.evidence.iter().map(|e| json!({
            "kind": e.kind,
            "actor_id": e.actor_id,
            "at_unix_ms": e.at.as_i64().to_string(),
            "first_seen_at_unix_ms": e.first_seen_at.as_i64().to_string(),
        })).collect::<Vec<_>>(),
        "evidence_conflict": o.evidence_conflict,
        "vanished": o.vanished,
        "reconciliation": o.reconciliation,
        "version": o.version,
        "updated_at_unix_ms": o.updated_at.as_i64().to_string(),
    })
}

fn overview_json(o: &ObligationsOverview) -> serde_json::Value {
    json!({
        "obligations": o.obligations.iter().map(view_json).collect::<Vec<_>>(),
        "sources": o.sources.iter().map(|s| json!({
            "character_id": s.character_id,
            "committed_at_unix_ms": s.committed_at.as_i64().to_string(),
            "observed_at_unix_ms": ms(s.observed_at),
            "skipped_invalid": s.skipped_invalid,
            "skipped_other": s.skipped_other,
        })).collect::<Vec<_>>(),
        "imports_enabled": o.imports_enabled,
        "reminders_enabled": o.reminders_enabled,
        "committed_volume_micro_m3": o.committed_volume_micro_m3.to_string(),
    })
}

/// Obligation ids are 32 lowercase hex characters; anything else cannot exist.
fn id_ok(raw: &str) -> bool {
    raw.len() == 32
        && raw
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

async fn overview(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(console) = state.service.obligations() else {
        return api_not_found().await;
    };
    let (_, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    match console.overview(&actor).await {
        Ok(overview) => Json(overview_json(&overview)).into_response(),
        Err(error) => failure(&error),
    }
}

fn zero() -> String {
    "0".to_owned()
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ItemBody {
    type_id: u32,
    quantity: u64,
    give: bool,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ManualBody {
    kind: String,
    title: String,
    start_location_id: Option<String>,
    end_location_id: Option<String>,
    #[serde(default = "zero")]
    isk_in: String,
    #[serde(default = "zero")]
    isk_out: String,
    #[serde(default = "zero")]
    collateral: String,
    volume_m3: Option<String>,
    expires_at_unix_ms: Option<String>,
    #[serde(default)]
    items: Vec<ItemBody>,
}

fn parse_manual(body: &[u8]) -> Option<ManualRequest> {
    let b: ManualBody = serde_json::from_slice(body).ok()?;
    let place = |p: Option<String>| -> Option<Option<u64>> {
        match p {
            None => Some(None),
            Some(text) => text.parse().ok().map(Some),
        }
    };
    Some(ManualRequest {
        kind: b.kind,
        title: b.title,
        start_location_id: place(b.start_location_id)?,
        end_location_id: place(b.end_location_id)?,
        isk_in: b.isk_in,
        isk_out: b.isk_out,
        collateral: b.collateral,
        volume_m3: b.volume_m3,
        expires_at: match b.expires_at_unix_ms {
            None => None,
            Some(text) => Some(UnixMillis(text.parse().ok()?)),
        },
        items: b
            .items
            .into_iter()
            .map(|i| ManualItemRequest {
                type_id: i.type_id,
                quantity: i.quantity,
                give: i.give,
            })
            .collect(),
    })
}

async fn add_manual(State(state): State<WebState>, headers: HeaderMap, body: Bytes) -> Response {
    let Some(console) = state.service.obligations() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Some(request) = parse_manual(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.add_manual(&actor, request).await {
        Ok(view) => Json(view_json(&view)).into_response(),
        Err(error) => failure(&error),
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct StatusBody {
    status: String,
    version: u64,
}

async fn set_status(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.obligations() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    }
    let parsed = serde_json::from_slice::<StatusBody>(&body)
        .ok()
        .and_then(|b| {
            let status = match b.status.as_str() {
                "open" => ManualStatus::Open,
                "done" => ManualStatus::Done,
                "cancelled" => ManualStatus::Cancelled,
                _ => return None,
            };
            Some((status, b.version))
        });
    let Some((status, version)) = parsed else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console
        .set_manual_status(&actor, &id, status, version)
        .await
    {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => failure(&error),
    }
}

async fn delete_manual(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    RawQuery(query): RawQuery,
) -> Response {
    let Some(console) = state.service.obligations() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    if !id_ok(&id) {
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
        Err(error) => failure(&error),
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct VersionBody {
    version: u64,
}

async fn acknowledge(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.obligations() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    }
    let Ok(request) = serde_json::from_slice::<VersionBody>(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.acknowledge(&actor, &id, request.version).await {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => failure(&error),
    }
}

pub(super) fn routes() -> Router<WebState> {
    Router::new()
        .route("/api/v1/obligations", get(overview))
        .route("/api/v1/obligations/manual", post(add_manual))
        .route(
            "/api/v1/obligations/{id}",
            put(set_status).delete(delete_manual),
        )
        .route("/api/v1/obligations/{id}/acknowledge", post(acknowledge))
}
