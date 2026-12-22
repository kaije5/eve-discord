//! The finance routes (P09): `/api/v1/finance`. The workspace is the signed-in session's, never
//! the request's. Money, quantities that can exceed a browser number, ids and times travel as text
//! so nothing rounds them. Imported records are read-only here; only manual ones can be removed.

use axum::body::Bytes;
use axum::extract::{Path, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post, put};
use axum::{Json, Router};
use kernel::{
    FinanceError, FinanceOverview, FinanceRecord, LotRequest, SaleRequest, TransferRequest,
    UnixMillis,
};
use serde::Deserialize;
use serde_json::json;

use super::web::{api_error, api_not_found, mutation_actor, session_of, WebState};

fn failure(error: &FinanceError) -> Response {
    match error {
        FinanceError::NotFound => api_error(StatusCode::NOT_FOUND, "not_found"),
        FinanceError::Conflict => api_error(StatusCode::CONFLICT, "conflict"),
        // One of the fixed, user-safe sentences of the finance module.
        FinanceError::Invalid(message) => (
            StatusCode::BAD_REQUEST,
            Json(json!({ "error": "rejected", "message": message })),
        )
            .into_response(),
        FinanceError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
    }
}

fn ms(at: UnixMillis) -> String {
    at.as_i64().to_string()
}

fn text<T: ToString>(v: Option<T>) -> Option<String> {
    v.map(|v| v.to_string())
}

fn overview_json(o: &FinanceOverview) -> serde_json::Value {
    json!({
        "sales": o.sales.iter().map(|s| json!({
            "id": s.id,
            "origin": s.origin,
            "type_id": s.type_id,
            "quantity": s.quantity.to_string(),
            "unit_price": s.unit_price.to_string(),
            "gross": s.gross.to_string(),
            "fees": text(s.fees),
            "basis": s.basis.to_string(),
            "unknown_quantity": s.unknown_quantity.to_string(),
            "status": s.status,
            "reason": s.reason,
            "profit": text(s.profit),
            "category": s.category,
            "character_id": s.character_id,
            "sold_at_unix_ms": ms(s.sold_at),
            "version": s.version,
        })).collect::<Vec<_>>(),
        "lots": o.lots.iter().map(|l| json!({
            "id": l.id,
            "origin": l.origin,
            "type_id": l.type_id,
            "quantity": l.quantity.to_string(),
            "remaining": l.remaining.to_string(),
            "unit_cost": text(l.unit_cost),
            "fees": l.fees.to_string(),
            "category": l.category,
            "character_id": l.character_id,
            "acquired_at_unix_ms": ms(l.acquired_at),
            "version": l.version,
        })).collect::<Vec<_>>(),
        "transfers": o.transfers.iter().map(|t| json!({
            "id": t.id,
            "kind": t.kind,
            "from_character": t.from_character,
            "to_character": t.to_character,
            "type_id": t.type_id,
            "quantity": text(t.quantity),
            "amount": text(t.amount),
            "moved_at_unix_ms": ms(t.moved_at),
        })).collect::<Vec<_>>(),
        "sources": o.sources.iter().map(|s| json!({
            "character_id": s.character_id,
            "committed_at_unix_ms": ms(s.committed_at),
            "observed_at_unix_ms": s.observed_at.map(ms),
            "skipped_invalid": s.skipped_invalid,
            "skipped_other": s.skipped_other,
        })).collect::<Vec<_>>(),
        "realized_total": o.realized_total.to_string(),
        "unresolved_gross": o.unresolved_gross.to_string(),
        "unresolved_sales": o.unresolved_sales,
        "unsold_cost": o.unsold_cost.to_string(),
        "unsold_cost_unknown_quantity": o.unsold_cost_unknown_quantity.to_string(),
        "imports_enabled": o.imports_enabled,
    })
}

/// Record ids are 32 lowercase hex characters; anything else cannot exist.
fn id_ok(raw: &str) -> bool {
    raw.len() == 32
        && raw
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

/// A text-encoded number from the browser.
fn number<T: std::str::FromStr>(raw: Option<String>) -> Option<Option<T>> {
    match raw {
        None => Some(None),
        Some(t) => t.parse().ok().map(Some),
    }
}

fn at(raw: Option<String>) -> Option<Option<UnixMillis>> {
    number::<i64>(raw).map(|v| v.map(UnixMillis))
}

fn zero() -> String {
    "0".to_owned()
}

fn unclassified() -> String {
    "unclassified".to_owned()
}

async fn overview(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(console) = state.service.finance() else {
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

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct LotBody {
    type_id: u32,
    quantity: u64,
    unit_cost: Option<String>,
    #[serde(default = "zero")]
    fees: String,
    character_id: Option<String>,
    location_id: Option<String>,
    acquired_at_unix_ms: Option<String>,
    #[serde(default = "unclassified")]
    category: String,
    #[serde(default)]
    note: String,
}

fn parse_lot(body: &[u8]) -> Option<LotRequest> {
    let b: LotBody = serde_json::from_slice(body).ok()?;
    Some(LotRequest {
        type_id: b.type_id,
        quantity: b.quantity,
        unit_cost: b.unit_cost,
        fees: b.fees,
        character_id: number(b.character_id)?,
        location_id: number(b.location_id)?,
        acquired_at: at(b.acquired_at_unix_ms)?,
        category: b.category,
        note: b.note,
    })
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SaleBody {
    type_id: u32,
    quantity: u64,
    unit_price: String,
    fees: Option<String>,
    character_id: Option<String>,
    location_id: Option<String>,
    sold_at_unix_ms: Option<String>,
    #[serde(default = "unclassified")]
    category: String,
    #[serde(default)]
    note: String,
}

fn parse_sale(body: &[u8]) -> Option<SaleRequest> {
    let b: SaleBody = serde_json::from_slice(body).ok()?;
    Some(SaleRequest {
        type_id: b.type_id,
        quantity: b.quantity,
        unit_price: b.unit_price,
        fees: b.fees,
        character_id: number(b.character_id)?,
        location_id: number(b.location_id)?,
        sold_at: at(b.sold_at_unix_ms)?,
        category: b.category,
        note: b.note,
    })
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct TransferBody {
    kind: String,
    from_character: String,
    to_character: String,
    type_id: Option<u32>,
    quantity: Option<u64>,
    amount: Option<String>,
    moved_at_unix_ms: Option<String>,
    #[serde(default)]
    note: String,
}

fn parse_transfer(body: &[u8]) -> Option<TransferRequest> {
    let b: TransferBody = serde_json::from_slice(body).ok()?;
    Some(TransferRequest {
        kind: b.kind,
        from_character: b.from_character.parse().ok()?,
        to_character: b.to_character.parse().ok()?,
        type_id: b.type_id,
        quantity: b.quantity,
        amount: b.amount,
        moved_at: at(b.moved_at_unix_ms)?,
        note: b.note,
    })
}

async fn add_lot(State(state): State<WebState>, headers: HeaderMap, body: Bytes) -> Response {
    let Some(console) = state.service.finance() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Some(request) = parse_lot(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.add_lot(&actor, request).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(error) => failure(&error),
    }
}

async fn add_sale(State(state): State<WebState>, headers: HeaderMap, body: Bytes) -> Response {
    let Some(console) = state.service.finance() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Some(request) = parse_sale(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.add_sale(&actor, request).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(error) => failure(&error),
    }
}

async fn add_transfer(State(state): State<WebState>, headers: HeaderMap, body: Bytes) -> Response {
    let Some(console) = state.service.finance() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Some(request) = parse_transfer(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.add_transfer(&actor, request).await {
        Ok(id) => Json(json!({ "id": id })).into_response(),
        Err(error) => failure(&error),
    }
}

fn record_of(kind: &str) -> Option<FinanceRecord> {
    match kind {
        "lots" => Some(FinanceRecord::Lot),
        "sales" => Some(FinanceRecord::Sale),
        "transfers" => Some(FinanceRecord::Transfer),
        _ => None,
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct CategoryBody {
    category: String,
    version: u64,
}

async fn classify(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path((kind, id)): Path<(String, String)>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.finance() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Some(record) = record_of(&kind).filter(|_| id_ok(&id)) else {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    };
    let Ok(request) = serde_json::from_slice::<CategoryBody>(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console
        .classify(&actor, record, &id, &request.category, request.version)
        .await
    {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => failure(&error),
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct FeesBody {
    fees: String,
    version: u64,
}

async fn set_fees(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.finance() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    }
    let Ok(request) = serde_json::from_slice::<FeesBody>(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console
        .set_sale_fees(&actor, &id, &request.fees, request.version)
        .await
    {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => failure(&error),
    }
}

async fn delete_record(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path((kind, id)): Path<(String, String)>,
) -> Response {
    let Some(console) = state.service.finance() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Some(record) = record_of(&kind).filter(|_| id_ok(&id)) else {
        return api_error(StatusCode::NOT_FOUND, "not_found");
    };
    match console.delete(&actor, record, &id).await {
        Ok(()) => StatusCode::NO_CONTENT.into_response(),
        Err(error) => failure(&error),
    }
}

pub(super) fn routes() -> Router<WebState> {
    Router::new()
        .route("/api/v1/finance", get(overview))
        .route("/api/v1/finance/lots", post(add_lot))
        .route("/api/v1/finance/sales", post(add_sale))
        .route("/api/v1/finance/transfers", post(add_transfer))
        .route("/api/v1/finance/sales/{id}/fees", put(set_fees))
        .route(
            "/api/v1/finance/{kind}/{id}",
            axum::routing::delete(delete_record),
        )
        .route("/api/v1/finance/{kind}/{id}/category", put(classify))
}
