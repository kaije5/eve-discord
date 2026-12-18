//! The trip routes (P05, ADR 0031): `/api/v1/trips` and `/api/v1/trip-lines`. The workspace always
//! comes from the session; a trip or line id only names a row and is checked against it by the
//! console. Changes need the configured origin and the anti-forgery token, like every other
//! change. Rules (capacity, holds, the exit report) live in the logistics module.

use std::sync::Arc;

use axum::body::Bytes;
use axum::extract::{Path, RawQuery, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{delete, get, post, put};
use axum::{Json, Router};
use kernel::{
    Channel, EveCharacterId, ExitKind, ExitReport, ExitState, GroupKey, HoldSpec, Leg, NewLine,
    NewTrip, RouteNote, StockSource, TripConsole, TripEdit, TripError, TripPhase, TripView, TypeId,
    WorkspaceId,
};
use serde::de::DeserializeOwned;
use serde::Deserialize;
use serde_json::json;

use super::web::{api_error, api_not_found, mutation_actor, session_of, WebState};

/// Trip, line and hold ids are 32 lowercase hex characters; anything else cannot exist.
fn id_ok(raw: &str) -> bool {
    raw.len() == 32
        && raw
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

fn failure(error: &TripError) -> Response {
    match error {
        TripError::NotFound => api_error(StatusCode::NOT_FOUND, "not_found"),
        TripError::Conflict => api_error(StatusCode::CONFLICT, "conflict"),
        TripError::Paused => api_error(StatusCode::CONFLICT, "paused"),
        TripError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
        // The texts below are the fixed, user-safe sentences of the logistics module.
        TripError::Invalid(message) => (
            StatusCode::BAD_REQUEST,
            Json(json!({ "error": "rejected", "message": message })),
        )
            .into_response(),
        TripError::Blocked(message) => (
            StatusCode::UNPROCESSABLE_ENTITY,
            Json(json!({ "error": "blocked", "message": message })),
        )
            .into_response(),
        TripError::DoesNotFit { fits } => (
            StatusCode::UNPROCESSABLE_ENTITY,
            Json(json!({ "error": "does_not_fit", "fits": fits })),
        )
            .into_response(),
        TripError::Insufficient { available } => (
            StatusCode::UNPROCESSABLE_ENTITY,
            Json(json!({ "error": "insufficient", "available": available })),
        )
            .into_response(),
    }
}

fn phase(p: TripPhase) -> &'static str {
    match p {
        TripPhase::Draft => "draft",
        TripPhase::Allocated => "allocated",
        TripPhase::PartiallyPickedUp => "partially_picked_up",
        TripPhase::InTransit => "in_transit",
        TripPhase::PartiallyDelivered => "partially_delivered",
        TripPhase::Reconciled => "reconciled",
        TripPhase::Cancelled => "cancelled",
    }
}

fn group_json(group: &GroupKey) -> serde_json::Value {
    match group.source {
        StockSource::Character(c) => json!({
            "kind": "character",
            "character_id": c.get().to_string(),
            "location_id": group.location_id.to_string(),
        }),
        StockSource::Manual => json!({
            "kind": "manual",
            "character_id": null,
            "location_id": group.location_id.to_string(),
        }),
    }
}

fn note_json(note: RouteNote) -> serde_json::Value {
    json!({ "gate_jumps": note.gate_jumps, "wormhole_crossings": note.wormhole_crossings })
}

/// A trip as the browser sees it. Volumes and ids that can exceed JavaScript's safe integers are
/// strings; unknown stays `null`.
fn trip_json(t: &TripView) -> serde_json::Value {
    let exit = t.exit.as_ref().map(|e| {
        json!({
            "label": e.label,
            "kind": match e.kind { ExitKind::Gate => "gate", ExitKind::Wormhole => "wormhole" },
            "reported_at_unix_ms": e.reported_at.as_i64().to_string(),
            "state": match e.state { ExitState::Fresh => "fresh", ExitState::Stale => "stale" },
        })
    });
    let holds: Vec<_> = t
        .holds
        .iter()
        .map(|h| {
            json!({
                "id": h.id,
                "name": h.name,
                "capacity_micro_m3": h.capacity_micro_m3.to_string(),
                "accepted": h.accepted.as_ref().map(|l| l.iter().map(|t| t.get()).collect::<Vec<_>>()),
                "used_outbound_micro_m3": h.used_outbound_micro_m3.to_string(),
                "used_return_micro_m3": h.used_return_micro_m3.to_string(),
            })
        })
        .collect();
    let lines: Vec<_> = t
        .lines
        .iter()
        .map(|l| {
            json!({
                "id": l.id,
                "leg": match l.leg { Leg::Outbound => "outbound", Leg::Return => "return" },
                "type_id": l.type_id.get(),
                "type_name": l.type_name,
                "quantity": l.quantity,
                "hold_id": l.hold_id,
                "loaded_volume_micro_m3": l.loaded_volume_micro_m3.to_string(),
                "source": l.source.as_ref().map(group_json),
                "requirement_ref": l.requirement_ref,
                "value_limit_hundredths": l.value_limit_hundredths.map(|v| v.to_string()),
                "allocated": l.allocated,
                "collected": l.collected,
                "delivered": l.delivered,
                "returned": l.returned,
                "lost": l.lost,
                "in_custody": l.in_custody(),
            })
        })
        .collect();
    let history: Vec<_> = t
        .history
        .iter()
        .map(|e| {
            json!({
                "at_unix_ms": e.at.as_i64().to_string(),
                "kind": match e.kind {
                    kernel::EventKind::Allocated => "allocated",
                    kernel::EventKind::Collected => "collected",
                    kernel::EventKind::Delivered => "delivered",
                    kernel::EventKind::Returned => "returned",
                    kernel::EventKind::Lost => "lost",
                    kernel::EventKind::Released => "released",
                },
                "type_id": e.type_id.get(),
                "quantity": e.quantity,
                "total_after": e.total_after,
                "channel": match e.channel { Channel::Web => "web", Channel::Discord => "discord" },
            })
        })
        .collect();
    json!({
        "id": t.id,
        "name": t.name,
        "version": t.version,
        "phase": phase(t.phase),
        "custody_open": t.custody_open,
        "origin": t.origin_label,
        "destination": t.destination_label,
        "outbound": note_json(t.outbound),
        "inbound": note_json(t.inbound),
        "exit": exit,
        "holds": holds,
        "lines": lines,
        "history": history,
        "dispatch_enabled": t.dispatch_enabled,
    })
}

fn answer(result: Result<TripView, TripError>) -> Response {
    match result {
        Ok(trip) => Json(trip_json(&trip)).into_response(),
        Err(error) => failure(&error),
    }
}

fn bad_request() -> Response {
    api_error(StatusCode::BAD_REQUEST, "bad_request")
}

fn parse<T: DeserializeOwned>(body: &Bytes) -> Result<T, Response> {
    serde_json::from_slice(body).map_err(|_| bad_request())
}

/// The console, or 404 when logistics is off.
fn console(state: &WebState) -> Result<Arc<dyn TripConsole>, Response> {
    state
        .service
        .trips()
        .cloned()
        .ok_or_else(|| api_error(StatusCode::NOT_FOUND, "not_found"))
}

/// Cubic metres as typed ("1234.5") to micro cubic metres. Whole digits and at most six decimals;
/// no sign, no exponent, no more than 15 whole digits (so the result fits an `i64` with room).
fn parse_m3(raw: &str) -> Option<u64> {
    let (whole, frac) = raw.split_once('.').unwrap_or((raw, ""));
    let digits = |s: &str| s.bytes().all(|b| b.is_ascii_digit());
    if whole.is_empty() || whole.len() > 15 || frac.len() > 6 || !digits(whole) || !digits(frac) {
        return None;
    }
    let whole: u64 = whole.parse().ok()?;
    let mut frac_micro = 0u64;
    for (i, b) in frac.bytes().enumerate() {
        frac_micro += u64::from(b - b'0') * 10u64.pow(5 - u32::try_from(i).ok()?);
    }
    whole.checked_mul(1_000_000)?.checked_add(frac_micro)
}

fn version_query(query: Option<&str>) -> Option<u64> {
    query.and_then(|q| {
        url::form_urlencoded::parse(q.as_bytes())
            .find(|(k, _)| k == "version")
            .and_then(|(_, v)| v.parse::<u64>().ok())
    })
}

/// A read: the console and a session.
async fn reader(
    state: &WebState,
    headers: &HeaderMap,
) -> Result<(Arc<dyn TripConsole>, WorkspaceId), Response> {
    let console = console(state)?;
    let (_, actor) = session_of(state, headers).await?;
    Ok((console, actor))
}

/// A change: the console, then origin, session and anti-forgery token.
async fn writer(
    state: &WebState,
    headers: &HeaderMap,
) -> Result<(Arc<dyn TripConsole>, WorkspaceId), Response> {
    let console = console(state)?;
    let actor = mutation_actor(state, headers).await?;
    Ok((console, actor))
}

async fn trips_list(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let (console, actor) = match reader(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    match console.list(&actor).await {
        Ok(list) => {
            let trips: Vec<_> = list
                .iter()
                .map(|t| {
                    json!({
                        "id": t.id,
                        "name": t.name,
                        "version": t.version,
                        "phase": phase(t.phase),
                        "custody_open": t.custody_open,
                        "updated_at_unix_ms": t.updated_at.as_i64().to_string(),
                        "to_collect": t.to_collect,
                        "in_custody": t.in_custody,
                    })
                })
                .collect();
            Json(json!({ "trips": trips })).into_response()
        }
        Err(error) => failure(&error),
    }
}

async fn trip_get(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
) -> Response {
    let (console, actor) = match reader(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_not_found().await;
    }
    answer(console.get(&actor, &id).await)
}

#[derive(Deserialize)]
struct CreateBody {
    name: String,
    origin: String,
    destination: String,
}

async fn trip_create(State(state): State<WebState>, headers: HeaderMap, body: Bytes) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    let b: CreateBody = match parse(&body) {
        Ok(b) => b,
        Err(response) => return response,
    };
    answer(
        console
            .create(
                &actor,
                NewTrip {
                    name: b.name,
                    origin_label: b.origin,
                    destination_label: b.destination,
                },
            )
            .await,
    )
}

#[derive(Deserialize, Default)]
struct NoteBody {
    gate_jumps: Option<u32>,
    wormhole_crossings: Option<u32>,
}

impl From<NoteBody> for RouteNote {
    fn from(n: NoteBody) -> Self {
        RouteNote {
            gate_jumps: n.gate_jumps,
            wormhole_crossings: n.wormhole_crossings,
        }
    }
}

#[derive(Deserialize)]
struct EditBody {
    version: u64,
    name: String,
    origin: String,
    destination: String,
    #[serde(default)]
    outbound: NoteBody,
    #[serde(default)]
    inbound: NoteBody,
}

async fn trip_edit(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_not_found().await;
    }
    let b: EditBody = match parse(&body) {
        Ok(b) => b,
        Err(response) => return response,
    };
    answer(
        console
            .edit(
                &actor,
                &id,
                b.version,
                TripEdit {
                    name: b.name,
                    origin_label: b.origin,
                    destination_label: b.destination,
                    outbound: b.outbound.into(),
                    inbound: b.inbound.into(),
                },
            )
            .await,
    )
}

#[derive(Deserialize)]
struct HoldBody {
    version: u64,
    name: String,
    capacity_m3: String,
    accepted: Option<Vec<u32>>,
}

async fn hold_add(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_not_found().await;
    }
    let b: HoldBody = match parse(&body) {
        Ok(b) => b,
        Err(response) => return response,
    };
    let Some(capacity) = parse_m3(&b.capacity_m3) else {
        return bad_request();
    };
    answer(
        console
            .add_hold(
                &actor,
                &id,
                b.version,
                HoldSpec {
                    name: b.name,
                    capacity_micro_m3: capacity,
                    accepted: b.accepted.map(|l| l.into_iter().map(TypeId::new).collect()),
                },
            )
            .await,
    )
}

async fn hold_remove(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path((id, hold)): Path<(String, String)>,
    RawQuery(query): RawQuery,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) || !id_ok(&hold) {
        return api_not_found().await;
    }
    let Some(version) = version_query(query.as_deref()) else {
        return bad_request();
    };
    answer(console.remove_hold(&actor, &id, version, &hold).await)
}

#[derive(Deserialize)]
struct ExitBody {
    version: u64,
    label: String,
    kind: String,
}

async fn exit_report(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_not_found().await;
    }
    let b: ExitBody = match parse(&body) {
        Ok(b) => b,
        Err(response) => return response,
    };
    let kind = match b.kind.as_str() {
        "gate" => ExitKind::Gate,
        "wormhole" => ExitKind::Wormhole,
        _ => return bad_request(),
    };
    answer(
        console
            .report_exit(
                &actor,
                &id,
                b.version,
                ExitReport {
                    label: b.label,
                    kind,
                },
            )
            .await,
    )
}

#[derive(Deserialize)]
struct SourceBody {
    kind: String,
    character_id: Option<String>,
    location_id: String,
}

#[derive(Deserialize)]
struct LineBody {
    version: u64,
    leg: String,
    hold_id: String,
    type_id: u32,
    quantity: u64,
    source: Option<SourceBody>,
    #[serde(default)]
    requirement_ref: String,
    value_limit_hundredths: Option<String>,
}

fn source_of(s: SourceBody, type_id: TypeId) -> Option<GroupKey> {
    let location_id = s.location_id.parse::<u64>().ok()?;
    let source = match (s.kind.as_str(), s.character_id) {
        ("manual", None) => StockSource::Manual,
        ("character", Some(c)) => StockSource::Character(EveCharacterId::new(c.parse().ok()?)),
        _ => return None,
    };
    Some(GroupKey {
        source,
        location_id,
        type_id,
    })
}

async fn line_add(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_not_found().await;
    }
    let b: LineBody = match parse(&body) {
        Ok(b) => b,
        Err(response) => return response,
    };
    let leg = match b.leg.as_str() {
        "outbound" => Leg::Outbound,
        "return" => Leg::Return,
        _ => return bad_request(),
    };
    let type_id = TypeId::new(b.type_id);
    let source = match b.source {
        None => None,
        Some(s) => match source_of(s, type_id) {
            Some(group) => Some(group),
            None => return bad_request(),
        },
    };
    let limit = match b.value_limit_hundredths {
        None => None,
        Some(raw) => match raw.parse::<i64>() {
            Ok(v) => Some(v),
            Err(_) => return bad_request(),
        },
    };
    if !id_ok(&b.hold_id) {
        return api_not_found().await;
    }
    answer(
        console
            .add_line(
                &actor,
                &id,
                b.version,
                NewLine {
                    leg,
                    hold_id: b.hold_id,
                    type_id,
                    quantity: b.quantity,
                    source,
                    requirement_ref: b.requirement_ref,
                    value_limit_hundredths: limit,
                },
            )
            .await,
    )
}

async fn line_remove(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path((id, line)): Path<(String, String)>,
    RawQuery(query): RawQuery,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) || !id_ok(&line) {
        return api_not_found().await;
    }
    let Some(version) = version_query(query.as_deref()) else {
        return bad_request();
    };
    answer(console.remove_line(&actor, &id, version, &line).await)
}

#[derive(Deserialize)]
struct VersionBody {
    version: u64,
}

async fn trip_allocate(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_not_found().await;
    }
    let b: VersionBody = match parse(&body) {
        Ok(b) => b,
        Err(response) => return response,
    };
    answer(console.allocate(&actor, &id, b.version).await)
}

async fn trip_cancel(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_not_found().await;
    }
    let b: VersionBody = match parse(&body) {
        Ok(b) => b,
        Err(response) => return response,
    };
    answer(console.cancel(&actor, &id, b.version).await)
}

async fn trip_suggestions(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
) -> Response {
    let (console, actor) = match reader(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&id) {
        return api_not_found().await;
    }
    match console.suggestions(&actor, &id).await {
        Ok(list) => {
            let suggestions: Vec<_> = list
                .iter()
                .map(|s| {
                    let group = group_json(&s.group);
                    json!({
                        "source": group["kind"],
                        "character_id": group["character_id"],
                        "location_id": group["location_id"],
                        "type_id": s.group.type_id.get(),
                        "type_name": s.type_name,
                        "location_label": s.location_label,
                        "available": s.available,
                        "fits": s.fits,
                    })
                })
                .collect();
            Json(json!({ "suggestions": suggestions })).into_response()
        }
        Err(error) => failure(&error),
    }
}

#[derive(Deserialize)]
struct StepBody {
    expected: u64,
    target: u64,
    #[serde(default)]
    lost: bool,
}

#[derive(Clone, Copy)]
enum Step {
    Collect,
    Deliver,
    Resolve,
}

async fn confirm(
    state: WebState,
    headers: HeaderMap,
    line: String,
    body: Bytes,
    step: Step,
) -> Response {
    let (console, actor) = match writer(&state, &headers).await {
        Ok(ok) => ok,
        Err(response) => return response,
    };
    if !id_ok(&line) {
        return api_not_found().await;
    }
    let b: StepBody = match parse(&body) {
        Ok(b) => b,
        Err(response) => return response,
    };
    let result = match step {
        Step::Collect => {
            console
                .collect(&actor, &line, b.expected, b.target, Channel::Web)
                .await
        }
        Step::Deliver => {
            console
                .deliver(&actor, &line, b.expected, b.target, Channel::Web)
                .await
        }
        Step::Resolve => {
            console
                .resolve(&actor, &line, b.expected, b.target, b.lost, Channel::Web)
                .await
        }
    };
    answer(result)
}

async fn line_collect(
    State(s): State<WebState>,
    h: HeaderMap,
    Path(line): Path<String>,
    body: Bytes,
) -> Response {
    confirm(s, h, line, body, Step::Collect).await
}

async fn line_deliver(
    State(s): State<WebState>,
    h: HeaderMap,
    Path(line): Path<String>,
    body: Bytes,
) -> Response {
    confirm(s, h, line, body, Step::Deliver).await
}

async fn line_resolve(
    State(s): State<WebState>,
    h: HeaderMap,
    Path(line): Path<String>,
    body: Bytes,
) -> Response {
    confirm(s, h, line, body, Step::Resolve).await
}

/// The trip routes, to be merged into the browser router.
pub(super) fn routes() -> Router<WebState> {
    Router::new()
        .route("/api/v1/trips", get(trips_list).post(trip_create))
        .route("/api/v1/trips/{id}", get(trip_get).put(trip_edit))
        .route("/api/v1/trips/{id}/holds", post(hold_add))
        .route("/api/v1/trips/{id}/holds/{hold}", delete(hold_remove))
        .route("/api/v1/trips/{id}/exit", put(exit_report))
        .route("/api/v1/trips/{id}/lines", post(line_add))
        .route("/api/v1/trips/{id}/lines/{line}", delete(line_remove))
        .route("/api/v1/trips/{id}/allocate", post(trip_allocate))
        .route("/api/v1/trips/{id}/cancel", post(trip_cancel))
        .route("/api/v1/trips/{id}/suggestions", get(trip_suggestions))
        .route("/api/v1/trip-lines/{line}/collect", post(line_collect))
        .route("/api/v1/trip-lines/{line}/deliver", post(line_deliver))
        .route("/api/v1/trip-lines/{line}/resolve", post(line_resolve))
}

#[cfg(test)]
mod tests {
    use super::parse_m3;

    #[test]
    fn cubic_metres_parse_exactly_or_not_at_all() {
        assert_eq!(parse_m3("1234.5"), Some(1_234_500_000));
        assert_eq!(parse_m3("10"), Some(10_000_000));
        assert_eq!(parse_m3("0.000001"), Some(1));
        assert_eq!(parse_m3("0.5"), Some(500_000));
        for bad in [
            "",
            ".5",
            "-1",
            "1e3",
            "1.0000001",
            "1,5",
            "abc",
            "1234567890123456",
        ] {
            assert_eq!(parse_m3(bad), None, "{bad}");
        }
    }
}
