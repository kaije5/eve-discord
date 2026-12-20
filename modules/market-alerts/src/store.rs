//! PostgreSQL adapter for alerts and alert events. Every function takes the caller's connection or
//! transaction, so the service decides what commits together.

pub(crate) mod notifications;
use std::str::FromStr;

use kernel::{DiscordUserId, Isk, MarketId, PriceSide, RegionId, Scope, TypeId, UnixMillis};
use platform_storage::Connection;
use rust_decimal::Decimal;

use crate::domain::{Direction, EvalState, Phase, Threshold};
use crate::model::{AlertEvent, AlertId, AlertSpec, Delivery, Status, StoredAlert};
use crate::AlertError;

/// A full-row alert query with a literal `WHERE` filter (sqlx accepts only static SQL).
macro_rules! select {
    ($filter:literal) => {
        concat!(
            "SELECT alert_id, demand_key, owner_id, region_id, type_id, scope, location_id, side,
                 kind, direction, price_threshold, percent_threshold, window_days, repeat,
                 cooldown_ms, hysteresis, status, phase, version, last_observed_at,
                 last_evaluated_at, last_trigger_at, created_at
             FROM market_alerts_alerts WHERE ",
            $filter,
            " ORDER BY alert_id"
        )
    };
}

#[derive(sqlx::FromRow)]
struct Row {
    alert_id: i64,
    demand_key: String,
    owner_id: i64,
    region_id: i64,
    type_id: i64,
    scope: String,
    location_id: Option<i64>,
    side: String,
    kind: String,
    direction: String,
    price_threshold: Option<i64>,
    percent_threshold: Option<String>,
    window_days: Option<i64>,
    repeat: i64,
    cooldown_ms: i64,
    hysteresis: String,
    status: String,
    phase: String,
    version: i64,
    last_observed_at: Option<i64>,
    last_evaluated_at: Option<i64>,
    last_trigger_at: Option<i64>,
    created_at: i64,
}

fn corrupt(what: &str) -> AlertError {
    AlertError::Storage(format!("stored alert has an invalid {what}"))
}

fn phase_str(phase: Phase) -> &'static str {
    match phase {
        Phase::Unknown => "unknown",
        Phase::Armed => "armed",
        Phase::Met => "met",
        Phase::WaitingToRearm => "waiting",
    }
}

fn direction_str(direction: Direction) -> &'static str {
    match direction {
        Direction::Above => "above",
        Direction::Below => "below",
    }
}

fn side_str(side: PriceSide) -> &'static str {
    match side {
        PriceSide::Sell => "sell",
        PriceSide::Buy => "buy",
    }
}

fn u32_of(value: i64, what: &str) -> Result<u32, AlertError> {
    u32::try_from(value).map_err(|_| corrupt(what))
}

impl Row {
    fn into_alert(self) -> Result<StoredAlert, AlertError> {
        let direction = match self.direction.as_str() {
            "above" => Direction::Above,
            "below" => Direction::Below,
            _ => return Err(corrupt("direction")),
        };
        let threshold = match (self.kind.as_str(), self.price_threshold) {
            ("price", Some(amount)) => Threshold::absolute(Isk::from_hundredths(amount), direction)
                .map_err(|_| corrupt("price threshold"))?,
            ("average", None) => {
                let percent = self
                    .percent_threshold
                    .as_deref()
                    .and_then(|p| Decimal::from_str(p).ok())
                    .ok_or_else(|| corrupt("percentage"))?;
                let days = u32_of(self.window_days.unwrap_or(0), "window")?;
                Threshold::percentage(percent, direction, days)
                    .map_err(|_| corrupt("percentage"))?
            }
            _ => return Err(corrupt("kind")),
        };
        let scope = match (self.scope.as_str(), self.location_id) {
            ("region", None) => Scope::Region,
            ("npc-stations", None) => Scope::NpcStations,
            ("location", Some(id)) => {
                Scope::Location(u64::try_from(id).map_err(|_| corrupt("location"))?)
            }
            _ => return Err(corrupt("scope")),
        };
        let side = match self.side.as_str() {
            "sell" => PriceSide::Sell,
            "buy" => PriceSide::Buy,
            _ => return Err(corrupt("side")),
        };
        let status = Status::parse(&self.status).ok_or_else(|| corrupt("status"))?;
        let phase = match self.phase.as_str() {
            "unknown" => Phase::Unknown,
            "armed" => Phase::Armed,
            "met" => Phase::Met,
            "waiting" => Phase::WaitingToRearm,
            _ => return Err(corrupt("phase")),
        };
        Ok(StoredAlert {
            id: AlertId(self.alert_id),
            owner: DiscordUserId::from_db(self.owner_id).map_err(|_| corrupt("owner"))?,
            demand_key: self.demand_key,
            spec: AlertSpec {
                market: MarketId {
                    region: RegionId::new(u32_of(self.region_id, "region")?),
                    type_id: TypeId::new(u32_of(self.type_id, "item")?),
                },
                scope,
                side,
                threshold,
                repeat: self.repeat != 0,
            },
            cooldown_ms: u64::try_from(self.cooldown_ms).map_err(|_| corrupt("cooldown"))?,
            hysteresis: Decimal::from_str(&self.hysteresis).map_err(|_| corrupt("hysteresis"))?,
            status,
            state: EvalState {
                phase,
                last_trigger_ms: self.last_trigger_at,
                completed: status == Status::Completed,
            },
            version: self.version,
            last_observed_at: self.last_observed_at.map(UnixMillis),
            last_evaluated_at: self.last_evaluated_at.map(UnixMillis),
            created_at: UnixMillis(self.created_at),
        })
    }
}

fn owner_db(owner: DiscordUserId) -> Result<i64, AlertError> {
    owner
        .to_db()
        .map_err(|_| AlertError::Validation("Discord user id out of range".into()))
}

/// Inserts an active alert unless `owner` already holds `max` alerts that are active or paused.
/// The check and the insert are one statement, so concurrent creates cannot exceed the limit.
/// Returns `None` at the limit.
pub(crate) async fn insert(
    conn: &mut Connection,
    owner: DiscordUserId,
    demand_key: &str,
    spec: &AlertSpec,
    cooldown_ms: u64,
    max: u32,
    now: UnixMillis,
) -> Result<Option<AlertId>, AlertError> {
    let (scope, location) = match spec.scope {
        Scope::Region => ("region", None),
        Scope::NpcStations => ("npc-stations", None),
        Scope::Location(id) => (
            "location",
            Some(
                i64::try_from(id)
                    .map_err(|_| AlertError::Validation("Unknown location.".into()))?,
            ),
        ),
    };
    let (kind, price, percent, window) = match spec.threshold {
        Threshold::Absolute { amount, .. } => ("price", Some(amount.hundredths()), None, None),
        Threshold::Percentage { amount, days, .. } => (
            "average",
            None,
            Some(amount.to_string()),
            Some(i64::from(days)),
        ),
    };
    let owner = owner_db(owner)?;
    // The limit is a count over rows that may not exist yet, so there is no row to lock. A
    // transaction-scoped advisory lock keyed by the owner serialises creates of one owner; the
    // count below runs as a later statement and therefore sees every create committed before.
    sqlx::query(
        "SELECT pg_advisory_xact_lock(hashtextextended('market-alerts:owner:' || $1::text, 0))",
    )
    .bind(owner)
    .execute(&mut *conn)
    .await?;
    let id: Option<i64> = sqlx::query_scalar(
        "INSERT INTO market_alerts_alerts (demand_key, owner_id, region_id, type_id, scope,
             location_id, side, kind, direction, price_threshold, percent_threshold, window_days,
             repeat, cooldown_ms, status, created_at, updated_at)
         SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, 'active', $15, $16
         WHERE (SELECT COUNT(*) FROM market_alerts_alerts
                WHERE owner_id = $17 AND status IN ('active', 'paused')) < $18
         RETURNING alert_id",
    )
    .bind(demand_key)
    .bind(owner)
    .bind(i64::from(spec.market.region.get()))
    .bind(i64::from(spec.market.type_id.get()))
    .bind(scope)
    .bind(location)
    .bind(side_str(spec.side))
    .bind(kind)
    .bind(direction_str(spec.threshold.direction()))
    .bind(price)
    .bind(percent)
    .bind(window)
    .bind(i64::from(spec.repeat))
    .bind(i64::try_from(cooldown_ms).unwrap_or(i64::MAX))
    .bind(now.as_i64())
    .bind(now.as_i64())
    .bind(owner)
    .bind(i64::from(max))
    .fetch_optional(&mut *conn)
    .await?;
    Ok(id.map(AlertId))
}

fn convert(rows: Vec<Row>) -> Result<Vec<StoredAlert>, AlertError> {
    rows.into_iter().map(Row::into_alert).collect()
}

/// Locks one alert row until the transaction ends. Every writer that reads an alert and then
/// changes it or its crossings takes this lock first, so lifecycle changes and evaluations of
/// one alert run one after the other.
pub(crate) async fn lock_alert(conn: &mut Connection, id: AlertId) -> Result<(), AlertError> {
    sqlx::query("SELECT alert_id FROM market_alerts_alerts WHERE alert_id = $1 FOR UPDATE")
        .bind(id.0)
        .fetch_optional(&mut *conn)
        .await?;
    Ok(())
}

/// The caller's alerts that are not deleted.
pub(crate) async fn by_owner(
    conn: &mut Connection,
    owner: DiscordUserId,
) -> Result<Vec<StoredAlert>, AlertError> {
    let rows: Vec<Row> = sqlx::query_as(select!("owner_id = $1 AND status <> 'deleted'"))
        .bind(owner_db(owner)?)
        .fetch_all(&mut *conn)
        .await?;
    convert(rows)
}

/// One alert by id, whatever its owner or status.
pub(crate) async fn get(
    conn: &mut Connection,
    id: AlertId,
) -> Result<Option<StoredAlert>, AlertError> {
    let row: Option<Row> = sqlx::query_as(select!("alert_id = $1"))
        .bind(id.0)
        .fetch_optional(&mut *conn)
        .await?;
    row.map(Row::into_alert).transpose()
}

/// Active alerts on one market.
pub(crate) async fn active_for_market(
    conn: &mut Connection,
    market: MarketId,
) -> Result<Vec<StoredAlert>, AlertError> {
    let rows: Vec<Row> = sqlx::query_as(select!(
        "region_id = $1 AND type_id = $2 AND status = 'active'"
    ))
    .bind(i64::from(market.region.get()))
    .bind(i64::from(market.type_id.get()))
    .fetch_all(&mut *conn)
    .await?;
    convert(rows)
}

/// Every active alert, for rebuilding market demand.
pub(crate) async fn all_active(conn: &mut Connection) -> Result<Vec<StoredAlert>, AlertError> {
    let rows: Vec<Row> = sqlx::query_as(select!("status = 'active'"))
        .fetch_all(&mut *conn)
        .await?;
    convert(rows)
}

pub(crate) async fn count_active(
    conn: &mut Connection,
    owner: DiscordUserId,
) -> Result<u32, AlertError> {
    let n: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = $1 AND status = 'active'",
    )
    .bind(owner_db(owner)?)
    .fetch_one(&mut *conn)
    .await?;
    Ok(u32::try_from(n).unwrap_or(u32::MAX))
}

/// Alerts of `owner` that count against the per-user limit.
pub(crate) async fn count_held(
    conn: &mut Connection,
    owner: DiscordUserId,
) -> Result<u32, AlertError> {
    let n: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM market_alerts_alerts
         WHERE owner_id = $1 AND status IN ('active', 'paused')",
    )
    .bind(owner_db(owner)?)
    .fetch_one(&mut *conn)
    .await?;
    Ok(u32::try_from(n).unwrap_or(u32::MAX))
}

/// Moves an alert of `owner` from one of `from` to `to`. Resuming resets the phase to unknown, so
/// a condition that became true while paused triggers once (cooldown still applies). Returns the
/// status it had, `None` when the owner has no such alert.
pub(crate) async fn transition(
    conn: &mut Connection,
    owner: DiscordUserId,
    id: AlertId,
    from: &[Status],
    to: Status,
    now: UnixMillis,
) -> Result<Option<Status>, AlertError> {
    let current: Option<String> = sqlx::query_scalar(
        "SELECT status FROM market_alerts_alerts
         WHERE alert_id = $1 AND owner_id = $2 AND status <> 'deleted' FOR UPDATE",
    )
    .bind(id.0)
    .bind(owner_db(owner)?)
    .fetch_optional(&mut *conn)
    .await?;
    let Some(current) = current else {
        return Ok(None);
    };
    let current = Status::parse(&current).ok_or_else(|| corrupt("status"))?;
    if !from.contains(&current) {
        return Ok(Some(current));
    }
    let reset_phase = to == Status::Active;
    // Activation is a new obligation: earlier coverage proof does not carry over.
    sqlx::query(
        "UPDATE market_alerts_alerts
         SET status = $1, version = version + 1, updated_at = $2,
             phase = CASE WHEN $3 THEN 'unknown' ELSE phase END,
             covered_observed_at = CASE WHEN $4 THEN NULL ELSE covered_observed_at END,
             covered_baseline_revision = CASE WHEN $5 THEN NULL ELSE covered_baseline_revision END,
             covered_inputs_valid = CASE WHEN $6 THEN NULL ELSE covered_inputs_valid END
         WHERE alert_id = $7",
    )
    .bind(to.as_str())
    .bind(now.as_i64())
    .bind(reset_phase)
    .bind(reset_phase)
    .bind(reset_phase)
    .bind(reset_phase)
    .bind(id.0)
    .execute(&mut *conn)
    .await?;
    Ok(Some(current))
}

/// Writes an evaluation result if the alert is still active at `expected_version`. Returns `false`
/// when another writer got there first; the caller then re-reads and evaluates again.
pub(crate) async fn write_evaluation(
    conn: &mut Connection,
    id: AlertId,
    expected_version: i64,
    state: EvalState,
    observed_at: UnixMillis,
    baseline_revision: Option<UnixMillis>,
    now: UnixMillis,
) -> Result<bool, AlertError> {
    let status = if state.completed {
        Status::Completed
    } else {
        Status::Active
    };
    let done = sqlx::query(
        "UPDATE market_alerts_alerts
         SET phase = $1, last_trigger_at = $2, status = $3, last_observed_at = $4,
             last_evaluated_at = $5, version = version + 1, updated_at = $6,
             covered_observed_at = $7, covered_baseline_revision = $8, covered_inputs_valid = 1
         WHERE alert_id = $9 AND version = $10 AND status = 'active'",
    )
    .bind(phase_str(state.phase))
    .bind(state.last_trigger_ms)
    .bind(status.as_str())
    .bind(observed_at.as_i64())
    .bind(now.as_i64())
    .bind(now.as_i64())
    .bind(observed_at.as_i64())
    .bind(baseline_revision.map(UnixMillis::as_i64))
    .bind(id.0)
    .bind(expected_version)
    .execute(&mut *conn)
    .await?;
    Ok(done.rows_affected() == 1)
}

/// Records that the evaluator handled the snapshot at `observed_at` and found no price in the
/// alert's scope and side. It proves the alert is not stalled without touching `version`, so it
/// cannot conflict with a concurrent evaluation, and it never moves coverage backwards.
pub(crate) async fn record_unusable(
    conn: &mut Connection,
    id: AlertId,
    observed_at: UnixMillis,
) -> Result<(), AlertError> {
    sqlx::query(
        "UPDATE market_alerts_alerts
         SET covered_observed_at = $1, covered_baseline_revision = NULL, covered_inputs_valid = 0
         WHERE alert_id = $2 AND status = 'active'
           AND (covered_observed_at IS NULL OR covered_observed_at <= $1)",
    )
    .bind(observed_at.as_i64())
    .bind(id.0)
    .execute(&mut *conn)
    .await?;
    Ok(())
}

/// Return the new event id, or None for a repeated crossing.
pub(crate) async fn insert_event(
    conn: &mut Connection,
    event_key: &str,
    event: &AlertEvent,
) -> Result<Option<i64>, AlertError> {
    let id = sqlx::query_scalar(
        "INSERT INTO market_alerts_events (event_key, alert_id, owner_id, outcome, price,
             baseline, deviation, observed_at, delivery, created_at)
         VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (event_key) DO NOTHING RETURNING event_id",
    )
    .bind(event_key)
    .bind(event.alert.0)
    .bind(owner_db(event.owner)?)
    .bind(if event.triggered {
        "triggered"
    } else {
        "cooldown"
    })
    .bind(event.price.hundredths())
    .bind(event.baseline.map(Isk::hundredths))
    .bind(event.deviation.map(|d| d.to_string()))
    .bind(event.observed_at.as_i64())
    .bind(event.delivery.as_str())
    .bind(event.created_at.as_i64())
    .fetch_optional(&mut *conn)
    .await?;
    Ok(id)
}

/// The newest triggered event of an alert: when it fired and what happened to its notification.
pub(crate) async fn last_trigger(
    conn: &mut Connection,
    id: AlertId,
) -> Result<Option<(UnixMillis, Delivery)>, AlertError> {
    let row: Option<(i64, String)> = sqlx::query_as(
        "SELECT e.created_at, COALESCE(n.state,e.delivery) FROM market_alerts_events e LEFT JOIN market_alerts_notifications n USING(event_id)
         WHERE alert_id = $1 AND outcome = 'triggered' ORDER BY event_id DESC LIMIT 1",
    )
    .bind(id.0)
    .fetch_optional(&mut *conn)
    .await?;
    row.map(|(at, delivery)| {
        Ok((
            UnixMillis(at),
            Delivery::parse(&delivery).ok_or_else(|| corrupt("delivery"))?,
        ))
    })
    .transpose()
}
