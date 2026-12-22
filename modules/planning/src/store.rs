//! PostgreSQL persistence for goals, lines, suggestions, receipts and exports. Every query
//! filters on the workspace; another workspace's id answers not found. Writes lock the workspace
//! row (`FOR NO KEY UPDATE`) and then the goal row, so a refresh, an edit and an export of one
//! goal are decided one after the other. Nothing here logs names, types or quantities.

use kernel::{
    EveCharacterId, GoalState, LinePolicy, LineSpec, PlanningError, StockSource, SuggestionKind,
    SuggestionStatus, TypeId, UnixMillis, WorkspaceId,
};
use platform_storage::{retry_transaction, Database, StorageError};
use sqlx::postgres::PgRow;
use sqlx::{PgConnection, Row};

use crate::rules;

/// Most live goals a workspace may hold.
pub const MAX_ACTIVE_GOALS: i64 = 100;

pub(crate) fn storage(error: impl std::fmt::Display) -> PlanningError {
    tracing::warn!(%error, "planning storage failure");
    PlanningError::Unavailable
}

pub(crate) fn int(value: u64) -> Result<i64, PlanningError> {
    i64::try_from(value).map_err(storage)
}

pub(crate) fn uint(value: i64) -> Result<u64, PlanningError> {
    u64::try_from(value).map_err(storage)
}

fn small(value: i64) -> Result<u32, PlanningError> {
    u32::try_from(value).map_err(storage)
}

fn type_id(value: i64) -> Result<TypeId, PlanningError> {
    Ok(TypeId::new(small(value)?))
}

fn query_err(e: impl std::fmt::Display) -> StorageError {
    StorageError::Query(e.to_string())
}

#[derive(Debug, Clone)]
pub(crate) struct LineRow {
    pub line_no: u32,
    pub type_id: TypeId,
    pub quantity: u64,
    pub policy: LinePolicy,
    pub revision: u32,
    pub active: bool,
}

#[derive(Debug, Clone)]
pub(crate) struct SuggestionRow {
    pub id: String,
    pub line_no: u32,
    pub line_revision: u32,
    pub kind: SuggestionKind,
    pub type_id: TypeId,
    pub quantity: u64,
    pub status: SuggestionStatus,
    pub due_at: Option<UnixMillis>,
    pub committed_at: Option<UnixMillis>,
    /// Receipts of its kind already on the line when it was committed.
    pub received_baseline: u64,
}

#[derive(Debug, Clone)]
pub(crate) struct ReceiptRow {
    pub goal_id: String,
    pub line_no: u32,
    pub kind: ReceiptKind,
    pub source_id: String,
    pub quantity: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub(crate) enum ReceiptKind {
    Pickup,
    Trip,
}

impl ReceiptKind {
    fn text(self) -> &'static str {
        match self {
            ReceiptKind::Pickup => "pickup",
            ReceiptKind::Trip => "trip",
        }
    }
}

#[derive(Debug, Clone)]
pub(crate) struct GoalRow {
    pub id: String,
    pub name: String,
    pub product: TypeId,
    pub units: u64,
    pub source: StockSource,
    pub location_id: u64,
    pub state: GoalState,
    pub plan_id: Option<String>,
    pub consumed_at: Option<UnixMillis>,
    pub delivered_output: Option<u64>,
    pub version: u64,
    pub lines: Vec<LineRow>,
    pub suggestions: Vec<SuggestionRow>,
    pub exported: u64,
}

/// Everything a workspace holds, read in one snapshot.
#[derive(Debug, Clone, Default)]
pub(crate) struct Snapshot {
    pub goals: Vec<GoalRow>,
    /// Receipts of every goal: a source record is attributed once across all of them.
    pub receipts: Vec<ReceiptRow>,
}

/// A suggestion the planner wants open: inserted, or rewritten while still `open`.
#[derive(Debug, Clone)]
pub(crate) struct SuggestionWrite {
    pub id: String,
    pub line_no: u32,
    pub revision: u32,
    pub kind: SuggestionKind,
    pub type_id: TypeId,
    pub quantity: u64,
    pub due_at: Option<UnixMillis>,
}

/// A guarded status change: applies only if the suggestion still has status `from`.
#[derive(Debug, Clone)]
pub(crate) struct StatusChange {
    pub id: String,
    pub from: SuggestionStatus,
    pub to: SuggestionStatus,
}

/// Everything one refresh writes. Every part is idempotent.
#[derive(Debug, Clone, Default)]
pub(crate) struct RefreshWrite {
    pub receipts: Vec<(u32, ReceiptKind, String, u64)>,
    pub consumed: bool,
    pub delivered_output: Option<u64>,
    pub completed: bool,
    pub clear_plan: bool,
    pub suggestions: Vec<SuggestionWrite>,
    pub status_changes: Vec<StatusChange>,
    /// Close every open suggestion of the goal (suggestions off, goal consumed or not active).
    pub supersede_open: bool,
}

#[derive(Clone)]
pub struct PlanningStore {
    db: Database,
}

type Done<T> = Result<Result<T, PlanningError>, StorageError>;

async fn lock_workspace(conn: &mut PgConnection, w: &WorkspaceId) -> Result<bool, sqlx::Error> {
    Ok(sqlx::query(
        "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE",
    )
    .bind(w.as_str())
    .fetch_optional(conn)
    .await?
    .is_some())
}

/// Locks the goal row and returns its state and version, or `None` if the workspace does not own it.
async fn lock_goal(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    goal: &str,
) -> Result<Option<(String, i64)>, sqlx::Error> {
    Ok(sqlx::query(
        "SELECT state, version FROM planning_goals WHERE workspace_id = $1 AND goal_id = $2
         FOR UPDATE",
    )
    .bind(w.as_str())
    .bind(goal)
    .fetch_optional(conn)
    .await?
    .map(|r| (r.get::<String, _>("state"), r.get::<i64, _>("version"))))
}

fn policy_text(p: LinePolicy) -> &'static str {
    match p {
        LinePolicy::Wait => "wait",
        LinePolicy::Buy => "buy",
    }
}

fn policy_parse(t: &str) -> Result<LinePolicy, PlanningError> {
    match t {
        "wait" => Ok(LinePolicy::Wait),
        "buy" => Ok(LinePolicy::Buy),
        other => Err(storage(format!("policy {other}"))),
    }
}

fn state_text(s: GoalState) -> &'static str {
    match s {
        GoalState::Active => "active",
        GoalState::Completed => "completed",
        GoalState::Cancelled => "cancelled",
    }
}

fn state_parse(t: &str) -> Result<GoalState, PlanningError> {
    match t {
        "active" => Ok(GoalState::Active),
        "completed" => Ok(GoalState::Completed),
        "cancelled" => Ok(GoalState::Cancelled),
        other => Err(storage(format!("goal state {other}"))),
    }
}

fn kind_text(k: SuggestionKind) -> &'static str {
    match k {
        SuggestionKind::Pickup => "pickup",
        SuggestionKind::Shopping => "shopping",
    }
}

fn kind_parse(t: &str) -> Result<SuggestionKind, PlanningError> {
    match t {
        "pickup" => Ok(SuggestionKind::Pickup),
        "shopping" => Ok(SuggestionKind::Shopping),
        other => Err(storage(format!("suggestion kind {other}"))),
    }
}

pub(crate) fn status_text(s: SuggestionStatus) -> &'static str {
    match s {
        SuggestionStatus::Open => "open",
        SuggestionStatus::Committed => "committed",
        SuggestionStatus::Superseded => "superseded",
        SuggestionStatus::Fulfilled => "fulfilled",
        SuggestionStatus::Missed => "missed",
        SuggestionStatus::Replanned => "replanned",
    }
}

fn status_parse(t: &str) -> Result<SuggestionStatus, PlanningError> {
    Ok(match t {
        "open" => SuggestionStatus::Open,
        "committed" => SuggestionStatus::Committed,
        "superseded" => SuggestionStatus::Superseded,
        "fulfilled" => SuggestionStatus::Fulfilled,
        "missed" => SuggestionStatus::Missed,
        "replanned" => SuggestionStatus::Replanned,
        other => return Err(storage(format!("suggestion status {other}"))),
    })
}

fn flatten<T>(outcome: Result<Result<T, PlanningError>, StorageError>) -> Result<T, PlanningError> {
    match outcome {
        Ok(inner) => inner,
        Err(StorageError::Conflict) => Err(PlanningError::Conflict),
        Err(e) => Err(storage(e)),
    }
}

/// Closes the open suggestions of `lines` (all lines when `None`). Committed, fulfilled, missed
/// and replanned ones are never touched.
async fn supersede_open(
    tx: &mut PgConnection,
    goal: &str,
    lines: Option<&[i64]>,
    now: i64,
) -> Result<u64, sqlx::Error> {
    let rows = match lines {
        None => sqlx::query(
            "UPDATE planning_suggestions SET status = 'superseded', updated_at = $2
                 WHERE goal_id = $1 AND status = 'open'",
        )
        .bind(goal)
        .bind(now)
        .execute(&mut *tx)
        .await?
        .rows_affected(),
        Some(lines) => sqlx::query(
            "UPDATE planning_suggestions SET status = 'superseded', updated_at = $3
                 WHERE goal_id = $1 AND status = 'open' AND line_no = ANY($2)",
        )
        .bind(goal)
        .bind(lines)
        .bind(now)
        .execute(&mut *tx)
        .await?
        .rows_affected(),
    };
    Ok(rows)
}

/// Rejects a goal whose product would need itself through the active goals of the workspace.
/// Runs under the workspace lock, so two concurrent writes cannot each pass on the old graph.
async fn check_cycle_locked(
    tx: &mut PgConnection,
    w: &WorkspaceId,
    skip: Option<&str>,
    product: TypeId,
    lines: &[LineSpec],
) -> Result<Result<(), PlanningError>, sqlx::Error> {
    let rows = sqlx::query(
        "SELECT g.product_type_id AS product, l.type_id AS input
         FROM planning_goals g JOIN planning_lines l ON l.goal_id = g.goal_id
         WHERE g.workspace_id = $1 AND g.state = 'active' AND l.active = 1
           AND g.goal_id <> $2",
    )
    .bind(w.as_str())
    .bind(skip.unwrap_or(""))
    .fetch_all(&mut *tx)
    .await?;
    let mut edges: std::collections::HashMap<TypeId, Vec<TypeId>> =
        std::collections::HashMap::new();
    for r in &rows {
        let (Ok(from), Ok(to)) = (
            u32::try_from(r.get::<i64, _>("product")),
            u32::try_from(r.get::<i64, _>("input")),
        ) else {
            continue;
        };
        edges
            .entry(TypeId::new(from))
            .or_default()
            .push(TypeId::new(to));
    }
    edges
        .entry(product)
        .or_default()
        .extend(lines.iter().map(|l| l.type_id));
    Ok(if rules::creates_cycle(&edges, product) {
        Err(PlanningError::Invalid(
            "that would make a product need itself through another goal",
        ))
    } else {
        Ok(())
    })
}

async fn bump(tx: &mut PgConnection, goal: &str, now: UnixMillis) -> Result<(), sqlx::Error> {
    sqlx::query(
        "UPDATE planning_goals SET version = version + 1, updated_at = $2 WHERE goal_id = $1",
    )
    .bind(goal)
    .bind(now.as_i64())
    .execute(tx)
    .await?;
    Ok(())
}

async fn insert_line(
    tx: &mut PgConnection,
    w: &WorkspaceId,
    goal: &str,
    line_no: i64,
    spec: &LineSpec,
) -> Result<(), StorageError> {
    sqlx::query(
        "INSERT INTO planning_lines (goal_id, workspace_id, line_no, type_id, quantity, policy,
            revision, active) VALUES ($1, $2, $3, $4, $5, $6, 1, 1)",
    )
    .bind(goal)
    .bind(w.as_str())
    .bind(line_no)
    .bind(i64::from(spec.type_id.get()))
    .bind(i64::try_from(spec.quantity).map_err(query_err)?)
    .bind(policy_text(spec.policy))
    .execute(tx)
    .await?;
    Ok(())
}

/// A new goal: its header and starting lines.
pub(crate) struct NewGoalRow<'a> {
    pub id: &'a str,
    pub name: &'a str,
    pub product: TypeId,
    pub units: u64,
    pub source: StockSource,
    pub location_id: u64,
    pub lines: &'a [LineSpec],
}

impl PlanningStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }

    pub(crate) async fn insert_goal(
        &self,
        w: &WorkspaceId,
        g: &NewGoalRow<'_>,
        now: UnixMillis,
    ) -> Result<(), PlanningError> {
        let (kind, character) = match g.source {
            StockSource::Character(c) => ("character", Some(c.to_db().map_err(storage)?)),
            StockSource::Manual => ("manual", None),
        };
        let units = int(g.units)?;
        let location = int(g.location_id)?;
        let next = i64::try_from(g.lines.len() + 1).map_err(storage)?;
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(PlanningError::NotFound));
            }
            let live: i64 = sqlx::query_scalar(
                "SELECT count(*) FROM planning_goals WHERE workspace_id = $1 AND state = 'active'",
            )
            .bind(w.as_str())
            .fetch_one(&mut *tx)
            .await?;
            if let Err(e) = check_cycle_locked(&mut tx, w, None, g.product, g.lines).await? {
                return Ok(Err(e));
            }
            if live >= MAX_ACTIVE_GOALS {
                return Ok(Err(PlanningError::Invalid(
                    "too many active goals; finish or cancel one first",
                )));
            }
            sqlx::query(
                "INSERT INTO planning_goals (goal_id, workspace_id, name, product_type_id, units,
                    source_kind, source_character_id, location_id, state, next_line_no, version,
                    created_at, updated_at)
                 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active', $9, 1, $10, $10)",
            )
            .bind(g.id)
            .bind(w.as_str())
            .bind(g.name)
            .bind(i64::from(g.product.get()))
            .bind(units)
            .bind(kind)
            .bind(character)
            .bind(location)
            .bind(next)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
            for (i, line) in g.lines.iter().enumerate() {
                let no = i64::try_from(i + 1).map_err(query_err)?;
                insert_line(&mut tx, w, g.id, no, line).await?;
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// Reads every goal of the workspace, with lines, suggestions and receipts, in one snapshot.
    pub(crate) async fn snapshot(&self, w: &WorkspaceId) -> Result<Snapshot, PlanningError> {
        let mut tx = self.db.begin().await.map_err(storage)?;
        sqlx::query("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY")
            .execute(&mut *tx)
            .await
            .map_err(storage)?;
        let goals: Vec<PgRow> = sqlx::query(
            "SELECT goal_id, name, product_type_id, units, source_kind, source_character_id,
                    location_id, state, plan_id, consumed_at, delivered_output, version
             FROM planning_goals WHERE workspace_id = $1 ORDER BY created_at, goal_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *tx)
        .await
        .map_err(storage)?;
        let lines: Vec<PgRow> = sqlx::query(
            "SELECT goal_id, line_no, type_id, quantity, policy, revision, active
             FROM planning_lines WHERE workspace_id = $1 ORDER BY goal_id, line_no",
        )
        .bind(w.as_str())
        .fetch_all(&mut *tx)
        .await
        .map_err(storage)?;
        let suggestions: Vec<PgRow> = sqlx::query(
            "SELECT suggestion_id, goal_id, line_no, line_revision, kind, type_id, quantity, status,
                    due_at, committed_at, received_baseline
             FROM planning_suggestions WHERE workspace_id = $1
             ORDER BY goal_id, line_no, line_revision, kind",
        )
        .bind(w.as_str())
        .fetch_all(&mut *tx)
        .await
        .map_err(storage)?;
        let receipts: Vec<PgRow> = sqlx::query(
            "SELECT goal_id, line_no, source_kind, source_id, quantity
             FROM planning_receipts WHERE workspace_id = $1 ORDER BY goal_id, line_no, source_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *tx)
        .await
        .map_err(storage)?;
        let exports: Vec<PgRow> = sqlx::query(
            "SELECT goal_id, sum(quantity)::BIGINT AS total FROM planning_exports
             WHERE workspace_id = $1 GROUP BY goal_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *tx)
        .await
        .map_err(storage)?;
        tx.commit().await.map_err(storage)?;

        let mut out = Snapshot::default();
        for r in &receipts {
            out.receipts.push(ReceiptRow {
                goal_id: r.get("goal_id"),
                line_no: small(r.get("line_no"))?,
                kind: match r.get::<String, _>("source_kind").as_str() {
                    "pickup" => ReceiptKind::Pickup,
                    _ => ReceiptKind::Trip,
                },
                source_id: r.get("source_id"),
                quantity: uint(r.get("quantity"))?,
            });
        }
        for g in &goals {
            let id: String = g.get("goal_id");
            let source = match g.get::<String, _>("source_kind").as_str() {
                "character" => {
                    let raw: Option<i64> = g.get("source_character_id");
                    StockSource::Character(
                        EveCharacterId::from_db(raw.unwrap_or(-1)).map_err(storage)?,
                    )
                }
                _ => StockSource::Manual,
            };
            let mut row = GoalRow {
                name: g.get("name"),
                product: type_id(g.get("product_type_id"))?,
                units: uint(g.get("units"))?,
                source,
                location_id: uint(g.get("location_id"))?,
                state: state_parse(&g.get::<String, _>("state"))?,
                plan_id: g.get("plan_id"),
                consumed_at: g.get::<Option<i64>, _>("consumed_at").map(UnixMillis),
                delivered_output: g
                    .get::<Option<i64>, _>("delivered_output")
                    .map(uint)
                    .transpose()?,
                version: uint(g.get("version"))?,
                lines: Vec::new(),
                suggestions: Vec::new(),
                exported: 0,
                id: id.clone(),
            };
            for l in lines.iter().filter(|l| l.get::<String, _>("goal_id") == id) {
                row.lines.push(LineRow {
                    line_no: small(l.get("line_no"))?,
                    type_id: type_id(l.get("type_id"))?,
                    quantity: uint(l.get("quantity"))?,
                    policy: policy_parse(&l.get::<String, _>("policy"))?,
                    revision: small(l.get("revision"))?,
                    active: l.get::<i64, _>("active") == 1,
                });
            }
            for s in suggestions
                .iter()
                .filter(|s| s.get::<String, _>("goal_id") == id)
            {
                row.suggestions.push(SuggestionRow {
                    id: s.get("suggestion_id"),
                    line_no: small(s.get("line_no"))?,
                    line_revision: small(s.get("line_revision"))?,
                    kind: kind_parse(&s.get::<String, _>("kind"))?,
                    type_id: type_id(s.get("type_id"))?,
                    quantity: uint(s.get("quantity"))?,
                    status: status_parse(&s.get::<String, _>("status"))?,
                    due_at: s.get::<Option<i64>, _>("due_at").map(UnixMillis),
                    committed_at: s.get::<Option<i64>, _>("committed_at").map(UnixMillis),
                    received_baseline: uint(s.get("received_baseline"))?,
                });
            }
            if let Some(e) = exports.iter().find(|e| e.get::<String, _>("goal_id") == id) {
                row.exported = uint(e.get("total"))?;
            }
            out.goals.push(row);
        }
        Ok(out)
    }

    #[allow(clippy::too_many_arguments)]
    /// Replaces the goal's name, units and lines under the version guard. Open suggestions of a
    /// changed or retired line are superseded; committed ones are never touched.
    pub(crate) async fn edit_goal(
        &self,
        w: &WorkspaceId,
        goal: &str,
        version: u64,
        name: &str,
        units: u64,
        lines: &[LineSpec],
        now: UnixMillis,
    ) -> Result<(), PlanningError> {
        let version = int(version)?;
        let units = int(units)?;
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(PlanningError::NotFound));
            }
            let Some((state, stored)) = lock_goal(&mut tx, w, goal).await? else {
                return Ok(Err(PlanningError::NotFound));
            };
            if stored != version || state != "active" {
                return Ok(Err(PlanningError::Conflict));
            }
            let product: i64 =
                sqlx::query_scalar("SELECT product_type_id FROM planning_goals WHERE goal_id = $1")
                    .bind(goal)
                    .fetch_one(&mut *tx)
                    .await?;
            let product = match u32::try_from(product) {
                Ok(p) => TypeId::new(p),
                Err(_) => return Ok(Err(PlanningError::Unavailable)),
            };
            if let Err(e) = check_cycle_locked(&mut tx, w, Some(goal), product, lines).await? {
                return Ok(Err(e));
            }
            let existing = sqlx::query(
                "SELECT line_no, type_id, quantity, policy, revision, active
                 FROM planning_lines WHERE goal_id = $1 ORDER BY line_no",
            )
            .bind(goal)
            .fetch_all(&mut *tx)
            .await?;
            let mut touched: Vec<i64> = Vec::new();
            let mut kept: Vec<i64> = Vec::new();
            for spec in lines {
                let t = i64::from(spec.type_id.get());
                let q = i64::try_from(spec.quantity).map_err(query_err)?;
                let live = existing
                    .iter()
                    .find(|r| r.get::<i64, _>("type_id") == t && r.get::<i64, _>("active") == 1);
                if let Some(r) = live {
                    let no: i64 = r.get("line_no");
                    kept.push(no);
                    let same = r.get::<i64, _>("quantity") == q
                        && r.get::<String, _>("policy") == policy_text(spec.policy);
                    if !same {
                        sqlx::query(
                            "UPDATE planning_lines SET quantity = $3, policy = $4,
                                revision = revision + 1
                             WHERE goal_id = $1 AND line_no = $2",
                        )
                        .bind(goal)
                        .bind(no)
                        .bind(q)
                        .bind(policy_text(spec.policy))
                        .execute(&mut *tx)
                        .await?;
                        touched.push(no);
                    }
                } else {
                    let no: i64 = sqlx::query_scalar(
                        "UPDATE planning_goals SET next_line_no = next_line_no + 1
                         WHERE goal_id = $1 RETURNING next_line_no - 1",
                    )
                    .bind(goal)
                    .fetch_one(&mut *tx)
                    .await?;
                    insert_line(&mut tx, w, goal, no, spec).await?;
                }
            }
            for r in &existing {
                let no: i64 = r.get("line_no");
                if r.get::<i64, _>("active") == 1 && !kept.contains(&no) {
                    sqlx::query(
                        "UPDATE planning_lines SET active = 0 WHERE goal_id = $1 AND line_no = $2",
                    )
                    .bind(goal)
                    .bind(no)
                    .execute(&mut *tx)
                    .await?;
                    touched.push(no);
                }
            }
            supersede_open(&mut tx, goal, Some(&touched), now.as_i64()).await?;
            sqlx::query("UPDATE planning_goals SET name = $2, units = $3 WHERE goal_id = $1")
                .bind(goal)
                .bind(name)
                .bind(units)
                .execute(&mut *tx)
                .await?;
            bump(&mut tx, goal, now).await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// Closes a line's missed pickups as replanned, raises the line's revision, sets the policy
    /// and supersedes its open suggestions. Committed suggestions stay.
    pub(crate) async fn replan(
        &self,
        w: &WorkspaceId,
        goal: &str,
        version: u64,
        line_no: u32,
        policy: LinePolicy,
        now: UnixMillis,
    ) -> Result<(), PlanningError> {
        let version = int(version)?;
        let line = i64::from(line_no);
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(PlanningError::NotFound));
            }
            let Some((state, stored)) = lock_goal(&mut tx, w, goal).await? else {
                return Ok(Err(PlanningError::NotFound));
            };
            if stored != version || state != "active" {
                return Ok(Err(PlanningError::Conflict));
            }
            let bumped = sqlx::query(
                "UPDATE planning_lines SET policy = $3, revision = revision + 1
                 WHERE goal_id = $1 AND line_no = $2 AND active = 1",
            )
            .bind(goal)
            .bind(line)
            .bind(policy_text(policy))
            .execute(&mut *tx)
            .await?
            .rows_affected();
            if bumped != 1 {
                return Ok(Err(PlanningError::NotFound));
            }
            sqlx::query(
                "UPDATE planning_suggestions SET status = 'replanned', updated_at = $3
                 WHERE goal_id = $1 AND line_no = $2 AND status = 'missed'",
            )
            .bind(goal)
            .bind(line)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
            supersede_open(&mut tx, goal, Some(&[line]), now.as_i64()).await?;
            bump(&mut tx, goal, now).await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    pub(crate) async fn set_plan(
        &self,
        w: &WorkspaceId,
        goal: &str,
        version: u64,
        plan_id: &str,
        now: UnixMillis,
    ) -> Result<(), PlanningError> {
        let version = int(version)?;
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(PlanningError::NotFound));
            }
            let Some((state, stored)) = lock_goal(&mut tx, w, goal).await? else {
                return Ok(Err(PlanningError::NotFound));
            };
            if stored != version || state != "active" {
                return Ok(Err(PlanningError::Conflict));
            }
            // One job backs one goal: its reservation, output and export allowance are not shared.
            let taken: i64 = sqlx::query_scalar(
                "SELECT count(*) FROM planning_goals
                 WHERE workspace_id = $1 AND plan_id = $2 AND goal_id <> $3
                   AND state IN ('active', 'completed')",
            )
            .bind(w.as_str())
            .bind(plan_id)
            .bind(goal)
            .fetch_one(&mut *tx)
            .await?;
            if taken > 0 {
                return Ok(Err(PlanningError::Invalid(
                    "that industry plan already backs another goal",
                )));
            }
            sqlx::query("UPDATE planning_goals SET plan_id = $2 WHERE goal_id = $1")
                .bind(goal)
                .bind(plan_id)
                .execute(&mut *tx)
                .await?;
            bump(&mut tx, goal, now).await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// Cancels the goal and closes its open suggestions. Committed suggestions and receipts stay.
    pub(crate) async fn cancel(
        &self,
        w: &WorkspaceId,
        goal: &str,
        version: u64,
        now: UnixMillis,
    ) -> Result<(), PlanningError> {
        let version = int(version)?;
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(PlanningError::NotFound));
            }
            let Some((state, stored)) = lock_goal(&mut tx, w, goal).await? else {
                return Ok(Err(PlanningError::NotFound));
            };
            if stored != version || state != "active" {
                return Ok(Err(PlanningError::Conflict));
            }
            sqlx::query("UPDATE planning_goals SET state = $2 WHERE goal_id = $1")
                .bind(goal)
                .bind(state_text(GoalState::Cancelled))
                .execute(&mut *tx)
                .await?;
            supersede_open(&mut tx, goal, None, now.as_i64()).await?;
            bump(&mut tx, goal, now).await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// Applies one refresh under the version the caller computed it from. A goal that was
    /// edited meanwhile answers `Conflict` and nothing is written. Every write is idempotent.
    pub(crate) async fn apply_refresh(
        &self,
        w: &WorkspaceId,
        goal: &str,
        version: u64,
        write: &RefreshWrite,
        now: UnixMillis,
    ) -> Result<(), PlanningError> {
        let version = int(version)?;
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(PlanningError::NotFound));
            }
            let Some((_, stored)) = lock_goal(&mut tx, w, goal).await? else {
                return Ok(Err(PlanningError::NotFound));
            };
            if stored != version {
                return Ok(Err(PlanningError::Conflict));
            }
            let mut changed = 0_u64;
            for (line_no, kind, source_id, quantity) in &write.receipts {
                // A record already attributed to another goal stays with that goal; the same
                // goal only ever raises the stored total.
                changed += sqlx::query(
                    "INSERT INTO planning_receipts (workspace_id, goal_id, line_no, source_kind,
                        source_id, quantity, created_at)
                     VALUES ($1, $2, $3, $4, $5, $6, $7)
                     ON CONFLICT (workspace_id, source_kind, source_id) DO UPDATE
                     SET quantity = GREATEST(planning_receipts.quantity, EXCLUDED.quantity)
                     WHERE planning_receipts.goal_id = EXCLUDED.goal_id
                       AND planning_receipts.quantity < EXCLUDED.quantity",
                )
                .bind(w.as_str())
                .bind(goal)
                .bind(i64::from(*line_no))
                .bind(kind.text())
                .bind(source_id)
                .bind(i64::try_from(*quantity).map_err(query_err)?)
                .bind(now.as_i64())
                .execute(&mut *tx)
                .await?
                .rows_affected();
            }
            if write.consumed {
                changed += sqlx::query(
                    "UPDATE planning_goals SET consumed_at = $2
                     WHERE goal_id = $1 AND consumed_at IS NULL",
                )
                .bind(goal)
                .bind(now.as_i64())
                .execute(&mut *tx)
                .await?
                .rows_affected();
            }
            if let Some(out) = write.delivered_output {
                changed += sqlx::query("UPDATE planning_goals SET delivered_output = $2
                     WHERE goal_id = $1 AND delivered_output IS DISTINCT FROM $2")
                    .bind(goal)
                    .bind(i64::try_from(out).map_err(query_err)?)
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
            }
            if write.completed {
                changed += sqlx::query(
                    "UPDATE planning_goals SET state = 'completed'
                     WHERE goal_id = $1 AND state = 'active'",
                )
                .bind(goal)
                .execute(&mut *tx)
                .await?
                .rows_affected();
            }
            if write.clear_plan {
                changed += sqlx::query("UPDATE planning_goals SET plan_id = NULL
                     WHERE goal_id = $1 AND plan_id IS NOT NULL")
                    .bind(goal)
                    .execute(&mut *tx)
                    .await?
                    .rows_affected();
            }
            if write.supersede_open {
                changed += supersede_open(&mut tx, goal, None, now.as_i64()).await?;
            }
            for s in &write.suggestions {
                // Inserts a new suggestion, rewrites one still open or reopens one the planner itself
                // superseded (suggestions switched back on). A committed, fulfilled, missed or
                // replanned row is never rewritten.
                changed += sqlx::query(
                    "INSERT INTO planning_suggestions (suggestion_id, goal_id, workspace_id, line_no,
                        line_revision, kind, type_id, quantity, status, due_at, created_at, updated_at)
                     VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'open', $9, $10, $10)
                     ON CONFLICT (goal_id, line_no, line_revision, kind) DO UPDATE
                     SET quantity = EXCLUDED.quantity, due_at = EXCLUDED.due_at,
                         status = 'open', updated_at = EXCLUDED.updated_at
                     WHERE planning_suggestions.status IN ('open', 'superseded')
                       AND (planning_suggestions.status = 'superseded'
                            OR planning_suggestions.quantity <> EXCLUDED.quantity
                            OR planning_suggestions.due_at IS DISTINCT FROM EXCLUDED.due_at)",
                )
                .bind(&s.id)
                .bind(goal)
                .bind(w.as_str())
                .bind(i64::from(s.line_no))
                .bind(i64::from(s.revision))
                .bind(kind_text(s.kind))
                .bind(i64::from(s.type_id.get()))
                .bind(i64::try_from(s.quantity).map_err(query_err)?)
                .bind(s.due_at.map(UnixMillis::as_i64))
                .bind(now.as_i64())
                .execute(&mut *tx)
                .await?
                .rows_affected();
            }
            for c in &write.status_changes {
                changed += sqlx::query(
                    "UPDATE planning_suggestions SET status = $3, updated_at = $4
                     WHERE suggestion_id = $1 AND goal_id = $5 AND status = $2",
                )
                .bind(&c.id)
                .bind(status_text(c.from))
                .bind(status_text(c.to))
                .bind(now.as_i64())
                .bind(goal)
                .execute(&mut *tx)
                .await?
                .rows_affected();
            }
            // A refresh that wrote something advances the version, so one computed from older
            // state cannot be applied after it.
            if changed > 0 {
                bump(&mut tx, goal, now).await?;
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// Moves an open suggestion to committed and returns its goal. Repeating it answers the same
    /// goal; a suggestion in any other state is a conflict.
    pub(crate) async fn commit_suggestion(
        &self,
        w: &WorkspaceId,
        suggestion: &str,
        now: UnixMillis,
    ) -> Result<String, PlanningError> {
        let outcome: Done<String> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(PlanningError::NotFound));
            }
            let moved: Option<String> = sqlx::query_scalar(
                "UPDATE planning_suggestions SET status = 'committed', committed_at = $3,
                    updated_at = $3,
                    received_baseline = COALESCE((
                        SELECT sum(r.quantity)::BIGINT FROM planning_receipts r
                        WHERE r.goal_id = planning_suggestions.goal_id
                          AND r.line_no = planning_suggestions.line_no
                          AND r.source_kind = CASE planning_suggestions.kind
                              WHEN 'pickup' THEN 'pickup' ELSE 'trip' END), 0)
                 WHERE suggestion_id = $2 AND workspace_id = $1 AND status = 'open'
                 RETURNING goal_id",
            )
            .bind(w.as_str())
            .bind(suggestion)
            .bind(now.as_i64())
            .fetch_optional(&mut *tx)
            .await?;
            let result = if let Some(goal) = moved {
                Ok(goal)
            } else {
                let current = sqlx::query(
                    "SELECT goal_id, status FROM planning_suggestions
                     WHERE suggestion_id = $2 AND workspace_id = $1",
                )
                .bind(w.as_str())
                .bind(suggestion)
                .fetch_optional(&mut *tx)
                .await?;
                match current {
                    None => Err(PlanningError::NotFound),
                    Some(r) if r.get::<String, _>("status") == "committed" => Ok(r.get("goal_id")),
                    Some(_) => Err(PlanningError::Conflict),
                }
            };
            tx.commit().await.map_err(StorageError::from)?;
            Ok(result)
        })
        .await;
        flatten(outcome)
    }

    /// Records an export of delivered surplus, at most `export_limit` in total. The same key
    /// with the same quantity answers success and records nothing.
    pub(crate) async fn record_export(
        &self,
        w: &WorkspaceId,
        goal: &str,
        quantity: u64,
        key: &str,
        now: UnixMillis,
    ) -> Result<(), PlanningError> {
        let q = int(quantity)?;
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(PlanningError::NotFound));
            }
            let goal_row = sqlx::query(
                "SELECT units, delivered_output FROM planning_goals
                 WHERE workspace_id = $1 AND goal_id = $2 FOR UPDATE",
            )
            .bind(w.as_str())
            .bind(goal)
            .fetch_optional(&mut *tx)
            .await?;
            let Some(goal_row) = goal_row else {
                return Ok(Err(PlanningError::NotFound));
            };
            let same_key: Option<i64> = sqlx::query_scalar(
                "SELECT quantity FROM planning_exports WHERE goal_id = $1 AND idempotency_key = $2",
            )
            .bind(goal)
            .bind(key)
            .fetch_optional(&mut *tx)
            .await?;
            if let Some(stored) = same_key {
                return Ok(if stored == q {
                    Ok(())
                } else {
                    Err(PlanningError::Conflict)
                });
            }
            let exported: i64 = sqlx::query_scalar(
                "SELECT COALESCE(sum(quantity), 0)::BIGINT FROM planning_exports WHERE goal_id = $1",
            )
            .bind(goal)
            .fetch_one(&mut *tx)
            .await?;
            let units = u64::try_from(goal_row.get::<i64, _>("units")).unwrap_or(0);
            let delivered = goal_row
                .get::<Option<i64>, _>("delivered_output")
                .and_then(|d| u64::try_from(d).ok());
            let limit = rules::export_limit(delivered, units, u64::try_from(exported).unwrap_or(0));
            if quantity > limit {
                return Ok(Err(PlanningError::Exceeds { available: limit }));
            }
            sqlx::query(
                "INSERT INTO planning_exports (goal_id, workspace_id, idempotency_key, quantity,
                    created_at) VALUES ($1, $2, $3, $4, $5)",
            )
            .bind(goal)
            .bind(w.as_str())
            .bind(key)
            .bind(q)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
            bump(&mut tx, goal, now).await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// Deletes every planning row of the workspace; returns the goals removed.
    pub(crate) async fn erase_workspace(&self, w: &WorkspaceId) -> Result<u64, PlanningError> {
        let outcome: Result<u64, StorageError> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            let removed = sqlx::query("DELETE FROM planning_goals WHERE workspace_id = $1")
                .bind(w.as_str())
                .execute(&mut *tx)
                .await?
                .rows_affected();
            tx.commit().await.map_err(StorageError::from)?;
            Ok(removed)
        })
        .await;
        outcome.map_err(storage)
    }
}
