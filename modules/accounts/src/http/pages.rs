//! The industry, colonies and planning pages (L02): read views over the console ports, plus the
//! two recorded actions that resolve a Today item (record a delivery, replan a missed line). The
//! workspace is the session's. Quantities that can exceed a browser number, ids and times travel
//! as text; an unknown amount is `null`, never `"0"`.

use axum::body::Bytes;
use axum::extract::{Path, State};
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use axum::{Json, Router};
use kernel::{
    Basis, BlueprintKind, ColonyError, ColonyFlag, ExceptionKind, ExpectedKind, GoalState,
    GoalView, IndustryError, JobStatus, LinePolicy, PickupState, PlanView, PlanningError,
    SuggestionKind, SuggestionStatus, UnixMillis,
};
use serde::Deserialize;
use serde_json::json;

use super::web::{api_error, api_not_found, mutation_actor, session_of, WebState};

fn ms(at: UnixMillis) -> String {
    at.as_i64().to_string()
}

fn rejected(message: &str) -> Response {
    (
        StatusCode::BAD_REQUEST,
        Json(json!({ "error": "rejected", "message": message })),
    )
        .into_response()
}

fn industry_failure(error: &IndustryError) -> Response {
    match error {
        IndustryError::NotFound => api_error(StatusCode::NOT_FOUND, "not_found"),
        IndustryError::Conflict => api_error(StatusCode::CONFLICT, "conflict"),
        IndustryError::Frozen => api_error(StatusCode::CONFLICT, "frozen"),
        IndustryError::Shortfall(_) => api_error(StatusCode::CONFLICT, "shortfall"),
        IndustryError::Invalid(message) => rejected(message),
        IndustryError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
    }
}

fn colony_failure(error: ColonyError) -> Response {
    match error {
        ColonyError::NotFound | ColonyError::Disabled => {
            api_error(StatusCode::NOT_FOUND, "not_found")
        }
        ColonyError::Invalid => api_error(StatusCode::BAD_REQUEST, "bad_request"),
        ColonyError::WrongState | ColonyError::Conflict => {
            api_error(StatusCode::CONFLICT, "conflict")
        }
        ColonyError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
    }
}

fn planning_failure(error: &PlanningError) -> Response {
    match error {
        PlanningError::NotFound => api_error(StatusCode::NOT_FOUND, "not_found"),
        PlanningError::Conflict => api_error(StatusCode::CONFLICT, "conflict"),
        PlanningError::Exceeds { .. } => api_error(StatusCode::CONFLICT, "exceeds"),
        PlanningError::SuggestionsOff => api_error(StatusCode::CONFLICT, "suggestions_off"),
        PlanningError::Invalid(message) => rejected(message),
        PlanningError::Unavailable => api_error(StatusCode::SERVICE_UNAVAILABLE, "unavailable"),
    }
}

fn status_token(s: JobStatus) -> &'static str {
    match s {
        JobStatus::Reserved => "reserved",
        JobStatus::Running => "running",
        JobStatus::Finished => "finished",
        JobStatus::Delivered => "delivered",
        JobStatus::Cancelled => "cancelled",
    }
}

fn plan_json(p: &PlanView) -> serde_json::Value {
    json!({
        "id": p.id,
        "name": p.name,
        "blueprint_id": p.blueprint_id,
        "product_type_id": p.product_type_id.get(),
        "runs": p.runs.to_string(),
        "status": status_token(p.status),
        "ends_at_unix_ms": p.ends_at.map(ms),
        "install_fee": p.install_fee.map(|f| f.to_string()),
        "expected_output": p.expected_output.to_string(),
        "delivered_output": p.delivered_output.map(|d| d.to_string()),
        "inputs": p.inputs.iter().map(|i| json!({
            "type_id": i.type_id.get(),
            "quantity": i.quantity.to_string(),
            "reservation_held": i.reservation_held,
        })).collect::<Vec<_>>(),
        "version": p.version,
    })
}

async fn industry_overview(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(console) = state.service.industry() else {
        return api_not_found().await;
    };
    let (_, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    match console.overview(&actor).await {
        Ok(o) => Json(json!({
            "plans_enabled": o.plans_enabled,
            "blueprints": o.blueprints.iter().map(|b| json!({
                "id": b.id,
                "blueprint_type_id": b.blueprint_type_id.get(),
                "product_type_id": b.product_type_id.get(),
                "kind": match b.kind { BlueprintKind::Original => "original", BlueprintKind::Copy => "copy" },
                "runs_remaining": b.runs_remaining.map(|r| r.to_string()),
                "committed_runs": b.committed_runs.to_string(),
                "me_level": b.me_level,
                "te_level": b.te_level,
                "owner_character_id": b.owner.map(|c| c.get().to_string()),
                "recipe_version": b.recipe_version,
            })).collect::<Vec<_>>(),
            "plans": o.plans.iter().map(plan_json).collect::<Vec<_>>(),
        }))
        .into_response(),
        Err(error) => industry_failure(&error),
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct DeliverBody {
    quantity: u64,
}

async fn deliver(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path(id): Path<String>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.industry() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Ok(body) = serde_json::from_slice::<DeliverBody>(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    match console.deliver(&actor, &id, body.quantity).await {
        Ok(plan) => Json(plan_json(&plan)).into_response(),
        Err(error) => industry_failure(&error),
    }
}

fn basis_token(b: Basis) -> &'static str {
    match b {
        Basis::Observed => "observed",
        Basis::Assumed => "assumed",
        Basis::Unknown => "unknown",
    }
}

fn flag_json(f: &ColonyFlag) -> serde_json::Value {
    match f {
        ColonyFlag::UnroutedExtractor => json!({ "kind": "unrouted_extractor" }),
        ColonyFlag::MissingInput(t) => json!({ "kind": "missing_input", "type_id": t.get() }),
        ColonyFlag::UnknownRecipe => json!({ "kind": "unknown_recipe" }),
        ColonyFlag::StorageUncertain => json!({ "kind": "storage_uncertain" }),
        ColonyFlag::StaleLayout => json!({ "kind": "stale_layout" }),
        ColonyFlag::ExtractorExpired => json!({ "kind": "extractor_expired" }),
    }
}

async fn colonies_overview(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(console) = state.service.colonies() else {
        return api_not_found().await;
    };
    let (_, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    match console.overview(&actor).await {
        Ok(o) => Json(json!({
            "colonies": o.colonies.iter().map(|c| json!({
                "character_id": c.character.get().to_string(),
                "planet_id": c.planet_id.to_string(),
                "planet_type": c.planet_type,
                "last_update_unix_ms": ms(c.last_update),
                "observed_at_unix_ms": ms(c.observed_at),
                "pins": c.pins.iter().map(|p| json!({
                    "pin_id": p.pin_id.to_string(),
                    "type_id": p.type_id.get(),
                    "expiry_unix_ms": p.expiry.map(ms),
                })).collect::<Vec<_>>(),
                "flags": c.flags.iter().map(flag_json).collect::<Vec<_>>(),
                "expected": c.expected.iter().map(|e| json!({
                    "pin_id": e.pin_id.to_string(),
                    "type_id": e.type_id.get(),
                    "kind": match e.kind { ExpectedKind::Extraction => "extraction", ExpectedKind::Production => "production" },
                    "amount": e.quantity.amount.map(|a| a.to_string()),
                    "basis": basis_token(e.quantity.basis),
                    "until_unix_ms": e.until.map(ms),
                })).collect::<Vec<_>>(),
            })).collect::<Vec<_>>(),
            "pickups": o.pickups.iter().map(|p| json!({
                "pickup_id": p.pickup_id,
                "character_id": p.character.get().to_string(),
                "planet_id": p.planet_id.to_string(),
                "type_id": p.type_id.get(),
                "proposed_amount": p.proposed.amount.map(|a| a.to_string()),
                "proposed_basis": basis_token(p.proposed.basis),
                "collected": p.collected.map(|c| c.to_string()),
                "state": match p.state { PickupState::Proposed => "proposed", PickupState::Confirmed => "confirmed" },
                "proposed_at_unix_ms": ms(p.proposed_at),
                "confirmed_at_unix_ms": p.confirmed_at.map(ms),
            })).collect::<Vec<_>>(),
        }))
        .into_response(),
        Err(error) => colony_failure(error),
    }
}

fn goal_json(g: &GoalView) -> serde_json::Value {
    json!({
        "id": g.id,
        "name": g.name,
        "product_type_id": g.product_type_id.get(),
        "units": g.units.to_string(),
        "state": match g.state {
            GoalState::Active => "active",
            GoalState::Completed => "completed",
            GoalState::Cancelled => "cancelled",
        },
        "version": g.version,
        "plan_id": g.plan_id,
        "inputs_consumed": g.inputs_consumed,
        "delivered_output": g.delivered_output.map(|d| d.to_string()),
        "surplus_exportable": g.surplus_exportable.to_string(),
        "exported": g.exported.to_string(),
        "lines": g.lines.iter().map(|l| json!({
            "line_no": l.line_no,
            "revision": l.revision,
            "type_id": l.type_id.get(),
            "quantity": l.quantity.to_string(),
            "policy": match l.policy { LinePolicy::Wait => "wait", LinePolicy::Buy => "buy" },
            "received": l.received.to_string(),
            "needed_now": l.needed_now.to_string(),
            "expected_locally": l.expected_locally.to_string(),
            "still_to_buy": l.still_to_buy.to_string(),
            "blocked": l.blocked,
        })).collect::<Vec<_>>(),
        "suggestions": g.suggestions.iter().map(|s| json!({
            "id": s.id,
            "line_no": s.line_no,
            "type_id": s.type_id.get(),
            "kind": match s.kind { SuggestionKind::Pickup => "pickup", SuggestionKind::Shopping => "shopping" },
            "quantity": s.quantity.to_string(),
            "status": match s.status {
                SuggestionStatus::Open => "open",
                SuggestionStatus::Committed => "committed",
                SuggestionStatus::Superseded => "superseded",
                SuggestionStatus::Fulfilled => "fulfilled",
                SuggestionStatus::Missed => "missed",
                SuggestionStatus::Replanned => "replanned",
            },
            "due_at_unix_ms": s.due_at.map(ms),
            "received": s.received.to_string(),
        })).collect::<Vec<_>>(),
        "exceptions": g.exceptions.iter().map(|e| json!({
            "line_no": e.line_no,
            "kind": match e.kind {
                ExceptionKind::MissedPickup => "missed_pickup",
                ExceptionKind::CommittedOutdated => "committed_outdated",
            },
        })).collect::<Vec<_>>(),
    })
}

async fn planning_overview(State(state): State<WebState>, headers: HeaderMap) -> Response {
    let Some(console) = state.service.planning() else {
        return api_not_found().await;
    };
    let (_, actor) = match session_of(&state, &headers).await {
        Ok(session) => session,
        Err(response) => return response,
    };
    match console.overview(&actor).await {
        Ok(o) => Json(json!({
            "suggestions_enabled": o.suggestions_enabled,
            "goals": o.goals.iter().map(goal_json).collect::<Vec<_>>(),
        }))
        .into_response(),
        Err(error) => planning_failure(&error),
    }
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ReplanBody {
    version: u64,
    policy: String,
}

async fn replan(
    State(state): State<WebState>,
    headers: HeaderMap,
    Path((goal, line)): Path<(String, u32)>,
    body: Bytes,
) -> Response {
    let Some(console) = state.service.planning() else {
        return api_not_found().await;
    };
    let actor = match mutation_actor(&state, &headers).await {
        Ok(actor) => actor,
        Err(response) => return response,
    };
    let Ok(body) = serde_json::from_slice::<ReplanBody>(&body) else {
        return api_error(StatusCode::BAD_REQUEST, "bad_request");
    };
    let policy = match body.policy.as_str() {
        "wait" => LinePolicy::Wait,
        "buy" => LinePolicy::Buy,
        _ => return api_error(StatusCode::BAD_REQUEST, "bad_request"),
    };
    match console
        .replan(&actor, &goal, body.version, line, policy)
        .await
    {
        Ok(goal) => Json(goal_json(&goal)).into_response(),
        Err(error) => planning_failure(&error),
    }
}

pub(super) fn routes() -> Router<WebState> {
    Router::new()
        .route("/api/v1/industry", get(industry_overview))
        .route("/api/v1/industry/plans/{id}/deliver", post(deliver))
        .route("/api/v1/colonies", get(colonies_overview))
        .route("/api/v1/planning", get(planning_overview))
        .route(
            "/api/v1/planning/goals/{goal}/lines/{line}/replan",
            post(replan),
        )
}
