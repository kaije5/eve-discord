//! PostgreSQL persistence for blueprints and plans. Every query filters on the workspace. Writes
//! that read first lock the workspace row (`FOR NO KEY UPDATE`), as inventory and logistics do, so
//! two requests for one workspace cannot both pass the same check. Nothing here logs recipes,
//! quantities or place ids.

use kernel::{
    BlueprintKind, EveCharacterId, IndustryError, Isk, NewBlueprint, NewPlan, StockSource, TypeId,
    UnixMillis, WorkspaceId,
};
use platform_storage::{retry_transaction, Database, StorageError};
use sqlx::postgres::PgRow;
use sqlx::{PgConnection, Row};

use crate::rules::{self, RuleError};

pub(crate) fn storage(error: impl std::fmt::Display) -> IndustryError {
    // The text can name tables, never a recipe; the caller only learns "unavailable".
    tracing::warn!(%error, "industry storage failure");
    IndustryError::Unavailable
}

pub(crate) fn int(value: u64) -> Result<i64, IndustryError> {
    i64::try_from(value).map_err(storage)
}

pub(crate) fn uint(value: i64) -> Result<u64, IndustryError> {
    u64::try_from(value).map_err(storage)
}

/// The stored lifecycle step of a plan. `Pending` exists only while reservations are taken.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum Phase {
    Pending,
    Reserved,
    Installed,
    Delivered,
    Cancelled,
}

impl Phase {
    fn text(self) -> &'static str {
        match self {
            Phase::Pending => "pending",
            Phase::Reserved => "reserved",
            Phase::Installed => "installed",
            Phase::Delivered => "delivered",
            Phase::Cancelled => "cancelled",
        }
    }

    fn parse(text: &str) -> Result<Self, IndustryError> {
        Ok(match text {
            "pending" => Phase::Pending,
            "reserved" => Phase::Reserved,
            "installed" => Phase::Installed,
            "delivered" => Phase::Delivered,
            "cancelled" => Phase::Cancelled,
            other => return Err(storage(format!("plan state {other}"))),
        })
    }
}

#[derive(Debug, Clone)]
pub(crate) struct BlueprintRow {
    pub id: String,
    pub blueprint_type_id: TypeId,
    pub product_type_id: TypeId,
    pub product_per_run: u64,
    pub kind: BlueprintKind,
    pub runs_remaining: Option<u64>,
    pub me_level: u8,
    pub te_level: u8,
    pub owner: Option<EveCharacterId>,
    pub recipe_version: String,
    pub materials: Vec<(TypeId, u64)>,
    /// Runs of the live plan using this blueprint, if any.
    pub committed_runs: u64,
}

#[derive(Debug, Clone)]
pub(crate) struct InputRow {
    pub type_id: TypeId,
    pub quantity: u64,
    pub reservation_id: Option<String>,
    pub settled: bool,
}

#[derive(Debug, Clone)]
pub(crate) struct PlanRow {
    pub id: String,
    pub workspace: WorkspaceId,
    pub blueprint_id: String,
    pub name: String,
    pub runs: u64,
    pub modifiers_bp: Vec<u32>,
    pub install_fee: Option<Isk>,
    pub source: StockSource,
    pub location_id: u64,
    pub phase: Phase,
    pub ends_at: Option<UnixMillis>,
    pub delivered: Option<u64>,
    pub version: u64,
    pub product_type_id: TypeId,
    pub product_per_run: u64,
    pub inputs: Vec<InputRow>,
}

#[derive(Clone)]
pub struct IndustryStore {
    db: Database,
}

type Done<T> = Result<Result<T, IndustryError>, StorageError>;

/// Locks the workspace row; false when the workspace no longer exists.
pub(crate) async fn lock_workspace(
    conn: &mut PgConnection,
    w: &WorkspaceId,
) -> Result<bool, sqlx::Error> {
    Ok(sqlx::query(
        "SELECT 1::BIGINT FROM accounts_workspaces WHERE workspace_id = $1 FOR NO KEY UPDATE",
    )
    .bind(w.as_str())
    .fetch_optional(conn)
    .await?
    .is_some())
}

fn kind_text(kind: BlueprintKind) -> &'static str {
    match kind {
        BlueprintKind::Original => "original",
        BlueprintKind::Copy => "copy",
    }
}

pub(crate) fn modifiers_text(modifiers: &[u32]) -> String {
    modifiers
        .iter()
        .map(u32::to_string)
        .collect::<Vec<_>>()
        .join(",")
}

pub(crate) fn modifiers_parse(text: &str) -> Result<Vec<u32>, IndustryError> {
    if text.is_empty() {
        return Ok(Vec::new());
    }
    text.split(',')
        .map(|p| p.parse::<u32>().map_err(storage))
        .collect()
}

impl IndustryStore {
    #[must_use]
    pub fn new(db: Database) -> Self {
        Self { db }
    }

    pub(crate) fn db(&self) -> &Database {
        &self.db
    }

    // ---- blueprints ----

    pub(crate) async fn insert_blueprint(
        &self,
        w: &WorkspaceId,
        id: &str,
        b: &NewBlueprint,
        now: UnixMillis,
    ) -> Result<(), IndustryError> {
        let rows = (|| -> Result<_, IndustryError> {
            Ok((
                int(u64::from(b.blueprint_type_id.get()))?,
                int(u64::from(b.product_type_id.get()))?,
                int(b.product_per_run)?,
                b.runs_remaining.map(int).transpose()?,
                b.owner.map(|o| o.to_db().map_err(storage)).transpose()?,
            ))
        })()?;
        let (blueprint_type, product_type, per_run, runs, owner) = rows;
        let outcome: Result<bool, StorageError> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(false);
            }
            sqlx::query(
                "INSERT INTO industry_blueprints (blueprint_id, workspace_id, blueprint_type_id,
                    product_type_id, product_per_run, kind, runs_remaining, me_level, te_level,
                    owner_character_id, recipe_version, created_at, updated_at)
                 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12)",
            )
            .bind(id)
            .bind(w.as_str())
            .bind(blueprint_type)
            .bind(product_type)
            .bind(per_run)
            .bind(kind_text(b.kind))
            .bind(runs)
            .bind(i64::from(b.me_level))
            .bind(i64::from(b.te_level))
            .bind(owner)
            .bind(&b.recipe_version)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
            for (type_id, base) in &b.materials {
                sqlx::query(
                    "INSERT INTO industry_recipe_materials (blueprint_id, workspace_id, type_id,
                        base_quantity) VALUES ($1, $2, $3, $4)",
                )
                .bind(id)
                .bind(w.as_str())
                .bind(i64::from(type_id.get()))
                .bind(i64::try_from(*base).map_err(|e| StorageError::Query(e.to_string()))?)
                .execute(&mut *tx)
                .await?;
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(true)
        })
        .await;
        match outcome {
            Ok(true) => Ok(()),
            Ok(false) => Err(IndustryError::NotFound),
            Err(StorageError::Conflict) => Err(IndustryError::Conflict),
            Err(e) => Err(storage(e)),
        }
    }

    pub(crate) async fn blueprint(
        &self,
        w: &WorkspaceId,
        id: &str,
    ) -> Result<Option<BlueprintRow>, IndustryError> {
        let mut conn = self.db.pool().acquire().await.map_err(storage)?;
        blueprint_in(&mut conn, w, id).await
    }

    pub(crate) async fn blueprints(
        &self,
        w: &WorkspaceId,
    ) -> Result<Vec<BlueprintRow>, IndustryError> {
        let mut conn = self.db.pool().acquire().await.map_err(storage)?;
        let ids: Vec<String> = sqlx::query_scalar(
            "SELECT blueprint_id FROM industry_blueprints WHERE workspace_id = $1
             ORDER BY created_at, blueprint_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await
        .map_err(storage)?;
        let mut out = Vec::new();
        for id in ids {
            if let Some(row) = blueprint_in(&mut conn, w, &id).await? {
                out.push(row);
            }
        }
        Ok(out)
    }

    // ---- plans ----

    /// Inserts a `pending` plan with its inputs if the blueprint is free and the runs fit. The
    /// blueprint row is locked so two plans for one blueprint, or two plans racing for the last
    /// runs of a copy, cannot both pass.
    pub(crate) async fn insert_pending(
        &self,
        w: &WorkspaceId,
        plan_id: &str,
        plan: &NewPlan,
        inputs: &[(TypeId, u64)],
        now: UnixMillis,
    ) -> Result<(), IndustryError> {
        let (source_kind, source_character) = match plan.source {
            StockSource::Character(c) => ("character", Some(c.to_db().map_err(storage)?)),
            StockSource::Manual => ("manual", None),
        };
        let runs = int(plan.runs)?;
        let location = int(plan.location_id)?;
        let fee = plan.install_fee.map(Isk::hundredths);
        let modifiers = modifiers_text(&plan.facility_modifiers_bp);
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(IndustryError::NotFound));
            }
            // Lock the blueprint so two plans for it, or two plans racing for the last runs of a
            // copy, are decided one after the other.
            sqlx::query(
                "SELECT 1::BIGINT FROM industry_blueprints
                 WHERE workspace_id = $1 AND blueprint_id = $2 FOR UPDATE",
            )
            .bind(w.as_str())
            .bind(&plan.blueprint_id)
            .fetch_optional(&mut *tx)
            .await?;
            let blueprint = match blueprint_in(&mut tx, w, &plan.blueprint_id).await {
                Ok(Some(b)) => b,
                Ok(None) => return Ok(Err(IndustryError::NotFound)),
                Err(e) => return Ok(Err(e)),
            };
            if blueprint.committed_runs > 0 {
                return Ok(Err(IndustryError::Conflict));
            }
            if let Err(e) = rules::validate_runs(
                blueprint.kind,
                blueprint.runs_remaining,
                blueprint.committed_runs,
                plan.runs,
            ) {
                return Ok(Err(rule_error(e)));
            }
            sqlx::query(
                "INSERT INTO industry_plans (plan_id, workspace_id, blueprint_id, name, runs,
                    modifiers_bp, install_fee_hundredths, source_kind, source_character_id,
                    location_id, state, version, created_at, updated_at)
                 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'pending', 1, $11, $11)",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .bind(&plan.blueprint_id)
            .bind(&plan.name)
            .bind(runs)
            .bind(&modifiers)
            .bind(fee)
            .bind(source_kind)
            .bind(source_character)
            .bind(location)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
            for (type_id, quantity) in inputs {
                sqlx::query(
                    "INSERT INTO industry_plan_inputs (plan_id, workspace_id, type_id, quantity)
                     VALUES ($1, $2, $3, $4)",
                )
                .bind(plan_id)
                .bind(w.as_str())
                .bind(i64::from(type_id.get()))
                .bind(i64::try_from(*quantity).map_err(|e| StorageError::Query(e.to_string()))?)
                .execute(&mut *tx)
                .await?;
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    pub(crate) async fn plan(
        &self,
        w: &WorkspaceId,
        id: &str,
    ) -> Result<Option<PlanRow>, IndustryError> {
        let mut conn = self.db.pool().acquire().await.map_err(storage)?;
        plan_in(&mut conn, w, id).await
    }

    /// The pilot's plans, newest first. `pending` plans are an implementation detail and not
    /// listed.
    pub(crate) async fn plans(&self, w: &WorkspaceId) -> Result<Vec<PlanRow>, IndustryError> {
        let mut conn = self.db.pool().acquire().await.map_err(storage)?;
        let ids: Vec<String> = sqlx::query_scalar(
            "SELECT plan_id FROM industry_plans WHERE workspace_id = $1 AND state <> 'pending'
             ORDER BY created_at DESC, plan_id",
        )
        .bind(w.as_str())
        .fetch_all(&mut *conn)
        .await
        .map_err(storage)?;
        let mut out = Vec::new();
        for id in ids {
            if let Some(row) = plan_in(&mut conn, w, &id).await? {
                out.push(row);
            }
        }
        Ok(out)
    }

    /// Records the reservations and moves `pending` to `reserved`.
    pub(crate) async fn mark_reserved(
        &self,
        w: &WorkspaceId,
        plan_id: &str,
        reservations: &[(TypeId, String)],
        now: UnixMillis,
    ) -> Result<(), IndustryError> {
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(IndustryError::NotFound));
            }
            let moved = sqlx::query(
                "UPDATE industry_plans SET state = 'reserved', version = version + 1, updated_at = $3
                 WHERE plan_id = $1 AND workspace_id = $2 AND state = 'pending'",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?
            .rows_affected();
            if moved != 1 {
                return Ok(Err(IndustryError::Conflict));
            }
            for (type_id, reservation) in reservations {
                sqlx::query(
                    "UPDATE industry_plan_inputs SET reservation_id = $4
                     WHERE plan_id = $1 AND workspace_id = $2 AND type_id = $3",
                )
                .bind(plan_id)
                .bind(w.as_str())
                .bind(i64::from(type_id.get()))
                .bind(reservation)
                .execute(&mut *tx)
                .await?;
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// Removes a plan that never got past `pending`: it held no stock the pilot ever saw, so it
    /// leaves no history. Does nothing for a plan in any other state.
    pub(crate) async fn discard_pending(
        &self,
        w: &WorkspaceId,
        plan_id: &str,
    ) -> Result<(), IndustryError> {
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(IndustryError::NotFound));
            }
            let pending: Option<String> = sqlx::query_scalar(
                "SELECT plan_id FROM industry_plans
                 WHERE plan_id = $1 AND workspace_id = $2 AND state = 'pending' FOR UPDATE",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .fetch_optional(&mut *tx)
            .await?;
            if pending.is_some() {
                sqlx::query("DELETE FROM industry_plan_inputs WHERE plan_id = $1")
                    .bind(plan_id)
                    .execute(&mut *tx)
                    .await?;
                sqlx::query("DELETE FROM industry_plans WHERE plan_id = $1")
                    .bind(plan_id)
                    .execute(&mut *tx)
                    .await?;
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// Moves a plan from one of `from` to `Cancelled`, guarded by the state read. Inputs that
    /// hold no reservation count as settled.
    pub(crate) async fn cancel(
        &self,
        w: &WorkspaceId,
        plan_id: &str,
        from: &[Phase],
        now: UnixMillis,
    ) -> Result<(), IndustryError> {
        let from: Vec<String> = from.iter().map(|p| p.text().to_owned()).collect();
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(IndustryError::NotFound));
            }
            let moved = sqlx::query(
                "UPDATE industry_plans SET state = 'cancelled', version = version + 1, updated_at = $3
                 WHERE plan_id = $1 AND workspace_id = $2 AND state = ANY($4)",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .bind(now.as_i64())
            .bind(&from)
            .execute(&mut *tx)
            .await?
            .rows_affected();
            if moved != 1 {
                return Ok(Err(IndustryError::Conflict));
            }
            sqlx::query(
                "UPDATE industry_plan_inputs SET settled = 1
                 WHERE plan_id = $1 AND workspace_id = $2 AND reservation_id IS NULL",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .execute(&mut *tx)
            .await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// `reserved` to `installed`, guarded by the version. A copy loses the plan's runs here, in
    /// the same transaction, so a repeated install cannot take them twice.
    pub(crate) async fn install(
        &self,
        w: &WorkspaceId,
        plan_id: &str,
        expected_version: u64,
        ends_at: UnixMillis,
        now: UnixMillis,
    ) -> Result<(), IndustryError> {
        let expected = int(expected_version)?;
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(IndustryError::NotFound));
            }
            let moved = sqlx::query(
                "UPDATE industry_plans SET state = 'installed', ends_at = $4,
                    version = version + 1, updated_at = $5
                 WHERE plan_id = $1 AND workspace_id = $2 AND state = 'reserved' AND version = $3",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .bind(expected)
            .bind(ends_at.as_i64())
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?
            .rows_affected();
            if moved != 1 {
                return Ok(Err(IndustryError::Conflict));
            }
            let spent = sqlx::query(
                "UPDATE industry_blueprints b SET runs_remaining = b.runs_remaining - p.runs,
                    updated_at = $3
                 FROM industry_plans p
                 WHERE p.plan_id = $1 AND p.workspace_id = $2 AND b.blueprint_id = p.blueprint_id
                   AND b.kind = 'copy' AND b.runs_remaining >= p.runs",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?
            .rows_affected();
            let is_copy: Option<String> = sqlx::query_scalar(
                "SELECT b.kind FROM industry_plans p
                 JOIN industry_blueprints b ON b.blueprint_id = p.blueprint_id
                 WHERE p.plan_id = $1 AND p.workspace_id = $2",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .fetch_optional(&mut *tx)
            .await?;
            if is_copy.as_deref() == Some("copy") && spent != 1 {
                // The copy has fewer runs than the plan: rolled back, nothing installed.
                return Ok(Err(IndustryError::Conflict));
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    /// `installed` to `delivered`, guarded by the state.
    pub(crate) async fn deliver(
        &self,
        w: &WorkspaceId,
        plan_id: &str,
        quantity: u64,
        now: UnixMillis,
    ) -> Result<(), IndustryError> {
        let quantity = int(quantity)?;
        let outcome: Done<()> = retry_transaction(&self.db, 4, || async {
            let mut tx = self.db.begin().await?;
            if !lock_workspace(&mut tx, w).await? {
                return Ok(Err(IndustryError::NotFound));
            }
            let moved = sqlx::query(
                "UPDATE industry_plans SET state = 'delivered', delivered_quantity = $3,
                    version = version + 1, updated_at = $4
                 WHERE plan_id = $1 AND workspace_id = $2 AND state = 'installed'",
            )
            .bind(plan_id)
            .bind(w.as_str())
            .bind(quantity)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?
            .rows_affected();
            if moved != 1 {
                return Ok(Err(IndustryError::Conflict));
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(Ok(()))
        })
        .await;
        flatten(outcome)
    }

    pub(crate) async fn settle_input(
        &self,
        w: &WorkspaceId,
        plan_id: &str,
        type_id: TypeId,
    ) -> Result<(), IndustryError> {
        sqlx::query(
            "UPDATE industry_plan_inputs SET settled = 1
             WHERE plan_id = $1 AND workspace_id = $2 AND type_id = $3",
        )
        .bind(plan_id)
        .bind(w.as_str())
        .bind(i64::from(type_id.get()))
        .execute(self.db.pool())
        .await
        .map_err(storage)?;
        Ok(())
    }

    /// Plans that need work: installed, delivered or cancelled with an input inventory has not
    /// been told about, or `pending` for longer than `stale_before`. Ordered by plan id; pass the
    /// last id seen as `after` to read the next batch.
    pub(crate) async fn unsettled(
        &self,
        stale_before: UnixMillis,
        after: &str,
        limit: i64,
    ) -> Result<Vec<(WorkspaceId, String)>, IndustryError> {
        let rows = sqlx::query(
            "SELECT DISTINCT p.workspace_id, p.plan_id FROM industry_plans p
             WHERE p.plan_id > $3 AND (p.state IN ('installed', 'delivered', 'cancelled') AND EXISTS (
                        SELECT 1 FROM industry_plan_inputs i
                        WHERE i.plan_id = p.plan_id AND i.settled = 0 AND i.reservation_id IS NOT NULL))
                OR (p.plan_id > $3 AND p.state = 'pending' AND p.updated_at < $1)
             ORDER BY p.plan_id LIMIT $2",
        )
        .bind(stale_before.as_i64())
        .bind(limit)
        .bind(after)
        .fetch_all(self.db.pool())
        .await
        .map_err(storage)?;
        rows.iter()
            .map(|r| {
                let w: String = r.try_get("workspace_id").map_err(storage)?;
                let id: String = r.try_get("plan_id").map_err(storage)?;
                Ok((w.parse().map_err(storage)?, id))
            })
            .collect()
    }
}

fn flatten<T>(outcome: Done<T>) -> Result<T, IndustryError> {
    match outcome {
        Ok(inner) => inner,
        Err(StorageError::Conflict) => Err(IndustryError::Conflict),
        Err(e) => Err(storage(e)),
    }
}

pub(crate) fn rule_error(e: RuleError) -> IndustryError {
    IndustryError::Invalid(match e {
        RuleError::ZeroRuns => "Runs must be at least 1.",
        RuleError::TooManyRuns => "That is more runs than one job can take.",
        RuleError::RunsExceeded { .. } => "This copy does not have that many runs left.",
        RuleError::BadMaterialEfficiency => "Material efficiency is 0 to 10.",
        RuleError::BadModifier => "A facility reduction is 0 to 100 percent.",
        RuleError::TooManyModifiers => "Use at most 4 facility reductions.",
        RuleError::OutOfRange => "A quantity is out of range.",
    })
}

async fn blueprint_in(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
) -> Result<Option<BlueprintRow>, IndustryError> {
    let Some(r) = sqlx::query(
        "SELECT blueprint_id, blueprint_type_id, product_type_id, product_per_run, kind,
            runs_remaining, me_level, te_level, owner_character_id, recipe_version
         FROM industry_blueprints WHERE workspace_id = $1 AND blueprint_id = $2",
    )
    .bind(w.as_str())
    .bind(id)
    .fetch_optional(&mut *conn)
    .await
    .map_err(storage)?
    else {
        return Ok(None);
    };
    let materials: Vec<PgRow> = sqlx::query(
        "SELECT type_id, base_quantity FROM industry_recipe_materials
         WHERE workspace_id = $1 AND blueprint_id = $2 ORDER BY type_id",
    )
    .bind(w.as_str())
    .bind(id)
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    let committed: Option<i64> = sqlx::query_scalar(
        "SELECT SUM(runs)::BIGINT FROM industry_plans
         WHERE workspace_id = $1 AND blueprint_id = $2 AND state IN ('pending', 'reserved', 'installed')",
    )
    .bind(w.as_str())
    .bind(id)
    .fetch_one(&mut *conn)
    .await
    .map_err(storage)?;
    let kind: String = r.try_get("kind").map_err(storage)?;
    let runs: Option<i64> = r.try_get("runs_remaining").map_err(storage)?;
    let owner: Option<i64> = r.try_get("owner_character_id").map_err(storage)?;
    Ok(Some(BlueprintRow {
        id: r.try_get("blueprint_id").map_err(storage)?,
        blueprint_type_id: type_id(r.try_get("blueprint_type_id").map_err(storage)?)?,
        product_type_id: type_id(r.try_get("product_type_id").map_err(storage)?)?,
        product_per_run: uint(r.try_get("product_per_run").map_err(storage)?)?,
        kind: if kind == "copy" {
            BlueprintKind::Copy
        } else {
            BlueprintKind::Original
        },
        runs_remaining: runs.map(uint).transpose()?,
        me_level: u8::try_from(r.try_get::<i64, _>("me_level").map_err(storage)?)
            .map_err(storage)?,
        te_level: u8::try_from(r.try_get::<i64, _>("te_level").map_err(storage)?)
            .map_err(storage)?,
        owner: owner
            .map(|o| EveCharacterId::from_db(o).map_err(storage))
            .transpose()?,
        recipe_version: r.try_get("recipe_version").map_err(storage)?,
        materials: materials
            .iter()
            .map(|m| {
                Ok((
                    type_id(m.try_get("type_id").map_err(storage)?)?,
                    uint(m.try_get("base_quantity").map_err(storage)?)?,
                ))
            })
            .collect::<Result<_, IndustryError>>()?,
        committed_runs: committed.map(uint).transpose()?.unwrap_or(0),
    }))
}

fn type_id(raw: i64) -> Result<TypeId, IndustryError> {
    u32::try_from(raw).map(TypeId::new).map_err(storage)
}

async fn plan_in(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
) -> Result<Option<PlanRow>, IndustryError> {
    let Some(r) = sqlx::query(
        "SELECT p.plan_id, p.workspace_id, p.blueprint_id, p.name, p.runs,
            p.modifiers_bp, p.install_fee_hundredths, p.source_kind, p.source_character_id,
            p.location_id, p.state, p.ends_at, p.delivered_quantity, p.version,
            b.product_type_id, b.product_per_run
         FROM industry_plans p JOIN industry_blueprints b ON b.blueprint_id = p.blueprint_id
         WHERE p.workspace_id = $1 AND p.plan_id = $2",
    )
    .bind(w.as_str())
    .bind(id)
    .fetch_optional(&mut *conn)
    .await
    .map_err(storage)?
    else {
        return Ok(None);
    };
    let inputs: Vec<PgRow> = sqlx::query(
        "SELECT type_id, quantity, reservation_id, settled FROM industry_plan_inputs
         WHERE workspace_id = $1 AND plan_id = $2 ORDER BY type_id",
    )
    .bind(w.as_str())
    .bind(id)
    .fetch_all(&mut *conn)
    .await
    .map_err(storage)?;
    let source_kind: String = r.try_get("source_kind").map_err(storage)?;
    let character: Option<i64> = r.try_get("source_character_id").map_err(storage)?;
    let source = match (source_kind.as_str(), character) {
        ("character", Some(c)) => {
            StockSource::Character(EveCharacterId::from_db(c).map_err(storage)?)
        }
        _ => StockSource::Manual,
    };
    let fee: Option<i64> = r.try_get("install_fee_hundredths").map_err(storage)?;
    let ends: Option<i64> = r.try_get("ends_at").map_err(storage)?;
    let delivered: Option<i64> = r.try_get("delivered_quantity").map_err(storage)?;
    let state: String = r.try_get("state").map_err(storage)?;
    let modifiers: String = r.try_get("modifiers_bp").map_err(storage)?;
    Ok(Some(PlanRow {
        id: r.try_get("plan_id").map_err(storage)?,
        workspace: w.clone(),
        blueprint_id: r.try_get("blueprint_id").map_err(storage)?,
        name: r.try_get("name").map_err(storage)?,
        runs: uint(r.try_get("runs").map_err(storage)?)?,
        modifiers_bp: modifiers_parse(&modifiers)?,
        install_fee: fee.map(Isk::from_hundredths),
        source,
        location_id: uint(r.try_get("location_id").map_err(storage)?)?,
        phase: Phase::parse(&state)?,
        ends_at: ends.map(UnixMillis),
        delivered: delivered.map(uint).transpose()?,
        version: uint(r.try_get("version").map_err(storage)?)?,
        product_type_id: type_id(r.try_get("product_type_id").map_err(storage)?)?,
        product_per_run: uint(r.try_get("product_per_run").map_err(storage)?)?,
        inputs: inputs
            .iter()
            .map(|i| {
                Ok(InputRow {
                    type_id: type_id(i.try_get("type_id").map_err(storage)?)?,
                    quantity: uint(i.try_get("quantity").map_err(storage)?)?,
                    reservation_id: i.try_get("reservation_id").map_err(storage)?,
                    settled: i.try_get::<i64, _>("settled").map_err(storage)? == 1,
                })
            })
            .collect::<Result<_, IndustryError>>()?,
    }))
}
