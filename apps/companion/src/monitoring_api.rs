//! Private read API for work-verification monitoring (Phase 9 job 9.5, ADR 0026).
//!
//! Six `GET` routes under [`PREFIX`] serve what the sampler already stored. They never collect
//! evidence, schedule work, call an upstream or send a message: the only dependency is the
//! read-only [`MonitoringReads`] port, and the clock is used to age the stored sample.
//!
//! Every route requires an [`AdminAuthorizer`] decision before any read. No implementation ships:
//! there is no administrator identity provider yet, so the composition root mounts nothing and the
//! paths answer `404` like any unknown route. Loopback, headers and a Discord login are never
//! trusted. Responses carry aggregates and fixed codes only, with `Cache-Control: no-store`.

use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

use axum::extract::{Path, RawQuery, State};
use axum::http::{header, HeaderMap, HeaderValue, Method, StatusCode};
use axum::middleware::map_response;
use axum::response::{IntoResponse, Response};
use axum::routing::any;
use axum::{Json, Router};
use futures_util::future::BoxFuture;
use kernel::{Clock, Status, UnixMillis, MAX_SAMPLE_AGE};
use platform_storage::monitoring::{self, Current, HistoryBucket, Incident, BUCKET_MS};
use platform_storage::{Database, StorageError};
use serde::Serialize;
use serde_json::{json, Value};

/// Every route of this API lives under this path.
pub const PREFIX: &str = "/api/v1/monitoring";

/// Version of the response schemas; a breaking change raises it.
pub const SCHEMA_VERSION: u32 = 1;

const DAY_MS: i64 = 86_400_000;
const DEFAULT_INCIDENT_LIMIT: u32 = 50;
const MAX_INCIDENT_LIMIT: u32 = 100;

/// The answer of the administrator authorization boundary.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Decision {
    Allowed,
    /// No valid identity: `401`.
    Unauthenticated,
    /// A valid identity without administrator rights: `403`.
    Denied,
}

/// Decides whether a request comes from an administrator. Implemented by the future administrator
/// identity provider; tests inject their own. It must not trust the peer address or any header a
/// client can choose.
pub trait AdminAuthorizer: Send + Sync {
    fn authorize<'a>(&'a self, headers: &'a HeaderMap) -> BoxFuture<'a, Decision>;
}

/// The reads this API may perform. Nothing here writes or schedules.
pub trait MonitoringReads: Send + Sync {
    fn current(&self) -> BoxFuture<'_, Result<Option<Current>, StorageError>>;
    fn history(
        &self,
        from: UnixMillis,
        to: UnixMillis,
    ) -> BoxFuture<'_, Result<Vec<HistoryBucket>, StorageError>>;
    fn incidents(
        &self,
        before: Option<i64>,
        limit: u32,
    ) -> BoxFuture<'_, Result<Vec<Incident>, StorageError>>;
    fn open_counts(&self) -> BoxFuture<'_, Result<BTreeMap<Status, u64>, StorageError>>;
}

/// [`MonitoringReads`] over the SQLite history.
pub struct SqliteReads(Database);

impl SqliteReads {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self(db)
    }
}

impl MonitoringReads for SqliteReads {
    fn current(&self) -> BoxFuture<'_, Result<Option<Current>, StorageError>> {
        Box::pin(monitoring::current(&self.0))
    }
    fn history(
        &self,
        from: UnixMillis,
        to: UnixMillis,
    ) -> BoxFuture<'_, Result<Vec<HistoryBucket>, StorageError>> {
        Box::pin(monitoring::history(&self.0, from, to))
    }
    fn incidents(
        &self,
        before: Option<i64>,
        limit: u32,
    ) -> BoxFuture<'_, Result<Vec<Incident>, StorageError>> {
        Box::pin(monitoring::incidents(&self.0, before, limit))
    }
    fn open_counts(&self) -> BoxFuture<'_, Result<BTreeMap<Status, u64>, StorageError>> {
        Box::pin(monitoring::open_incident_counts(&self.0))
    }
}

#[derive(Clone)]
struct ApiState {
    auth: Arc<dyn AdminAuthorizer>,
    reads: Arc<dyn MonitoringReads>,
    clock: Arc<dyn Clock>,
}

/// The monitoring router. Mount it only with a real [`AdminAuthorizer`].
pub fn router(
    auth: Arc<dyn AdminAuthorizer>,
    reads: Arc<dyn MonitoringReads>,
    clock: Arc<dyn Clock>,
) -> Router {
    let state = ApiState { auth, reads, clock };
    Router::new()
        .route(PREFIX, any(not_found))
        .route(&format!("{PREFIX}/{{*path}}"), any(dispatch))
        .layer(map_response(|mut response: Response| async move {
            response
                .headers_mut()
                .insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
            response
        }))
        .with_state(state)
}

async fn not_found() -> Response {
    error(StatusCode::NOT_FOUND, "not_found")
}

fn error(status: StatusCode, code: &str) -> Response {
    (status, Json(json!({ "error": { "code": code } }))).into_response()
}

fn storage_unavailable(error_value: &StorageError) -> Response {
    // Category only: adapter text may hold paths or SQL.
    tracing::warn!(
        kind = std::any::type_name_of_val(error_value),
        "monitoring read failed"
    );
    error(StatusCode::SERVICE_UNAVAILABLE, "storage_unavailable")
}

async fn dispatch(
    State(state): State<ApiState>,
    method: Method,
    Path(path): Path<String>,
    headers: HeaderMap,
    RawQuery(query): RawQuery,
) -> Response {
    if method != Method::GET {
        return error(StatusCode::METHOD_NOT_ALLOWED, "method_not_allowed");
    }
    let route = match path.as_str() {
        "overview" => Route::Overview,
        "markets" => Route::Markets,
        "alerts" => Route::Alerts,
        "notifications" => Route::Notifications,
        "history" => Route::History,
        "incidents" => Route::Incidents,
        _ => return error(StatusCode::NOT_FOUND, "not_found"),
    };
    match state.auth.authorize(&headers).await {
        Decision::Allowed => {}
        Decision::Unauthenticated => return error(StatusCode::UNAUTHORIZED, "unauthenticated"),
        Decision::Denied => return error(StatusCode::FORBIDDEN, "forbidden"),
    }
    let params = match Params::parse(query.as_deref()) {
        Some(p) => p,
        None => return error(StatusCode::BAD_REQUEST, "invalid_query"),
    };
    match route {
        Route::Overview => overview(&state, &params).await,
        Route::Markets => markets(&state, &params).await,
        Route::Alerts => alerts(&state, &params).await,
        Route::Notifications => notifications(&state, &params).await,
        Route::History => history(&state, &params).await,
        Route::Incidents => incidents(&state, &params).await,
    }
}

#[derive(Clone, Copy)]
enum Route {
    Overview,
    Markets,
    Alerts,
    Notifications,
    History,
    Incidents,
}

/// Query parameters; a repeated key is invalid.
struct Params(Vec<(String, String)>);

impl Params {
    fn parse(query: Option<&str>) -> Option<Self> {
        let pairs: Vec<(String, String)> =
            url::form_urlencoded::parse(query.unwrap_or("").as_bytes())
                .map(|(k, v)| (k.into_owned(), v.into_owned()))
                .collect();
        let mut seen: Vec<&str> = pairs.iter().map(|(k, _)| k.as_str()).collect();
        seen.sort_unstable();
        let unique = seen.windows(2).all(|w| w[0] != w[1]);
        unique.then_some(Self(pairs))
    }

    /// `Some(allowed)` when every key is in `allowed`.
    fn only(&self, allowed: &[&str]) -> bool {
        self.0.iter().all(|(k, _)| allowed.contains(&k.as_str()))
    }

    fn get(&self, key: &str) -> Option<&str> {
        self.0
            .iter()
            .find(|(k, _)| k == key)
            .map(|(_, v)| v.as_str())
    }
}

fn label<T: Serialize>(value: &T) -> Value {
    serde_json::to_value(value).unwrap_or(Value::Null)
}

fn time(ms: Option<UnixMillis>) -> Value {
    ms.map_or(Value::Null, |t| Value::String(rfc3339::format(t)))
}

/// What every report starts with: the stored sample's own time, never replaced by the read time.
struct Envelope {
    checked_at: Option<UnixMillis>,
    status: Value,
    reasons: Vec<Value>,
    stale: bool,
    age_secs: Option<u64>,
}

fn envelope(current: Option<&Current>, now: UnixMillis) -> Envelope {
    let Some(current) = current else {
        return Envelope {
            checked_at: None,
            status: label(&Status::Unknown),
            reasons: vec![json!("evidence_missing")],
            stale: false,
            age_secs: None,
        };
    };
    let age_ms =
        u64::try_from(now.as_i64().saturating_sub(current.sampled_at.as_i64())).unwrap_or(0);
    let stale = Duration::from_millis(age_ms) > MAX_SAMPLE_AGE;
    let a = &current.assessment;
    let (status, reasons) = if stale {
        (Status::Unknown, vec![json!("evidence_stale")])
    } else {
        (a.status, a.reasons.iter().map(label).collect())
    };
    Envelope {
        checked_at: Some(a.checked_at),
        status: label(&status),
        reasons,
        stale,
        age_secs: Some(age_ms / 1000),
    }
}

fn base(env: &Envelope) -> serde_json::Map<String, Value> {
    let mut m = serde_json::Map::new();
    m.insert("schema_version".into(), json!(SCHEMA_VERSION));
    m.insert("checked_at".into(), time(env.checked_at));
    m.insert("status".into(), env.status.clone());
    m.insert("reasons".into(), Value::Array(env.reasons.clone()));
    m.insert("stale".into(), json!(env.stale));
    m.insert("sample_age_seconds".into(), json!(env.age_secs));
    m
}

fn counts<K: Serialize>(map: &BTreeMap<K, u64>) -> Value {
    let mut out = serde_json::Map::new();
    for (k, v) in map {
        if let Value::String(name) = label(k) {
            out.insert(name, json!(v));
        }
    }
    Value::Object(out)
}

fn stage_view(s: &kernel::StageAssessment, stale: bool) -> Value {
    json!({
        "stage": s.stage.name(),
        "status": label(&if stale { Status::Unknown } else { s.status }),
        "reasons": s.reasons.iter().map(label).collect::<Vec<_>>(),
        "expected": s.expected,
        "current": s.current,
        "outstanding": counts(&s.outstanding),
        "oldest_due_age_seconds": s.oldest_due_age_secs,
        "last_success_at": time(s.last_success),
        "observed_at": time(s.observed_at),
        "outcomes_24h": counts(&s.outcomes),
    })
}

fn platform_view(p: &kernel::PlatformAssessment, stale: bool) -> Value {
    json!({
        "status": label(&if stale { Status::Unknown } else { p.status }),
        "reasons": p.reasons.iter().map(label).collect::<Vec<_>>(),
        "dependencies": p.dependencies.iter().map(|d| json!({
            "dependency": label(&d.dependency),
            "available": d.available,
            "required": d.required,
        })).collect::<Vec<_>>(),
        "oldest_due_age_seconds": p.oldest_due_age_secs,
        "last_esi_success_at": time(p.last_esi_success),
        "observed_at": time(p.observed_at),
    })
}

fn stage_of(current: Option<&Current>, stage: kernel::Stage) -> Option<&kernel::StageAssessment> {
    current.and_then(|c| c.assessment.stages.iter().find(|s| s.stage == stage))
}

async fn read_current(state: &ApiState) -> Result<Option<Current>, Response> {
    state
        .reads
        .current()
        .await
        .map_err(|e| storage_unavailable(&e))
}

async fn overview(state: &ApiState, params: &Params) -> Response {
    if !params.only(&[]) {
        return error(StatusCode::BAD_REQUEST, "invalid_query");
    }
    let now = state.clock.now();
    let current = match read_current(state).await {
        Ok(c) => c,
        Err(r) => return r,
    };
    let open = match state.reads.open_counts().await {
        Ok(o) => o,
        Err(e) => return storage_unavailable(&e),
    };
    let from = UnixMillis(now.as_i64() - DAY_MS);
    let buckets = match state.reads.history(from, now).await {
        Ok(b) => b,
        Err(e) => return storage_unavailable(&e),
    };
    let env = envelope(current.as_ref(), now);
    let mut m = base(&env);
    m.insert(
        "stages".into(),
        Value::Array(
            current
                .iter()
                .flat_map(|c| c.assessment.stages.iter())
                .map(|s| stage_view(s, env.stale))
                .collect(),
        ),
    );
    m.insert(
        "platform".into(),
        current.as_ref().map_or(Value::Null, |c| {
            platform_view(&c.assessment.platform, env.stale)
        }),
    );
    m.insert(
        "open_incidents".into(),
        json!({
            "degraded": open.get(&Status::Degraded).copied().unwrap_or(0),
            "failing": open.get(&Status::Failing).copied().unwrap_or(0),
        }),
    );
    m.insert(
        "delivery_outcomes_24h".into(),
        stage_of(current.as_ref(), kernel::Stage::Delivery)
            .map_or(json!({}), |s| counts(&s.outcomes)),
    );
    let with_samples = buckets.iter().filter(|b| b.coverage.is_some()).count();
    m.insert(
        "coverage_24h".into(),
        json!({
            "expected_buckets": buckets.len(),
            "buckets_with_samples": with_samples,
            "complete_buckets": buckets.iter().filter(|b| b.complete()).count(),
            "gap_buckets": buckets.len() - with_samples,
            "samples": buckets.iter().filter_map(|b| b.coverage.as_ref()).map(|c| c.samples).sum::<u64>(),
            "unknown_samples": buckets.iter().filter_map(|b| b.coverage.as_ref()).map(|c| c.unknown_samples).sum::<u64>(),
        }),
    );
    Json(Value::Object(m)).into_response()
}

async fn stage_report(
    state: &ApiState,
    params: &Params,
    stage: kernel::Stage,
    extra: impl FnOnce(&mut serde_json::Map<String, Value>, Option<&Current>),
) -> Response {
    if !params.only(&[]) {
        return error(StatusCode::BAD_REQUEST, "invalid_query");
    }
    let now = state.clock.now();
    let current = match read_current(state).await {
        Ok(c) => c,
        Err(r) => return r,
    };
    let env = envelope(current.as_ref(), now);
    let mut m = base(&env);
    m.insert(
        "stage".into(),
        stage_of(current.as_ref(), stage).map_or(Value::Null, |s| stage_view(s, env.stale)),
    );
    extra(&mut m, current.as_ref());
    Json(Value::Object(m)).into_response()
}

async fn markets(state: &ApiState, params: &Params) -> Response {
    stage_report(state, params, kernel::Stage::Collection, |m, c| {
        m.insert(
            "last_esi_success_at".into(),
            time(c.and_then(|c| c.assessment.platform.last_esi_success)),
        );
    })
    .await
}

async fn alerts(state: &ApiState, params: &Params) -> Response {
    stage_report(state, params, kernel::Stage::Evaluation, |m, c| {
        let lag = stage_of(c, kernel::Stage::Evaluation).and_then(|s| s.oldest_due_age_secs);
        m.insert("evaluation_lag_seconds".into(), json!(lag));
        let delivery = stage_of(c, kernel::Stage::Delivery);
        let outcome = |o: kernel::Outcome| delivery.and_then(|d| d.outcomes.get(&o).copied());
        m.insert(
            "suppressed_24h".into(),
            json!(outcome(kernel::Outcome::Suppressed)),
        );
        // Counted by when each crossing was created, so a crossing still being delivered counts
        // and an old one that finishes now does not.
        m.insert(
            "crossings_24h".into(),
            json!(delivery.and_then(|d| d.crossings)),
        );
    })
    .await
}

async fn notifications(state: &ApiState, params: &Params) -> Response {
    stage_report(state, params, kernel::Stage::Delivery, |m, c| {
        let delivery = stage_of(c, kernel::Stage::Delivery);
        m.insert(
            "outcomes_24h".into(),
            delivery.map_or(json!({}), |d| counts(&d.outcomes)),
        );
        m.insert(
            "retries_scheduled".into(),
            json!(delivery.map(|d| d
                .outstanding
                .get(&kernel::ReasonCode::DeliveryRetryScheduled)
                .copied()
                .unwrap_or(0))),
        );
    })
    .await
}

fn history_bucket(b: &HistoryBucket) -> Value {
    let series: serde_json::Map<String, Value> = b
        .series
        .iter()
        .map(|s| {
            (
                s.series.clone(),
                json!({
                    "last_status": label(&s.last_status),
                    "worst_status": label(&s.worst_status),
                    "expected": s.expected,
                    "current": s.current,
                    "outstanding": s.outstanding,
                    "oldest_due_age_seconds": s.oldest_due_age_secs,
                    "outcomes_24h": counts(&s.outcomes),
                }),
            )
        })
        .collect();
    let c = b.coverage.as_ref();
    json!({
        "start": rfc3339::format(b.bucket_start),
        "gap": c.is_none(),
        "complete": b.complete(),
        "samples": c.map_or(0, |c| c.samples),
        "unknown_samples": c.map_or(0, |c| c.unknown_samples),
        "max_gap_seconds": c.map(|c| c.max_gap_ms / 1000),
        "first_sampled_at": time(c.map(|c| c.first_sampled_at)),
        "last_sampled_at": time(c.map(|c| c.last_sampled_at)),
        "series": Value::Object(series),
    })
}

async fn history(state: &ApiState, params: &Params) -> Response {
    if !params.only(&["from", "to"]) {
        return error(StatusCode::BAD_REQUEST, "invalid_query");
    }
    let now = state.clock.now();
    let bad = || error(StatusCode::BAD_REQUEST, "invalid_range");
    let to = match params.get("to").map(rfc3339::parse) {
        Some(Some(t)) => t,
        Some(None) => return bad(),
        None => now,
    };
    let from = match params.get("from").map(rfc3339::parse) {
        Some(Some(t)) => t,
        Some(None) => return bad(),
        None => UnixMillis(to.as_i64() - DAY_MS),
    };
    if to.as_i64() <= from.as_i64() || to.as_i64() - from.as_i64() > monitoring::MAX_RANGE_MS {
        return bad();
    }
    let buckets = match state.reads.history(from, to).await {
        Ok(b) => b,
        Err(e) => return storage_unavailable(&e),
    };
    let current = match read_current(state).await {
        Ok(c) => c,
        Err(r) => return r,
    };
    let env = envelope(current.as_ref(), now);
    let mut m = base(&env);
    m.insert("from".into(), time(Some(from)));
    m.insert("to".into(), time(Some(to)));
    m.insert("bucket_seconds".into(), json!(BUCKET_MS / 1000));
    m.insert(
        "buckets".into(),
        Value::Array(buckets.iter().map(history_bucket).collect()),
    );
    Json(Value::Object(m)).into_response()
}

fn parse_limit(raw: Option<&str>) -> Option<u32> {
    match raw {
        None => Some(DEFAULT_INCIDENT_LIMIT),
        Some(s) if !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit()) => s
            .parse::<u32>()
            .ok()
            .filter(|n| (1..=MAX_INCIDENT_LIMIT).contains(n)),
        Some(_) => None,
    }
}

fn parse_cursor(raw: Option<&str>) -> Option<Option<i64>> {
    match raw {
        None => Some(None),
        Some(s) if !s.is_empty() && s.bytes().all(|b| b.is_ascii_digit()) => {
            s.parse::<i64>().ok().filter(|n| *n > 0).map(Some)
        }
        Some(_) => None,
    }
}

async fn incidents(state: &ApiState, params: &Params) -> Response {
    if !params.only(&["cursor", "limit"]) {
        return error(StatusCode::BAD_REQUEST, "invalid_query");
    }
    let Some(limit) = parse_limit(params.get("limit")) else {
        return error(StatusCode::BAD_REQUEST, "invalid_limit");
    };
    let Some(before) = parse_cursor(params.get("cursor")) else {
        return error(StatusCode::BAD_REQUEST, "invalid_cursor");
    };
    let now = state.clock.now();
    let rows = match state.reads.incidents(before, limit).await {
        Ok(r) => r,
        Err(e) => return storage_unavailable(&e),
    };
    let current = match read_current(state).await {
        Ok(c) => c,
        Err(r) => return r,
    };
    let env = envelope(current.as_ref(), now);
    let next = (rows.len() == limit as usize)
        .then(|| rows.last().map(|i| i.id.to_string()))
        .flatten();
    let mut m = base(&env);
    m.insert(
        "incidents".into(),
        Value::Array(
            rows.iter()
                .map(|i| {
                    json!({
                        "id": i.id.to_string(),
                        "component": i.component,
                        "reason": label(&i.reason),
                        "severity": label(&i.severity),
                        "affected": i.affected,
                        "opened_at": time(Some(i.opened_at)),
                        "updated_at": time(Some(i.updated_at)),
                        "resolved_at": time(i.resolved_at),
                    })
                })
                .collect(),
        ),
    );
    m.insert("next_cursor".into(), json!(next));
    Json(Value::Object(m)).into_response()
}

/// UTC timestamps as `YYYY-MM-DDTHH:MM:SSZ`. Only that form (or `+00:00`) is accepted.
pub mod rfc3339 {
    use kernel::UnixMillis;

    /// Days since 1970-01-01 of a civil date (proleptic Gregorian).
    fn days_from_civil(y: i64, m: i64, d: i64) -> i64 {
        let y = if m <= 2 { y - 1 } else { y };
        let era = y.div_euclid(400);
        let yoe = y - era * 400;
        let mp = (m + 9) % 12;
        let doy = (153 * mp + 2) / 5 + d - 1;
        let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
        era * 146_097 + doe - 719_468
    }

    fn civil_from_days(z: i64) -> (i64, i64, i64) {
        let z = z + 719_468;
        let era = z.div_euclid(146_097);
        let doe = z - era * 146_097;
        let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
        let y = yoe + era * 400;
        let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
        let mp = (5 * doy + 2) / 153;
        let d = doy - (153 * mp + 2) / 5 + 1;
        let m = if mp < 10 { mp + 3 } else { mp - 9 };
        (if m <= 2 { y + 1 } else { y }, m, d)
    }

    fn days_in_month(y: i64, m: i64) -> i64 {
        match m {
            1 | 3 | 5 | 7 | 8 | 10 | 12 => 31,
            4 | 6 | 9 | 11 => 30,
            _ if (y % 4 == 0 && y % 100 != 0) || y % 400 == 0 => 29,
            _ => 28,
        }
    }

    /// Whole seconds; milliseconds are dropped.
    #[must_use]
    pub fn format(at: UnixMillis) -> String {
        let secs = at.as_i64().div_euclid(1000);
        let (y, m, d) = civil_from_days(secs.div_euclid(86_400));
        let rem = secs.rem_euclid(86_400);
        format!(
            "{y:04}-{m:02}-{d:02}T{:02}:{:02}:{:02}Z",
            rem / 3600,
            rem % 3600 / 60,
            rem % 60
        )
    }

    #[must_use]
    pub fn parse(text: &str) -> Option<UnixMillis> {
        let body = text
            .strip_suffix('Z')
            .or_else(|| text.strip_suffix("+00:00"))?;
        let b = body.as_bytes();
        if b.len() != 19
            || b[4] != b'-'
            || b[7] != b'-'
            || b[10] != b'T'
            || b[13] != b':'
            || b[16] != b':'
        {
            return None;
        }
        let num = |range: std::ops::Range<usize>| -> Option<i64> {
            let part = &body[range];
            part.bytes()
                .all(|c| c.is_ascii_digit())
                .then(|| part.parse().ok())
                .flatten()
        };
        let (y, m, d) = (num(0..4)?, num(5..7)?, num(8..10)?);
        let (hh, mm, ss) = (num(11..13)?, num(14..16)?, num(17..19)?);
        if !(1..=12).contains(&m)
            || d < 1
            || d > days_in_month(y, m)
            || hh > 23
            || mm > 59
            || ss > 59
        {
            return None;
        }
        let secs = days_from_civil(y, m, d) * 86_400 + hh * 3600 + mm * 60 + ss;
        Some(UnixMillis(secs * 1000))
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::sync::atomic::{AtomicU32, Ordering};
    use std::sync::Arc;
    use std::time::Duration;

    use axum::body::Body;
    use axum::http::{header, Method, Request, StatusCode};
    use futures_util::future::BoxFuture;
    use kernel::{
        assess, Clock, Dependency, DependencyCheck, Evidence, ManualClock, Outcome,
        PlatformEvidence, ReasonCode, StageEvidence, Thresholds, UnixMillis,
    };
    use platform_storage::monitoring::{Current, HistoryBucket, Incident};
    use platform_storage::testing::TestDb;
    use platform_storage::{monitoring, Database, StorageError};
    use serde_json::Value;
    use tower::ServiceExt;

    use super::*;

    /// 2027-01-16 00:00:00 UTC.
    const DAY: i64 = 1_800_057_600_000;
    const MIN: i64 = 60_000;

    // ---- authorization: injected, tests only ----

    /// `x-test-role: admin` is allowed, any other role is denied, no header is unauthenticated.
    struct HeaderRole;

    impl AdminAuthorizer for HeaderRole {
        fn authorize<'a>(&'a self, headers: &'a axum::http::HeaderMap) -> BoxFuture<'a, Decision> {
            let decision = match headers.get("x-test-role").and_then(|v| v.to_str().ok()) {
                Some("admin") => Decision::Allowed,
                Some(_) => Decision::Denied,
                None => Decision::Unauthenticated,
            };
            Box::pin(async move { decision })
        }
    }

    // ---- storage: real SQLite, or a failing/counting wrapper ----

    struct Counting {
        inner: SqliteReads,
        reads: AtomicU32,
        fail: bool,
    }

    impl Counting {
        fn hit(&self) -> Result<(), StorageError> {
            self.reads.fetch_add(1, Ordering::SeqCst);
            if self.fail {
                Err(StorageError::Query("secret sqlite detail /var/db".into()))
            } else {
                Ok(())
            }
        }
    }

    impl MonitoringReads for Counting {
        fn current(&self) -> BoxFuture<'_, Result<Option<Current>, StorageError>> {
            Box::pin(async move {
                self.hit()?;
                self.inner.current().await
            })
        }
        fn history(
            &self,
            from: UnixMillis,
            to: UnixMillis,
        ) -> BoxFuture<'_, Result<Vec<HistoryBucket>, StorageError>> {
            Box::pin(async move {
                self.hit()?;
                self.inner.history(from, to).await
            })
        }
        fn incidents(
            &self,
            before: Option<i64>,
            limit: u32,
        ) -> BoxFuture<'_, Result<Vec<Incident>, StorageError>> {
            Box::pin(async move {
                self.hit()?;
                self.inner.incidents(before, limit).await
            })
        }
        fn open_counts(
            &self,
        ) -> BoxFuture<'_, Result<BTreeMap<kernel::Status, u64>, StorageError>> {
            Box::pin(async move {
                self.hit()?;
                self.inner.open_counts().await
            })
        }
    }

    struct Rig {
        db: Database,
        _t: TestDb,
        clock: Arc<ManualClock>,
        store: Arc<Counting>,
        app: axum::Router,
    }

    async fn rig_with(fail: bool) -> Rig {
        let t = TestDb::migrated().await;
        let db = t.db.clone();
        let clock = Arc::new(ManualClock::new(UnixMillis(DAY + 10 * MIN)));
        let store = Arc::new(Counting {
            inner: SqliteReads::new(db.clone()),
            reads: AtomicU32::new(0),
            fail,
        });
        let app = router(Arc::new(HeaderRole), store.clone(), clock.clone());
        Rig {
            db,
            _t: t,
            clock,
            store,
            app,
        }
    }

    async fn rig() -> Rig {
        rig_with(false).await
    }

    fn th() -> Thresholds {
        Thresholds::new(Duration::from_secs(300), Duration::from_secs(900))
    }
    fn at(ms: i64) -> UnixMillis {
        UnixMillis(ms)
    }
    fn stage(now: i64, expected: u64, current: u64) -> StageEvidence {
        StageEvidence {
            crossings: None,
            due_units: BTreeMap::new(),
            observed_at: at(now),
            expected,
            current,
            outstanding: BTreeMap::new(),
            oldest_due_since: None,
            last_success: Some(at(now - 30_000)),
            outcomes: BTreeMap::new(),
        }
    }
    fn platform(now: i64) -> PlatformEvidence {
        let check = |dependency, required| DependencyCheck {
            dependency,
            available: Some(true),
            required,
        };
        PlatformEvidence {
            observed_at: at(now),
            dependencies: vec![
                check(Dependency::Sqlite, true),
                check(Dependency::Redis, true),
                check(Dependency::Gateway, false),
            ],
            oldest_due_since: None,
            last_esi_success: Some(at(now - 20_000)),
        }
    }
    /// Healthy, with a stalled evaluation stage when `stalled`.
    fn assessment(now: i64, stalled: bool) -> kernel::Assessment {
        let mut evaluation = stage(now, 3, 3);
        if stalled {
            evaluation.current = 1;
            evaluation.outstanding.insert(ReasonCode::AlertPending, 2);
            evaluation.oldest_due_since = Some(at(now - 200_000));
        }
        let mut delivery = stage(now, 4, 4);
        delivery.outcomes.insert(Outcome::Sent, 3);
        delivery.outcomes.insert(Outcome::Suppressed, 1);
        // Six crossings were created in the window; only four deliveries have finished.
        delivery.crossings = Some(6);
        assess(
            at(now),
            &Evidence {
                collection: Some(stage(now, 2, 2)),
                evaluation: Some(evaluation),
                delivery: Some(delivery),
                platform: Some(platform(now)),
            },
            &th(),
        )
    }
    async fn record(r: &Rig, now: i64, stalled: bool) {
        monitoring::record(&r.db, at(now), &assessment(now, stalled))
            .await
            .unwrap();
    }

    async fn call(
        r: &Rig,
        method: Method,
        uri: &str,
        role: Option<&str>,
    ) -> (StatusCode, axum::http::HeaderMap, Value) {
        let mut req = Request::builder().method(method).uri(uri);
        if let Some(role) = role {
            req = req.header("x-test-role", role);
        }
        let resp = r
            .app
            .clone()
            .oneshot(req.body(Body::empty()).unwrap())
            .await
            .unwrap();
        let (parts, body) = resp.into_parts();
        let bytes = axum::body::to_bytes(body, 1 << 20).await.unwrap();
        let json = serde_json::from_slice(&bytes).unwrap_or(Value::Null);
        (parts.status, parts.headers, json)
    }

    async fn get(r: &Rig, uri: &str) -> (StatusCode, axum::http::HeaderMap, Value) {
        call(r, Method::GET, uri, Some("admin")).await
    }

    const ROUTES: [&str; 6] = [
        "/api/v1/monitoring/overview",
        "/api/v1/monitoring/markets",
        "/api/v1/monitoring/alerts",
        "/api/v1/monitoring/notifications",
        "/api/v1/monitoring/history",
        "/api/v1/monitoring/incidents",
    ];

    // ---- authorization boundary ----

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn every_route_needs_authentication_and_admin_rights_before_any_read() {
        let r = rig().await;
        record(&r, DAY + 10 * MIN, false).await;
        for route in ROUTES {
            let (status, headers, body) = call(&r, Method::GET, route, None).await;
            assert_eq!(status, StatusCode::UNAUTHORIZED, "{route}");
            assert_eq!(body["error"]["code"], "unauthenticated");
            assert_eq!(headers[header::CACHE_CONTROL], "no-store");
            let (status, _, body) = call(&r, Method::GET, route, Some("member")).await;
            assert_eq!(status, StatusCode::FORBIDDEN, "{route}");
            assert_eq!(body["error"]["code"], "forbidden");
        }
        assert_eq!(
            r.store.reads.load(Ordering::SeqCst),
            0,
            "no read before authorization"
        );
        for route in ROUTES {
            let (status, _, _) = get(&r, route).await;
            assert_eq!(status, StatusCode::OK, "{route}");
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn only_get_is_allowed_and_nothing_is_cacheable() {
        let r = rig().await;
        for method in [Method::POST, Method::PUT, Method::DELETE, Method::PATCH] {
            let (status, headers, _) = call(&r, method, ROUTES[0], Some("admin")).await;
            assert_eq!(status, StatusCode::METHOD_NOT_ALLOWED);
            assert_eq!(headers[header::CACHE_CONTROL], "no-store");
        }
        let (status, headers, _) = get(&r, "/api/v1/monitoring/nope").await;
        assert_eq!(status, StatusCode::NOT_FOUND);
        assert_eq!(headers[header::CACHE_CONTROL], "no-store");
        for route in ROUTES {
            let (_, headers, _) = get(&r, route).await;
            assert_eq!(headers[header::CACHE_CONTROL], "no-store", "{route}");
        }
    }

    // ---- reports ----

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn before_the_first_sample_the_report_is_unknown_and_empty() {
        let r = rig().await;
        for route in &ROUTES[..4] {
            let (status, _, body) = get(&r, route).await;
            assert_eq!(status, StatusCode::OK, "{route}");
            assert_eq!(body["schema_version"], 1);
            assert_eq!(body["checked_at"], Value::Null);
            assert_eq!(body["status"], "unknown");
            assert_eq!(body["reasons"], serde_json::json!(["evidence_missing"]));
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn a_stale_sample_is_unknown_with_its_original_timestamp() {
        let r = rig().await;
        record(&r, DAY + 10 * MIN, false).await;
        r.clock.advance(Duration::from_secs(121));
        let (status, _, body) = get(&r, "/api/v1/monitoring/overview").await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(body["status"], "unknown");
        assert!(body["reasons"]
            .as_array()
            .unwrap()
            .contains(&"evidence_stale".into()));
        assert_eq!(body["checked_at"], "2027-01-16T00:10:00Z");
        assert_eq!(body["stale"], true);
        assert_eq!(body["sample_age_seconds"], 121);
        // Exactly at the limit the sample is still current.
        let r2 = rig().await;
        record(&r2, DAY + 10 * MIN, false).await;
        r2.clock.advance(Duration::from_secs(120));
        let (_, _, body) = get(&r2, "/api/v1/monitoring/overview").await;
        assert_eq!(body["status"], "healthy");
        assert_eq!(body["stale"], false);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn overview_summarises_stages_platform_incidents_outcomes_and_coverage() {
        let r = rig().await;
        record(&r, DAY + 9 * MIN, true).await;
        record(&r, DAY + 10 * MIN, true).await;
        let (_, _, body) = get(&r, "/api/v1/monitoring/overview").await;
        assert_eq!(body["status"], "failing");
        assert_eq!(body["checked_at"], "2027-01-16T00:10:00Z");
        let stages = body["stages"].as_array().unwrap();
        assert_eq!(stages.len(), 3);
        let eval = stages.iter().find(|s| s["stage"] == "evaluation").unwrap();
        assert_eq!(eval["status"], "failing");
        assert_eq!(eval["expected"], 3);
        assert_eq!(eval["current"], 1);
        assert_eq!(eval["outstanding"]["alert_pending"], 2);
        assert_eq!(eval["oldest_due_age_seconds"], 200);
        let platform = &body["platform"];
        assert_eq!(platform["status"], "healthy");
        assert_eq!(platform["dependencies"][0]["dependency"], "sqlite");
        assert_eq!(platform["dependencies"][0]["available"], true);
        assert_eq!(body["open_incidents"]["failing"], 1);
        assert_eq!(body["open_incidents"]["degraded"], 0);
        assert_eq!(body["delivery_outcomes_24h"]["sent"], 3);
        assert_eq!(body["delivery_outcomes_24h"]["suppressed"], 1);
        let coverage = &body["coverage_24h"];
        // The range ends at 00:10, so it covers yesterday's 00:00 bucket through today's: 97
        // bucket starts, not 96. The totals must describe the same buckets.
        assert_eq!(coverage["expected_buckets"], 97);
        assert_eq!(coverage["samples"], 2);
        let with_samples = coverage["buckets_with_samples"].as_u64().unwrap();
        let gaps = coverage["gap_buckets"].as_u64().unwrap();
        assert!(with_samples >= 1);
        assert_eq!(with_samples + gaps, 97, "every bucket is a sample or a gap");
        assert!(coverage["complete_buckets"].as_u64().unwrap() <= with_samples);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn stage_routes_return_their_own_stage_only() {
        let r = rig().await;
        record(&r, DAY + 10 * MIN, true).await;
        let (_, _, markets) = get(&r, "/api/v1/monitoring/markets").await;
        assert_eq!(markets["stage"]["stage"], "collection");
        assert_eq!(markets["stage"]["expected"], 2);
        assert_eq!(markets["last_esi_success_at"], "2027-01-16T00:09:40Z");
        let (_, _, alerts) = get(&r, "/api/v1/monitoring/alerts").await;
        assert_eq!(alerts["stage"]["stage"], "evaluation");
        assert_eq!(alerts["stage"]["outstanding"]["alert_pending"], 2);
        assert_eq!(alerts["evaluation_lag_seconds"], 200);
        assert_eq!(alerts["suppressed_24h"], 1);
        assert_eq!(
            alerts["crossings_24h"], 6,
            "crossings are counted by creation, not by finished deliveries"
        );
        let (_, _, notifications) = get(&r, "/api/v1/monitoring/notifications").await;
        assert_eq!(notifications["stage"]["stage"], "delivery");
        assert_eq!(notifications["outcomes_24h"]["sent"], 3);
        assert_eq!(notifications["retries_scheduled"], 0);
    }

    // ---- history ----

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn history_defaults_to_the_last_day_and_marks_gaps_explicitly() {
        let r = rig().await;
        record(&r, DAY + 9 * MIN, false).await;
        record(&r, DAY + 10 * MIN, false).await;
        let (status, _, body) = get(&r, "/api/v1/monitoring/history").await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(body["bucket_seconds"], 900);
        assert_eq!(body["to"], "2027-01-16T00:10:00Z");
        assert_eq!(body["from"], "2027-01-15T00:10:00Z");
        let buckets = body["buckets"].as_array().unwrap();
        assert!(buckets.len() == 96 || buckets.len() == 97);
        let starts: Vec<&str> = buckets
            .iter()
            .map(|b| b["start"].as_str().unwrap())
            .collect();
        let mut sorted = starts.clone();
        sorted.sort_unstable();
        assert_eq!(starts, sorted, "ascending");
        let last = buckets.last().unwrap();
        assert_eq!(last["start"], "2027-01-16T00:00:00Z");
        assert_eq!(last["gap"], false);
        assert_eq!(last["samples"], 2);
        assert_eq!(last["series"]["overall"]["last_status"], "healthy");
        let first = &buckets[0];
        assert_eq!(first["gap"], true);
        assert_eq!(first["samples"], 0);
        assert_eq!(first["complete"], false);
        assert_eq!(first["series"], serde_json::json!({}));
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn history_range_is_half_open_and_bounded() {
        let r = rig().await;
        let (_, _, one) = get(
            &r,
            "/api/v1/monitoring/history?from=2027-01-16T00:00:00Z&to=2027-01-16T00:15:00Z",
        )
        .await;
        assert_eq!(
            one["buckets"].as_array().unwrap().len(),
            1,
            "`to` is exclusive"
        );
        let (status, _, seven) = get(
            &r,
            "/api/v1/monitoring/history?from=2027-01-09T00:00:00Z&to=2027-01-16T00:00:00Z",
        )
        .await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(seven["buckets"].as_array().unwrap().len(), 672);
        for bad in [
            "from=2027-01-09T00:00:00Z&to=2027-01-16T00:00:01Z",
            "from=2027-01-16T00:15:00Z&to=2027-01-16T00:00:00Z",
            "from=2027-01-16T00:00:00Z&to=2027-01-16T00:00:00Z",
            "from=yesterday&to=2027-01-16T00:00:00Z",
            "from=2027-01-16T00:00:00%2B01:00&to=2027-01-17T00:00:00Z",
            "to=2027-13-45T00:00:00Z",
        ] {
            let (status, _, body) = get(&r, &format!("/api/v1/monitoring/history?{bad}")).await;
            assert_eq!(status, StatusCode::BAD_REQUEST, "{bad}");
            assert_eq!(body["error"]["code"], "invalid_range", "{bad}");
        }
        let (status, _, body) = get(&r, "/api/v1/monitoring/history?size=5").await;
        assert_eq!(status, StatusCode::BAD_REQUEST);
        assert_eq!(body["error"]["code"], "invalid_query");
    }

    // ---- incidents ----

    async fn open_three_incidents(r: &Rig) {
        let now = DAY + 10 * MIN;
        let lagging = |reason, age: i64| {
            let mut s = stage(now, 2, 1);
            s.outstanding.insert(reason, 1);
            s.oldest_due_since = Some(at(now - age * 1000));
            s
        };
        let a = assess(
            at(now),
            &Evidence {
                collection: Some(lagging(ReasonCode::MarketStale, 1000)),
                evaluation: Some(lagging(ReasonCode::AlertPending, 200)),
                delivery: Some(lagging(ReasonCode::DeliveryOverdue, 400)),
                platform: Some(platform(now)),
            },
            &th(),
        );
        monitoring::record(&r.db, at(now), &a).await.unwrap();
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn incidents_page_newest_first_with_a_cursor() {
        let r = rig().await;
        open_three_incidents(&r).await;
        let (status, _, first) = get(&r, "/api/v1/monitoring/incidents?limit=2").await;
        assert_eq!(status, StatusCode::OK);
        let items = first["incidents"].as_array().unwrap();
        assert_eq!(items.len(), 2);
        assert_eq!(items[0]["resolved_at"], Value::Null);
        assert_eq!(items[0]["opened_at"], "2027-01-16T00:10:00Z");
        assert!(items[0]["severity"].is_string());
        assert!(items[0]["affected"].is_u64());
        let cursor = first["next_cursor"].as_str().unwrap().to_owned();
        let (_, _, second) = get(
            &r,
            &format!("/api/v1/monitoring/incidents?limit=2&cursor={cursor}"),
        )
        .await;
        assert_eq!(second["incidents"].as_array().unwrap().len(), 1);
        assert_eq!(second["next_cursor"], Value::Null);
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn bad_cursors_and_limits_are_rejected_before_any_read() {
        let r = rig().await;
        for cursor in ["abc", "0", "-5", "1e3", "99999999999999999999", ""] {
            let (status, _, body) =
                get(&r, &format!("/api/v1/monitoring/incidents?cursor={cursor}")).await;
            assert_eq!(status, StatusCode::BAD_REQUEST, "cursor {cursor:?}");
            assert_eq!(body["error"]["code"], "invalid_cursor");
        }
        for limit in ["0", "101", "x", "-1", ""] {
            let (status, _, body) =
                get(&r, &format!("/api/v1/monitoring/incidents?limit={limit}")).await;
            assert_eq!(status, StatusCode::BAD_REQUEST, "limit {limit:?}");
            assert_eq!(body["error"]["code"], "invalid_limit");
        }
        assert_eq!(r.store.reads.load(Ordering::SeqCst), 0);
        let (status, _, _) = get(&r, "/api/v1/monitoring/incidents?limit=100").await;
        assert_eq!(status, StatusCode::OK);
    }

    // ---- failure, redaction, side effects ----

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn storage_failure_is_503_with_a_safe_code_only() {
        let r = rig_with(true).await;
        for route in ROUTES {
            let (status, headers, body) = get(&r, route).await;
            assert_eq!(status, StatusCode::SERVICE_UNAVAILABLE, "{route}");
            assert_eq!(body["error"]["code"], "storage_unavailable");
            assert_eq!(headers[header::CACHE_CONTROL], "no-store");
            let text = body.to_string();
            assert!(
                !text.contains("secret") && !text.contains("/var/db"),
                "{text}"
            );
        }
    }

    fn keys(value: &Value, out: &mut Vec<String>) {
        match value {
            Value::Object(map) => {
                for (k, v) in map {
                    out.push(k.clone());
                    keys(v, out);
                }
            }
            Value::Array(items) => items.iter().for_each(|v| keys(v, out)),
            _ => {}
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn responses_carry_aggregates_only() {
        let r = rig().await;
        open_three_incidents(&r).await;
        record(&r, DAY + 10 * MIN + 1, true).await;
        for route in ROUTES {
            let (_, _, body) = get(&r, route).await;
            let mut found = Vec::new();
            keys(&body, &mut found);
            for key in &found {
                for banned in [
                    "user",
                    "workspace",
                    "character",
                    "token",
                    "secret",
                    "email",
                    "discord",
                    "message",
                    "error_text",
                ] {
                    assert!(!key.contains(banned), "{route} exposes {key}");
                }
            }
        }
    }

    #[tokio::test]
    #[ignore = "needs TEST_POSTGRES_URL"]
    async fn reading_never_schedules_work_or_changes_state() {
        let r = rig().await;
        open_three_incidents(&r).await;
        let tables = [
            "outbox",
            "scheduled_jobs",
            "job_executions",
            "monitoring_buckets",
            "monitoring_incidents",
        ];
        let count = |t: &'static str| {
            let db = r.db.clone();
            async move {
                sqlx::query_scalar::<_, i64>(sqlx::AssertSqlSafe(format!(
                    "SELECT count(*) FROM {t}"
                )))
                .fetch_one(db.pool())
                .await
                .unwrap()
            }
        };
        let mut before = Vec::new();
        for t in tables {
            before.push(count(t).await);
        }
        let state_before: String = sqlx::query_scalar("SELECT assessment FROM monitoring_state")
            .fetch_one(r.db.pool())
            .await
            .unwrap();
        for route in ROUTES {
            get(&r, route).await;
            call(&r, Method::POST, route, Some("admin")).await;
        }
        let mut after = Vec::new();
        for t in tables {
            after.push(count(t).await);
        }
        assert_eq!(before, after);
        let state_after: String = sqlx::query_scalar("SELECT assessment FROM monitoring_state")
            .fetch_one(r.db.pool())
            .await
            .unwrap();
        assert_eq!(state_before, state_after);
        assert_eq!(r.clock.now(), UnixMillis(DAY + 10 * MIN));
    }

    // ---- time format ----

    #[test]
    fn rfc3339_round_trips_and_rejects_everything_but_utc_seconds() {
        assert_eq!(rfc3339::format(UnixMillis(0)), "1970-01-01T00:00:00Z");
        assert_eq!(rfc3339::format(UnixMillis(DAY)), "2027-01-16T00:00:00Z");
        assert_eq!(
            rfc3339::format(UnixMillis(DAY + 999)),
            "2027-01-16T00:00:00Z"
        );
        assert_eq!(
            rfc3339::parse("2027-01-16T00:00:00Z"),
            Some(UnixMillis(DAY))
        );
        assert_eq!(
            rfc3339::parse("2027-01-16T00:00:00+00:00"),
            Some(UnixMillis(DAY))
        );
        assert_eq!(
            rfc3339::parse("2028-02-29T23:59:59Z")
                .map(rfc3339::format)
                .as_deref(),
            Some("2028-02-29T23:59:59Z")
        );
        assert_eq!(rfc3339::parse("2027-02-29T00:00:00Z"), None);
        for bad in [
            "",
            "2027-01-16",
            "2027-01-16 00:00:00Z",
            "2027-01-16T00:00:00",
            "2027-01-16T24:00:00Z",
            "2027-01-16T00:60:00Z",
            "2027-00-15T00:00:00Z",
            "2027-01-16T00:00:00+01:00",
            "2027-01-16T00:00:00.5Z",
            "x",
        ] {
            assert_eq!(rfc3339::parse(bad), None, "{bad}");
        }
        for ms in [DAY, 0, 951_782_400_000, 4_102_444_799_000] {
            let s = rfc3339::format(UnixMillis(ms));
            assert_eq!(rfc3339::parse(&s), Some(UnixMillis(ms)), "{s}");
        }
    }
}
