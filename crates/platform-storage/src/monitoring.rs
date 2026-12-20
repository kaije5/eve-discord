//! Work-verification history and incidents (Phase 9 job 9.4, ADR 0026).
//!
//! Stores aggregates only: statuses, fixed reason codes and counts. Nothing here refers to a
//! user, workspace, character or alert, so account deletion has nothing to erase.
//!
//! Recording is idempotent per slot: `monitoring_state.last_slot` rejects a replay or an older
//! slot, so a duplicate job or a restart cannot count a sample twice. One transaction writes the
//! current assessment, the 15-minute bucket and the incident transitions; no network call is
//! made inside it.

use std::collections::BTreeMap;

use kernel::{
    incident_report, Assessment, Outcome, ReasonCode, StageAssessment, Status, UnixMillis,
};
use serde::de::DeserializeOwned;
use serde::Serialize;
use sqlx::Row;

use crate::{Connection, Database, StorageError};

/// Length of a history bucket.
pub const BUCKET_MS: i64 = 900_000;
/// How long history and resolved incidents are kept.
pub const RETENTION_MS: i64 = 7 * 86_400_000;
/// Longest time between samples that still counts as continuous coverage (two and a half
/// sampling intervals).
pub const MAX_GAP_MS: i64 = 150_000;
/// Longest range a history read may ask for.
pub const MAX_RANGE_MS: i64 = RETENTION_MS;

const SERIES_OVERALL: &str = "overall";

/// Advisory-lock key that serializes [`record`]. Arbitrary but fixed; no other code uses it.
const RECORD_LOCK_KEY: i64 = 0x6d6f_6e69_746f_7231;

fn query_err(message: impl Into<String>) -> StorageError {
    StorageError::Query(message.into())
}

/// Plain-text form of a unit-variant enum (`Status`, `ReasonCode`, `Outcome`).
fn text<T: Serialize>(value: &T) -> Result<String, StorageError> {
    match serde_json::to_value(value) {
        Ok(serde_json::Value::String(s)) => Ok(s),
        _ => Err(query_err("monitoring value is not a plain label")),
    }
}

fn parse<T: DeserializeOwned>(label: &str) -> Result<T, StorageError> {
    serde_json::from_value(serde_json::Value::String(label.to_owned()))
        .map_err(|_| query_err("unknown monitoring label"))
}

/// Overall-status priority: failing, unknown, degraded, healthy, idle.
fn rank(status: Status) -> u8 {
    match status {
        Status::Failing => 4,
        Status::Unknown => 3,
        Status::Degraded => 2,
        Status::Healthy => 1,
        Status::Idle => 0,
    }
}

fn bucket_of(at: UnixMillis) -> i64 {
    at.as_i64().div_euclid(BUCKET_MS) * BUCKET_MS
}

fn to_u64(v: Option<i64>) -> Option<u64> {
    v.and_then(|n| u64::try_from(n).ok())
}

fn from_u64(n: u64) -> i64 {
    i64::try_from(n).unwrap_or(i64::MAX)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TransitionKind {
    Opened,
    /// Severity or affected count changed while the incident stayed open.
    Changed,
    Resolved,
}

/// An incident change made by one recorded sample; the caller logs it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Transition {
    pub kind: TransitionKind,
    pub component: String,
    pub reason: ReasonCode,
    pub severity: Status,
    pub affected: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Recorded {
    /// `false` when the slot was already applied or is older than the last one.
    pub applied: bool,
    pub transitions: Vec<Transition>,
}

/// The newest recorded sample, with its original timestamps.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Current {
    pub sampled_at: UnixMillis,
    pub assessment: Assessment,
}

/// Records one sample. Safe to call again for the same slot.
pub async fn record(
    db: &Database,
    slot: UnixMillis,
    assessment: &Assessment,
) -> Result<Recorded, StorageError> {
    let mut tx = db.begin().await?;
    // One recorder at a time. The singleton row may not exist yet, so there is nothing to lock
    // with `FOR UPDATE` on the first sample; a transaction-level advisory lock covers both cases
    // and is released at commit or rollback.
    sqlx::query("SELECT pg_advisory_xact_lock($1)")
        .bind(RECORD_LOCK_KEY)
        .execute(&mut *tx)
        .await?;
    let prev = sqlx::query("SELECT last_slot, sampled_at FROM monitoring_state WHERE id = 1")
        .fetch_optional(&mut *tx)
        .await?;
    let previous_sample = match prev {
        Some(row) => {
            if row.try_get::<i64, _>("last_slot")? >= slot.as_i64() {
                tx.rollback().await?;
                return Ok(Recorded {
                    applied: false,
                    transitions: Vec::new(),
                });
            }
            Some(row.try_get::<i64, _>("sampled_at")?)
        }
        None => None,
    };
    let at = assessment.checked_at;
    let json = serde_json::to_string(assessment).map_err(|e| query_err(e.to_string()))?;
    sqlx::query(
        "INSERT INTO monitoring_state (id, last_slot, sampled_at, status, assessment) \
         VALUES (1, $1, $2, $3, $4) ON CONFLICT(id) DO UPDATE SET last_slot = $1, \
         sampled_at = $2, status = $3, assessment = $4",
    )
    .bind(slot.as_i64())
    .bind(at.as_i64())
    .bind(text(&assessment.status)?)
    .bind(json)
    .execute(&mut *tx)
    .await?;

    let gap = previous_sample.map_or(0, |p| at.as_i64().saturating_sub(p).max(0));
    record_bucket(&mut tx, assessment, gap).await?;
    let transitions = apply_incidents(&mut tx, assessment).await?;
    tx.commit().await?;
    Ok(Recorded {
        applied: true,
        transitions,
    })
}

struct Point {
    series: String,
    status: Status,
    expected: Option<u64>,
    current: Option<u64>,
    outstanding: Option<u64>,
    oldest_due_age_secs: Option<u64>,
    outcomes: BTreeMap<Outcome, u64>,
}

impl Point {
    fn from_stage(s: &StageAssessment) -> Self {
        Self {
            series: s.stage.name().to_owned(),
            status: s.status,
            expected: s.expected,
            current: s.current,
            outstanding: s.expected.map(|_| s.outstanding.values().sum()),
            oldest_due_age_secs: s.oldest_due_age_secs,
            outcomes: s.outcomes.clone(),
        }
    }
}

async fn record_bucket(
    conn: &mut Connection,
    a: &Assessment,
    gap_ms: i64,
) -> Result<(), StorageError> {
    let start = bucket_of(a.checked_at);
    let unknown = i64::from(a.status == Status::Unknown);
    sqlx::query(
        "INSERT INTO monitoring_buckets \
         (bucket_start, samples, unknown_samples, first_sampled_at, last_sampled_at, max_gap_ms) \
         VALUES ($1, 1, $2, $3, $3, $4) ON CONFLICT(bucket_start) DO UPDATE SET \
         samples = monitoring_buckets.samples + 1, \
         unknown_samples = monitoring_buckets.unknown_samples + $2, \
         last_sampled_at = $3, max_gap_ms = GREATEST(monitoring_buckets.max_gap_ms, $4)",
    )
    .bind(start)
    .bind(unknown)
    .bind(a.checked_at.as_i64())
    .bind(gap_ms)
    .execute(&mut *conn)
    .await?;

    let mut points: Vec<Point> = vec![Point {
        series: SERIES_OVERALL.to_owned(),
        status: a.status,
        expected: None,
        current: None,
        outstanding: None,
        oldest_due_age_secs: None,
        outcomes: BTreeMap::new(),
    }];
    points.extend(a.stages.iter().map(Point::from_stage));
    points.push(Point {
        series: kernel::PLATFORM_COMPONENT.to_owned(),
        status: a.platform.status,
        expected: None,
        current: None,
        outstanding: None,
        oldest_due_age_secs: a.platform.oldest_due_age_secs,
        outcomes: BTreeMap::new(),
    });
    for p in points {
        let worst: Option<String> = sqlx::query_scalar(
            "SELECT worst_status FROM monitoring_bucket_series WHERE bucket_start = $1 AND series = $2",
        )
        .bind(start)
        .bind(&p.series)
        .fetch_optional(&mut *conn)
        .await?;
        let worst = match worst {
            Some(old) => {
                let old: Status = parse(&old)?;
                if rank(old) >= rank(p.status) {
                    old
                } else {
                    p.status
                }
            }
            None => p.status,
        };
        sqlx::query(
            "INSERT INTO monitoring_bucket_series \
             (bucket_start, series, last_status, worst_status, expected, current, outstanding, \
              oldest_due_age_secs, outcomes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) \
             ON CONFLICT(bucket_start, series) DO UPDATE SET last_status = $3, worst_status = $4, \
             expected = $5, current = $6, outstanding = $7, oldest_due_age_secs = $8, outcomes = $9",
        )
        .bind(start)
        .bind(&p.series)
        .bind(text(&p.status)?)
        .bind(text(&worst)?)
        .bind(p.expected.map(from_u64))
        .bind(p.current.map(from_u64))
        .bind(p.outstanding.map(from_u64))
        .bind(p.oldest_due_age_secs.map(from_u64))
        .bind(serde_json::to_string(&p.outcomes).map_err(|e| query_err(e.to_string()))?)
        .execute(&mut *conn)
        .await?;
    }
    Ok(())
}

async fn apply_incidents(
    conn: &mut Connection,
    a: &Assessment,
) -> Result<Vec<Transition>, StorageError> {
    let report = incident_report(a);
    let now = a.checked_at.as_i64();
    let open = sqlx::query(
        "SELECT id, component, reason, severity, affected FROM monitoring_incidents \
         WHERE resolved_at IS NULL ORDER BY id",
    )
    .fetch_all(&mut *conn)
    .await?;
    let mut transitions = Vec::new();
    let mut seen: Vec<(String, String)> = Vec::new();
    for signal in &report.signals {
        let reason = text(&signal.reason)?;
        let severity = text(&signal.severity)?;
        let affected = from_u64(signal.affected);
        seen.push((signal.component.to_owned(), reason.clone()));
        let existing = open.iter().find(|r| {
            r.get::<String, _>("component") == signal.component
                && r.get::<String, _>("reason") == reason
        });
        let kind = match existing {
            None => {
                sqlx::query(
                    "INSERT INTO monitoring_incidents \
                     (component, reason, severity, affected, opened_at, updated_at) \
                     VALUES ($1, $2, $3, $4, $5, $6)",
                )
                .bind(signal.component)
                .bind(&reason)
                .bind(&severity)
                .bind(affected)
                .bind(now)
                .bind(now)
                .execute(&mut *conn)
                .await?;
                TransitionKind::Opened
            }
            Some(row)
                if row.get::<String, _>("severity") != severity
                    || row.get::<i64, _>("affected") != affected =>
            {
                sqlx::query(
                    "UPDATE monitoring_incidents SET severity = $1, affected = $2, updated_at = $3 \
                     WHERE id = $4",
                )
                .bind(&severity)
                .bind(affected)
                .bind(now)
                .bind(row.get::<i64, _>("id"))
                .execute(&mut *conn)
                .await?;
                TransitionKind::Changed
            }
            Some(_) => continue,
        };
        transitions.push(Transition {
            kind,
            component: signal.component.to_owned(),
            reason: signal.reason,
            severity: signal.severity,
            affected: signal.affected,
        });
    }
    for row in &open {
        let component: String = row.get("component");
        let reason: String = row.get("reason");
        let readable = report.readable.iter().any(|c| *c == component);
        if !readable || seen.iter().any(|(c, r)| *c == component && *r == reason) {
            continue;
        }
        sqlx::query(
            "UPDATE monitoring_incidents SET resolved_at = $1, updated_at = $2 WHERE id = $3",
        )
        .bind(now)
        .bind(now)
        .bind(row.get::<i64, _>("id"))
        .execute(&mut *conn)
        .await?;
        transitions.push(Transition {
            kind: TransitionKind::Resolved,
            component,
            reason: parse(&reason)?,
            severity: parse(&row.get::<String, _>("severity"))?,
            affected: to_u64(Some(row.get("affected"))).unwrap_or(0),
        });
    }
    Ok(transitions)
}

/// The newest sample, or `None` before the first one.
pub async fn current(db: &Database) -> Result<Option<Current>, StorageError> {
    let row = sqlx::query("SELECT sampled_at, assessment FROM monitoring_state WHERE id = 1")
        .fetch_optional(db.pool())
        .await?;
    row.map(|row| {
        let json: String = row.try_get("assessment")?;
        Ok(Current {
            sampled_at: UnixMillis(row.try_get("sampled_at")?),
            assessment: serde_json::from_str(&json).map_err(|e| query_err(e.to_string()))?,
        })
    })
    .transpose()
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Coverage {
    pub samples: u64,
    pub unknown_samples: u64,
    pub first_sampled_at: UnixMillis,
    pub last_sampled_at: UnixMillis,
    /// Longest time between consecutive samples ending in this bucket.
    pub max_gap_ms: i64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SeriesPoint {
    pub series: String,
    pub last_status: Status,
    pub worst_status: Status,
    pub expected: Option<u64>,
    pub current: Option<u64>,
    pub outstanding: Option<u64>,
    pub oldest_due_age_secs: Option<u64>,
    /// Trailing-window outcomes as last observed; a gauge, never summed across buckets.
    pub outcomes: BTreeMap<Outcome, u64>,
}

/// One 15-minute interval. No `coverage` means no sample landed in it: an explicit gap.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct HistoryBucket {
    pub bucket_start: UnixMillis,
    pub coverage: Option<Coverage>,
    pub series: Vec<SeriesPoint>,
}

impl HistoryBucket {
    /// Continuous coverage: samples exist, none is more than [`MAX_GAP_MS`] after the previous
    /// one, and the first follows the bucket start closely. A gap is never reported as healthy.
    #[must_use]
    pub fn complete(&self) -> bool {
        self.coverage.as_ref().is_some_and(|c| {
            c.max_gap_ms <= MAX_GAP_MS
                && c.first_sampled_at.as_i64() - self.bucket_start.as_i64() <= MAX_GAP_MS
        })
    }
}

/// Buckets whose start lies in `[from, to)`, ascending, missing ones included as gaps. The range
/// is at most seven days.
pub async fn history(
    db: &Database,
    from: UnixMillis,
    to: UnixMillis,
) -> Result<Vec<HistoryBucket>, StorageError> {
    if to.as_i64() <= from.as_i64() || to.as_i64() - from.as_i64() > MAX_RANGE_MS {
        return Err(query_err("history range out of bounds"));
    }
    let first = bucket_of(from);
    let rows = sqlx::query(
        "SELECT bucket_start, samples, unknown_samples, first_sampled_at, last_sampled_at, \
         max_gap_ms FROM monitoring_buckets WHERE bucket_start >= $1 AND bucket_start < $2 \
         ORDER BY bucket_start",
    )
    .bind(first)
    .bind(to.as_i64())
    .fetch_all(db.pool())
    .await?;
    let series_rows = sqlx::query(
        "SELECT bucket_start, series, last_status, worst_status, expected, current, outstanding, \
         oldest_due_age_secs, outcomes FROM monitoring_bucket_series \
         WHERE bucket_start >= $1 AND bucket_start < $2 ORDER BY bucket_start, series COLLATE \"C\"",
    )
    .bind(first)
    .bind(to.as_i64())
    .fetch_all(db.pool())
    .await?;
    let mut stored: BTreeMap<i64, HistoryBucket> = BTreeMap::new();
    for row in rows {
        let start: i64 = row.try_get("bucket_start")?;
        stored.insert(
            start,
            HistoryBucket {
                bucket_start: UnixMillis(start),
                coverage: Some(Coverage {
                    samples: to_u64(Some(row.try_get("samples")?)).unwrap_or(0),
                    unknown_samples: to_u64(Some(row.try_get("unknown_samples")?)).unwrap_or(0),
                    first_sampled_at: UnixMillis(row.try_get("first_sampled_at")?),
                    last_sampled_at: UnixMillis(row.try_get("last_sampled_at")?),
                    max_gap_ms: row.try_get("max_gap_ms")?,
                }),
                series: Vec::new(),
            },
        );
    }
    for row in series_rows {
        let start: i64 = row.try_get("bucket_start")?;
        let Some(bucket) = stored.get_mut(&start) else {
            continue;
        };
        let outcomes: String = row.try_get("outcomes")?;
        bucket.series.push(SeriesPoint {
            series: row.try_get("series")?,
            last_status: parse(&row.try_get::<String, _>("last_status")?)?,
            worst_status: parse(&row.try_get::<String, _>("worst_status")?)?,
            expected: to_u64(row.try_get("expected")?),
            current: to_u64(row.try_get("current")?),
            outstanding: to_u64(row.try_get("outstanding")?),
            oldest_due_age_secs: to_u64(row.try_get("oldest_due_age_secs")?),
            outcomes: serde_json::from_str(&outcomes).map_err(|e| query_err(e.to_string()))?,
        });
    }
    let mut out = Vec::new();
    let mut start = first;
    while start < to.as_i64() {
        out.push(stored.remove(&start).unwrap_or(HistoryBucket {
            bucket_start: UnixMillis(start),
            coverage: None,
            series: Vec::new(),
        }));
        start += BUCKET_MS;
    }
    Ok(out)
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Incident {
    pub id: i64,
    pub component: String,
    pub reason: ReasonCode,
    pub severity: Status,
    pub affected: u64,
    pub opened_at: UnixMillis,
    pub updated_at: UnixMillis,
    pub resolved_at: Option<UnixMillis>,
}

/// Open and recently resolved incidents, newest first. `before` is the id of the last row of the
/// previous page; `limit` is capped at 100.
pub async fn incidents(
    db: &Database,
    before: Option<i64>,
    limit: u32,
) -> Result<Vec<Incident>, StorageError> {
    let rows = sqlx::query(
        "SELECT id, component, reason, severity, affected, opened_at, updated_at, resolved_at \
         FROM monitoring_incidents WHERE id < $1 ORDER BY id DESC LIMIT $2",
    )
    .bind(before.unwrap_or(i64::MAX))
    .bind(i64::from(limit.min(100)))
    .fetch_all(db.pool())
    .await?;
    rows.iter()
        .map(|row| {
            Ok(Incident {
                id: row.try_get("id")?,
                component: row.try_get("component")?,
                reason: parse(&row.try_get::<String, _>("reason")?)?,
                severity: parse(&row.try_get::<String, _>("severity")?)?,
                affected: to_u64(Some(row.try_get("affected")?)).unwrap_or(0),
                opened_at: UnixMillis(row.try_get("opened_at")?),
                updated_at: UnixMillis(row.try_get("updated_at")?),
                resolved_at: row
                    .try_get::<Option<i64>, _>("resolved_at")?
                    .map(UnixMillis),
            })
        })
        .collect()
}

/// Open incidents by severity.
pub async fn open_incident_counts(db: &Database) -> Result<BTreeMap<Status, u64>, StorageError> {
    let rows = sqlx::query(
        "SELECT severity, count(*) AS n FROM monitoring_incidents WHERE resolved_at IS NULL \
         GROUP BY severity",
    )
    .fetch_all(db.pool())
    .await?;
    rows.iter()
        .map(|row| {
            Ok((
                parse(&row.try_get::<String, _>("severity")?)?,
                to_u64(Some(row.try_get("n")?)).unwrap_or(0),
            ))
        })
        .collect()
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Pruned {
    pub buckets: u64,
    pub incidents: u64,
}

/// Removes buckets that start before `now - 7 days` and resolved incidents resolved before it,
/// at most `batch` of each. Open incidents are never removed. A row exactly at the cutoff stays.
pub async fn prune(db: &Database, now: UnixMillis, batch: u32) -> Result<Pruned, StorageError> {
    let cutoff = now.as_i64().saturating_sub(RETENTION_MS);
    let mut tx = db.begin().await?;
    let buckets = sqlx::query(
        "DELETE FROM monitoring_buckets WHERE bucket_start IN \
         (SELECT bucket_start FROM monitoring_buckets WHERE bucket_start < $1 \
          ORDER BY bucket_start LIMIT $2 FOR UPDATE SKIP LOCKED)",
    )
    .bind(cutoff)
    .bind(i64::from(batch))
    .execute(&mut *tx)
    .await?
    .rows_affected();
    let incidents = sqlx::query(
        "DELETE FROM monitoring_incidents WHERE id IN \
         (SELECT id FROM monitoring_incidents WHERE resolved_at IS NOT NULL AND resolved_at < $1 \
          ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED)",
    )
    .bind(cutoff)
    .bind(i64::from(batch))
    .execute(&mut *tx)
    .await?
    .rows_affected();
    tx.commit().await?;
    Ok(Pruned { buckets, incidents })
}
