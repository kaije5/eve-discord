//! PostgreSQL persistence for trips. Every query filters on the workspace. Quantities and ids are
//! converted with checked conversions. Nothing here logs cargo, places or exit text.

use kernel::{
    Channel, EveCharacterId, EventKind, ExitKind, GroupKey, Leg, RouteNote, StockSource, TripError,
    TypeId, UnixMillis, WorkspaceId,
};
use platform_storage::Database;
use sqlx::postgres::PgRow;
use sqlx::{PgConnection, Row};

pub(crate) fn storage(error: impl std::fmt::Display) -> TripError {
    // The text can name tables, never cargo; the caller only learns "unavailable".
    tracing::warn!(%error, "logistics storage failure");
    TripError::Unavailable
}

pub(crate) fn int(value: u64) -> Result<i64, TripError> {
    i64::try_from(value).map_err(storage)
}

pub(crate) fn uint(value: i64) -> Result<u64, TripError> {
    u64::try_from(value).map_err(storage)
}

fn opt_u32(value: Option<i64>) -> Result<Option<u32>, TripError> {
    value.map(|v| u32::try_from(v).map_err(storage)).transpose()
}

#[derive(Debug, Clone)]
pub(crate) struct TripRow {
    pub id: String,
    pub name: String,
    pub origin_label: String,
    pub destination_label: String,
    pub outbound: RouteNote,
    pub inbound: RouteNote,
    pub exit: Option<(String, ExitKind, UnixMillis)>,
    pub cancelled_at: Option<UnixMillis>,
    pub version: u64,
    pub updated_at: UnixMillis,
}

#[derive(Debug, Clone)]
pub(crate) struct HoldRow {
    pub id: String,
    pub name: String,
    pub capacity_micro_m3: u64,
    pub accepted: Option<Vec<TypeId>>,
}

#[derive(Debug, Clone)]
pub(crate) struct LineRow {
    pub id: String,
    pub trip_id: String,
    pub leg: Leg,
    pub hold_id: String,
    pub type_id: TypeId,
    pub quantity: u64,
    pub unit_volume_micro_m3: u64,
    pub source: Option<GroupKey>,
    pub requirement_ref: String,
    pub value_limit_hundredths: Option<i64>,
    pub reservation_id: Option<String>,
    pub revision: u64,
    pub collected: u64,
    pub delivered: u64,
    pub returned: u64,
    pub lost: u64,
}

#[derive(Debug, Clone)]
pub(crate) struct EventRow {
    pub at: UnixMillis,
    pub kind: EventKind,
    pub type_id: TypeId,
    pub quantity: u64,
    pub total_after: u64,
    pub channel: Channel,
}

fn kind_str(kind: EventKind) -> &'static str {
    match kind {
        EventKind::Allocated => "allocated",
        EventKind::Collected => "collected",
        EventKind::Delivered => "delivered",
        EventKind::Returned => "returned",
        EventKind::Lost => "lost",
        EventKind::Released => "released",
    }
}

fn kind_parse(text: &str) -> Result<EventKind, TripError> {
    Ok(match text {
        "allocated" => EventKind::Allocated,
        "collected" => EventKind::Collected,
        "delivered" => EventKind::Delivered,
        "returned" => EventKind::Returned,
        "lost" => EventKind::Lost,
        "released" => EventKind::Released,
        other => return Err(storage(format!("event kind {other}"))),
    })
}

fn channel_str(channel: Channel) -> &'static str {
    match channel {
        Channel::Web => "web",
        Channel::Discord => "discord",
    }
}

fn channel_parse(text: &str) -> Result<Channel, TripError> {
    match text {
        "web" => Ok(Channel::Web),
        "discord" => Ok(Channel::Discord),
        other => Err(storage(format!("channel {other}"))),
    }
}

fn trip_from(r: &PgRow) -> Result<TripRow, TripError> {
    let exit = match (
        r.try_get::<Option<String>, _>("exit_label")
            .map_err(storage)?,
        r.try_get::<Option<String>, _>("exit_kind")
            .map_err(storage)?,
        r.try_get::<Option<i64>, _>("exit_reported_at")
            .map_err(storage)?,
    ) {
        (Some(label), Some(kind), Some(at)) => Some((
            label,
            match kind.as_str() {
                "gate" => ExitKind::Gate,
                "wormhole" => ExitKind::Wormhole,
                other => return Err(storage(format!("exit kind {other}"))),
            },
            UnixMillis(at),
        )),
        _ => None,
    };
    let cancelled: Option<i64> = r.try_get("cancelled_at").map_err(storage)?;
    Ok(TripRow {
        id: r.try_get("trip_id").map_err(storage)?,
        name: r.try_get("name").map_err(storage)?,
        origin_label: r.try_get("origin_label").map_err(storage)?,
        destination_label: r.try_get("destination_label").map_err(storage)?,
        outbound: RouteNote {
            gate_jumps: opt_u32(r.try_get("out_gate_jumps").map_err(storage)?)?,
            wormhole_crossings: opt_u32(r.try_get("out_wormholes").map_err(storage)?)?,
        },
        inbound: RouteNote {
            gate_jumps: opt_u32(r.try_get("in_gate_jumps").map_err(storage)?)?,
            wormhole_crossings: opt_u32(r.try_get("in_wormholes").map_err(storage)?)?,
        },
        exit,
        cancelled_at: cancelled.map(UnixMillis),
        version: uint(r.try_get("version").map_err(storage)?)?,
        updated_at: UnixMillis(r.try_get("updated_at").map_err(storage)?),
    })
}

const TRIP_COLUMNS: &str = "trip_id, name, origin_label, destination_label, out_gate_jumps,
    out_wormholes, in_gate_jumps, in_wormholes, exit_label, exit_kind, exit_reported_at,
    cancelled_at, version, updated_at";

fn line_from(r: &PgRow) -> Result<LineRow, TripError> {
    let leg = match r.try_get::<String, _>("leg").map_err(storage)?.as_str() {
        "outbound" => Leg::Outbound,
        "return" => Leg::Return,
        other => return Err(storage(format!("leg {other}"))),
    };
    let type_id = TypeId::new(
        u32::try_from(r.try_get::<i64, _>("type_id").map_err(storage)?).map_err(storage)?,
    );
    let source = match r
        .try_get::<Option<String>, _>("source_kind")
        .map_err(storage)?
        .as_deref()
    {
        None => None,
        Some(kind) => {
            let location = uint(r.try_get("source_location_id").map_err(storage)?)?;
            let source = if kind == "manual" {
                StockSource::Manual
            } else {
                let id: i64 = r.try_get("source_character_id").map_err(storage)?;
                StockSource::Character(EveCharacterId::from_db(id).map_err(storage)?)
            };
            Some(GroupKey {
                source,
                location_id: location,
                type_id,
            })
        }
    };
    Ok(LineRow {
        id: r.try_get("line_id").map_err(storage)?,
        trip_id: r.try_get("trip_id").map_err(storage)?,
        leg,
        hold_id: r.try_get("hold_id").map_err(storage)?,
        type_id,
        quantity: uint(r.try_get("quantity").map_err(storage)?)?,
        unit_volume_micro_m3: uint(r.try_get("unit_volume_micro_m3").map_err(storage)?)?,
        source,
        requirement_ref: r.try_get("requirement_ref").map_err(storage)?,
        value_limit_hundredths: r.try_get("value_limit_hundredths").map_err(storage)?,
        reservation_id: r.try_get("reservation_id").map_err(storage)?,
        revision: uint(r.try_get("revision").map_err(storage)?)?,
        collected: uint(r.try_get("collected").map_err(storage)?)?,
        delivered: uint(r.try_get("delivered").map_err(storage)?)?,
        returned: uint(r.try_get("returned").map_err(storage)?)?,
        lost: uint(r.try_get("lost").map_err(storage)?)?,
    })
}

const LINE_COLUMNS: &str = "line_id, trip_id, leg, hold_id, type_id, quantity,
    unit_volume_micro_m3, source_kind, source_character_id, source_location_id, requirement_ref,
    value_limit_hundredths, reservation_id, revision, collected, delivered, returned, lost";

#[derive(Clone)]
pub struct TripStore {
    db: Database,
}

impl TripStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }

    pub(crate) fn db(&self) -> &Database {
        &self.db
    }
}

/// A read-only transaction that sees one database state, for views built from several reads.
pub(crate) async fn read_tx(db: &Database) -> Result<platform_storage::Tx<'static>, TripError> {
    let mut tx = db.begin().await.map_err(storage)?;
    sqlx::query("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY")
        .execute(&mut *tx)
        .await
        .map_err(storage)?;
    Ok(tx)
}

pub(crate) async fn insert_trip(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
    name: &str,
    origin: &str,
    destination: &str,
    now: UnixMillis,
) -> Result<(), TripError> {
    sqlx::query(
        "INSERT INTO logistics_trips
             (trip_id, workspace_id, name, origin_label, destination_label, version, created_at,
              updated_at)
         VALUES ($1, $2, $3, $4, $5, 1, $6, $7)",
    )
    .bind(id)
    .bind(w.as_str())
    .bind(name)
    .bind(origin)
    .bind(destination)
    .bind(now.as_i64())
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(())
}

/// Locks the workspace row so that requests which count a workspace's trips and then add one take
/// turns (ADR 0033): under PostgreSQL's default isolation two creates could both count 199 open
/// trips and both insert. The second waits here, then counts what the first committed. The lock is
/// `FOR NO KEY UPDATE`, so inserting trips (their foreign key) and other module's child rows do
/// not wait on it, while erasing the workspace does. Returns `false` when the workspace is gone.
pub(crate) async fn lock_workspace(
    conn: &mut PgConnection,
    w: &WorkspaceId,
) -> Result<bool, TripError> {
    let found: Option<i64> = sqlx::query_scalar(
        "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE",
    )
    .bind(w.as_str())
    .fetch_optional(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(found.is_some())
}

pub(crate) async fn count_open_trips(
    conn: &mut PgConnection,
    w: &WorkspaceId,
) -> Result<u64, TripError> {
    let n: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM logistics_trips t WHERE t.workspace_id = $1 AND (
            EXISTS (SELECT 1 FROM logistics_lines l WHERE l.trip_id = t.trip_id
                    AND l.collected > l.delivered + l.returned + l.lost)
            OR (t.cancelled_at IS NULL AND (
                NOT EXISTS (SELECT 1 FROM logistics_lines l WHERE l.trip_id = t.trip_id)
                OR EXISTS (SELECT 1 FROM logistics_lines l WHERE l.trip_id = t.trip_id
                           AND l.collected < l.quantity)
            ))
        )",
    )
    .bind(w.as_str())
    .fetch_one(&mut *conn)
    .await
    .map_err(storage)?;
    uint(n)
}

pub(crate) async fn trip_row(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
) -> Result<TripRow, TripError> {
    fetch_trip(conn, w, id, false).await
}

/// The trip with its row locked (`FOR UPDATE`) until the transaction ends. Every change to a
/// trip or to anything it owns takes this lock first, so two requests for one trip run one after
/// the other and the second reads what the first committed. The trip is the stable owner of its
/// holds, lines and events, and it exists before any of them does.
pub(crate) async fn trip_row_locked(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
) -> Result<TripRow, TripError> {
    fetch_trip(conn, w, id, true).await
}

async fn fetch_trip(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
    lock: bool,
) -> Result<TripRow, TripError> {
    let sql = format!(
        "SELECT {TRIP_COLUMNS} FROM logistics_trips WHERE trip_id = $1 AND workspace_id = $2{}",
        if lock { " FOR UPDATE" } else { "" }
    );
    let row = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(id)
        .bind(w.as_str())
        .fetch_optional(&mut *conn)
        .await
        .map_err(storage)?;
    row.as_ref()
        .map(trip_from)
        .transpose()?
        .ok_or(TripError::NotFound)
}

pub(crate) async fn trip_rows(
    conn: &mut PgConnection,
    w: &WorkspaceId,
) -> Result<Vec<TripRow>, TripError> {
    let sql = format!(
        "SELECT {TRIP_COLUMNS} FROM logistics_trips WHERE workspace_id = $1
         ORDER BY updated_at DESC, trip_id"
    );
    let rows = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await
        .map_err(storage)?;
    rows.iter().map(trip_from).collect()
}

/// The guard of every structural change: the trip must be the caller's, at `version`, and not
/// cancelled. Locks the trip row, then bumps the version and the update time. Run it first in the transaction that makes
/// the change, so the guard and the change commit together.
pub(crate) async fn bump(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
    version: u64,
    now: UnixMillis,
) -> Result<TripRow, TripError> {
    let current = trip_row_locked(conn, w, id).await?;
    if current.version != version {
        return Err(TripError::Conflict);
    }
    if current.cancelled_at.is_some() {
        return Err(TripError::Blocked("This trip is cancelled."));
    }
    touch(conn, w, id, now).await?;
    Ok(current)
}

/// Bumps the version without a guard, for confirmations that are guarded by the line instead.
pub(crate) async fn touch(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
    now: UnixMillis,
) -> Result<(), TripError> {
    sqlx::query(
        "UPDATE logistics_trips SET version = version + 1, updated_at = $1
         WHERE trip_id = $2 AND workspace_id = $3",
    )
    .bind(now.as_i64())
    .bind(id)
    .bind(w.as_str())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(())
}

pub(crate) async fn update_header(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
    edit: &kernel::TripEdit,
    name: &str,
    origin: &str,
    destination: &str,
) -> Result<(), TripError> {
    let n = |v: Option<u32>| v.map(i64::from);
    sqlx::query(
        "UPDATE logistics_trips SET name = $1, origin_label = $2, destination_label = $3,
             out_gate_jumps = $4, out_wormholes = $5, in_gate_jumps = $6, in_wormholes = $7
         WHERE trip_id = $8 AND workspace_id = $9",
    )
    .bind(name)
    .bind(origin)
    .bind(destination)
    .bind(n(edit.outbound.gate_jumps))
    .bind(n(edit.outbound.wormhole_crossings))
    .bind(n(edit.inbound.gate_jumps))
    .bind(n(edit.inbound.wormhole_crossings))
    .bind(id)
    .bind(w.as_str())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(())
}

pub(crate) async fn set_exit(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
    label: &str,
    kind: ExitKind,
    now: UnixMillis,
) -> Result<(), TripError> {
    sqlx::query(
        "UPDATE logistics_trips SET exit_label = $1, exit_kind = $2, exit_reported_at = $3
         WHERE trip_id = $4 AND workspace_id = $5",
    )
    .bind(label)
    .bind(match kind {
        ExitKind::Gate => "gate",
        ExitKind::Wormhole => "wormhole",
    })
    .bind(now.as_i64())
    .bind(id)
    .bind(w.as_str())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(())
}

pub(crate) async fn insert_hold(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    trip: &str,
    id: &str,
    name: &str,
    capacity: u64,
    accepted: Option<&[TypeId]>,
) -> Result<(), TripError> {
    sqlx::query(
        "INSERT INTO logistics_holds (hold_id, trip_id, workspace_id, name, capacity_micro_m3, specialised)
         VALUES ($1, $2, $3, $4, $5, $6)",
    )
    .bind(id)
    .bind(trip)
    .bind(w.as_str())
    .bind(name)
    .bind(int(capacity)?)
    .bind(i64::from(accepted.is_some()))
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    for t in accepted.unwrap_or_default() {
        sqlx::query("INSERT INTO logistics_hold_types (hold_id, type_id) VALUES ($1, $2) ON CONFLICT DO NOTHING")
            .bind(id)
            .bind(i64::from(t.get()))
            .execute(&mut *conn)
            .await
            .map_err(storage)?;
    }
    Ok(())
}

/// Deletes a hold of the trip; `false` when it is not there.
pub(crate) async fn delete_hold(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    trip: &str,
    id: &str,
) -> Result<bool, TripError> {
    let done = sqlx::query(
        "DELETE FROM logistics_holds WHERE hold_id = $1 AND trip_id = $2 AND workspace_id = $3",
    )
    .bind(id)
    .bind(trip)
    .bind(w.as_str())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(done.rows_affected() == 1)
}

pub(crate) async fn count_holds(conn: &mut PgConnection, trip: &str) -> Result<u64, TripError> {
    let n: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM logistics_holds WHERE trip_id = $1")
        .bind(trip)
        .fetch_one(&mut *conn)
        .await
        .map_err(storage)?;
    uint(n)
}

pub(crate) async fn holds(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    trip: &str,
) -> Result<Vec<HoldRow>, TripError> {
    let rows = sqlx::query(
        "SELECT hold_id, name, capacity_micro_m3, specialised FROM logistics_holds
         WHERE trip_id = $1 AND workspace_id = $2 ORDER BY hold_id COLLATE \"C\"",
    )
    .bind(trip)
    .bind(w.as_str())
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    let mut out = Vec::with_capacity(rows.len());
    for r in &rows {
        let id: String = r.try_get("hold_id").map_err(storage)?;
        let specialised: i64 = r.try_get("specialised").map_err(storage)?;
        let accepted = if specialised == 1 {
            let types: Vec<i64> = sqlx::query_scalar(
                "SELECT type_id FROM logistics_hold_types WHERE hold_id = $1 ORDER BY type_id",
            )
            .bind(&id)
            .fetch_all(&mut *conn)
            .await
            .map_err(storage)?;
            Some(
                types
                    .into_iter()
                    .map(|t| u32::try_from(t).map(TypeId::new).map_err(storage))
                    .collect::<Result<Vec<_>, _>>()?,
            )
        } else {
            None
        };
        out.push(HoldRow {
            id,
            name: r.try_get("name").map_err(storage)?,
            capacity_micro_m3: uint(r.try_get("capacity_micro_m3").map_err(storage)?)?,
            accepted,
        });
    }
    Ok(out)
}

pub(crate) async fn lines(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    trip: &str,
) -> Result<Vec<LineRow>, TripError> {
    let sql = format!(
        "SELECT {LINE_COLUMNS} FROM logistics_lines WHERE trip_id = $1 AND workspace_id = $2
         ORDER BY created_at, line_id COLLATE \"C\""
    );
    let rows = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(trip)
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await
        .map_err(storage)?;
    rows.iter().map(line_from).collect()
}

pub(crate) async fn all_lines(
    conn: &mut PgConnection,
    w: &WorkspaceId,
) -> Result<Vec<LineRow>, TripError> {
    let sql = format!("SELECT {LINE_COLUMNS} FROM logistics_lines WHERE workspace_id = $1");
    let rows = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await
        .map_err(storage)?;
    rows.iter().map(line_from).collect()
}

pub(crate) async fn events(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    trip: &str,
) -> Result<Vec<EventRow>, TripError> {
    let rows = sqlx::query(
        "SELECT at, kind, type_id, quantity, total_after, channel FROM logistics_events
         WHERE trip_id = $1 AND workspace_id = $2 ORDER BY event_id",
    )
    .bind(trip)
    .bind(w.as_str())
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    rows.iter()
        .map(|r| {
            Ok(EventRow {
                at: UnixMillis(r.try_get("at").map_err(storage)?),
                kind: kind_parse(&r.try_get::<String, _>("kind").map_err(storage)?)?,
                type_id: TypeId::new(
                    u32::try_from(r.try_get::<i64, _>("type_id").map_err(storage)?)
                        .map_err(storage)?,
                ),
                quantity: uint(r.try_get("quantity").map_err(storage)?)?,
                total_after: uint(r.try_get("total_after").map_err(storage)?)?,
                channel: channel_parse(&r.try_get::<String, _>("channel").map_err(storage)?)?,
            })
        })
        .collect()
}

pub(crate) async fn line_row(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    trip: &str,
    line: &str,
) -> Result<LineRow, TripError> {
    let sql = format!(
        "SELECT {LINE_COLUMNS} FROM logistics_lines
         WHERE line_id = $1 AND trip_id = $2 AND workspace_id = $3"
    );
    let row = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(line)
        .bind(trip)
        .bind(w.as_str())
        .fetch_optional(&mut *conn)
        .await
        .map_err(storage)?;
    row.as_ref()
        .map(line_from)
        .transpose()?
        .ok_or(TripError::NotFound)
}

/// A line by its id alone, for the Discord and web confirmations that carry no trip id. The
/// workspace filter is what authorizes it.
pub(crate) async fn line_of_workspace(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    line: &str,
) -> Result<LineRow, TripError> {
    let sql = format!(
        "SELECT {LINE_COLUMNS} FROM logistics_lines WHERE line_id = $1 AND workspace_id = $2"
    );
    let row = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(line)
        .bind(w.as_str())
        .fetch_optional(&mut *conn)
        .await
        .map_err(storage)?;
    row.as_ref()
        .map(line_from)
        .transpose()?
        .ok_or(TripError::NotFound)
}

pub(crate) struct NewLineRow<'a> {
    pub id: &'a str,
    pub trip_id: &'a str,
    pub leg: Leg,
    pub hold_id: &'a str,
    pub type_id: TypeId,
    pub quantity: u64,
    pub unit_volume_micro_m3: u64,
    pub source: Option<GroupKey>,
    pub requirement_ref: &'a str,
    pub value_limit_hundredths: Option<i64>,
}

pub(crate) async fn insert_line(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    line: &NewLineRow<'_>,
    now: UnixMillis,
) -> Result<(), TripError> {
    let (kind, character, location) = match line.source {
        None => (None, None, None),
        Some(GroupKey {
            source: StockSource::Manual,
            location_id,
            ..
        }) => (Some("manual"), None, Some(int(location_id)?)),
        Some(GroupKey {
            source: StockSource::Character(c),
            location_id,
            ..
        }) => (
            Some("character"),
            Some(c.to_db().map_err(storage)?),
            Some(int(location_id)?),
        ),
    };
    sqlx::query(
        "INSERT INTO logistics_lines
             (line_id, trip_id, workspace_id, leg, hold_id, type_id, quantity,
              unit_volume_micro_m3, source_kind, source_character_id, source_location_id,
              requirement_ref, value_limit_hundredths, created_at, updated_at)
         VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)",
    )
    .bind(line.id)
    .bind(line.trip_id)
    .bind(w.as_str())
    .bind(match line.leg {
        Leg::Outbound => "outbound",
        Leg::Return => "return",
    })
    .bind(line.hold_id)
    .bind(i64::from(line.type_id.get()))
    .bind(int(line.quantity)?)
    .bind(int(line.unit_volume_micro_m3)?)
    .bind(kind)
    .bind(character)
    .bind(location)
    .bind(line.requirement_ref)
    .bind(line.value_limit_hundredths)
    .bind(now.as_i64())
    .bind(now.as_i64())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(())
}

pub(crate) async fn delete_line(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    line: &str,
) -> Result<(), TripError> {
    sqlx::query("DELETE FROM logistics_lines WHERE line_id = $1 AND workspace_id = $2")
        .bind(line)
        .bind(w.as_str())
        .execute(&mut *conn)
        .await
        .map_err(storage)?;
    Ok(())
}

/// Records one custody step. A repeat of the same step (same line, kind and resulting total)
/// is refused by the unique index, so the history cannot hold a step twice.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn insert_event(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    trip: &str,
    line: &str,
    kind: EventKind,
    type_id: TypeId,
    quantity: u64,
    total_after: u64,
    channel: Channel,
    at: UnixMillis,
) -> Result<(), TripError> {
    sqlx::query(
        "INSERT INTO logistics_events
             (workspace_id, trip_id, line_id, kind, type_id, quantity, total_after, channel, at)
         VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
    )
    .bind(w.as_str())
    .bind(trip)
    .bind(line)
    .bind(kind_str(kind))
    .bind(i64::from(type_id.get()))
    .bind(int(quantity)?)
    .bind(int(total_after)?)
    .bind(channel_str(channel))
    .bind(at.as_i64())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(())
}

/// Saves the reservation of a line that has none yet. `false` when the line already had one or
/// was collected meanwhile.
pub(crate) async fn set_reservation(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    line: &str,
    reservation: &str,
    revision: u64,
    now: UnixMillis,
) -> Result<bool, TripError> {
    let done = sqlx::query(
        "UPDATE logistics_lines SET reservation_id = $1, revision = $2, updated_at = $3
         WHERE line_id = $4 AND workspace_id = $5 AND reservation_id IS NULL AND collected = 0",
    )
    .bind(reservation)
    .bind(int(revision)?)
    .bind(now.as_i64())
    .bind(line)
    .bind(w.as_str())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(done.rows_affected() == 1)
}

/// Which running total a confirmation moves.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Counter {
    Collected,
    Delivered,
    Returned,
    Lost,
}

impl Counter {
    pub(crate) fn of(self, line: &LineRow) -> u64 {
        match self {
            Counter::Collected => line.collected,
            Counter::Delivered => line.delivered,
            Counter::Returned => line.returned,
            Counter::Lost => line.lost,
        }
    }

    pub(crate) fn event(self) -> EventKind {
        match self {
            Counter::Collected => EventKind::Collected,
            Counter::Delivered => EventKind::Delivered,
            Counter::Returned => EventKind::Returned,
            Counter::Lost => EventKind::Lost,
        }
    }
}

/// Moves one running total from `expected` to `target`. `false` when the line was not at
/// `expected` (another confirmation got there first).
pub(crate) async fn set_counter(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    line: &str,
    counter: Counter,
    expected: u64,
    target: u64,
    now: UnixMillis,
) -> Result<bool, TripError> {
    // Fixed statements, one per column: nothing is built from input.
    let sql = match counter {
        Counter::Collected => {
            "UPDATE logistics_lines SET collected = $1, updated_at = $2
             WHERE line_id = $3 AND workspace_id = $4 AND collected = $5"
        }
        Counter::Delivered => {
            "UPDATE logistics_lines SET delivered = $1, updated_at = $2
             WHERE line_id = $3 AND workspace_id = $4 AND delivered = $5"
        }
        Counter::Returned => {
            "UPDATE logistics_lines SET returned = $1, updated_at = $2
             WHERE line_id = $3 AND workspace_id = $4 AND returned = $5"
        }
        Counter::Lost => {
            "UPDATE logistics_lines SET lost = $1, updated_at = $2
             WHERE line_id = $3 AND workspace_id = $4 AND lost = $5"
        }
    };
    let done = sqlx::query(sql)
        .bind(int(target)?)
        .bind(now.as_i64())
        .bind(line)
        .bind(w.as_str())
        .bind(int(expected)?)
        .execute(&mut *conn)
        .await
        .map_err(storage)?;
    Ok(done.rows_affected() == 1)
}

pub(crate) async fn mark_cancelled(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    trip: &str,
    now: UnixMillis,
) -> Result<(), TripError> {
    sqlx::query(
        "UPDATE logistics_trips SET cancelled_at = $1 WHERE trip_id = $2 AND workspace_id = $3",
    )
    .bind(now.as_i64())
    .bind(trip)
    .bind(w.as_str())
    .execute(&mut *conn)
    .await
    .map_err(storage)?;
    Ok(())
}

pub(crate) async fn clear_reservation(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    line: &str,
) -> Result<(), TripError> {
    sqlx::query(
        "UPDATE logistics_lines SET reservation_id = NULL WHERE workspace_id = $1 AND line_id = $2",
    )
    .bind(w.as_str())
    .bind(line)
    .execute(conn)
    .await
    .map_err(storage)?;
    Ok(())
}

pub(crate) async fn advance_revision(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    line: &str,
    revision: u64,
) -> Result<(), TripError> {
    sqlx::query(
        "UPDATE logistics_lines SET revision = GREATEST(revision, $1)
         WHERE workspace_id = $2 AND line_id = $3 AND reservation_id IS NULL",
    )
    .bind(int(revision)?)
    .bind(w.as_str())
    .bind(line)
    .execute(conn)
    .await
    .map_err(storage)?;
    Ok(())
}
