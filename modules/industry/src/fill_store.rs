//! PostgreSQL persistence for L01 (ADR 0038): the shared SDE recipe snapshot and public cost
//! data, per-character observations from ESI and the pilot's facility profiles. Observations are
//! replaced whole in one transaction after the rows are validated, so a failed sync leaves the
//! previous set. Nothing here logs ids, recipes or quantities.

use std::collections::{BTreeMap, HashMap};

use futures_util::future::BoxFuture;
use kernel::{
    BlueprintKind, EveCharacterId, FacilityProfile, IndustryError, TypeId, UnixMillis, WorkspaceId,
};
use platform_eve::{EsiBlueprint, EsiCostIndex, EsiJob, EsiPrice, EsiStanding, SdeRecipe};
use platform_storage::{retry_transaction, StorageError};
use sqlx::Row;

use crate::rules::{MAX_JOB_RUNS, MAX_MODIFIERS};
use crate::store::{int, lock_workspace, modifiers_parse, modifiers_text, storage, uint};
use crate::IndustryStore;

/// Most blueprints stored for one character.
pub const MAX_BLUEPRINTS: usize = 20_000;
/// Most live jobs stored for one character.
pub const MAX_JOBS: usize = 5_000;
const MAX_SKILLS: usize = 2_000;
const MAX_STANDINGS: usize = 10_000;
/// Facility profiles one workspace can keep.
pub const MAX_PROFILES: i64 = 20;

/// Which list an observation is.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ObsSource {
    Blueprints,
    Jobs,
    Skills,
    Standings,
}

impl ObsSource {
    pub(crate) fn text(self) -> &'static str {
        match self {
            Self::Blueprints => "blueprints",
            Self::Jobs => "jobs",
            Self::Skills => "skills",
            Self::Standings => "standings",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SdeState {
    pub release_id: String,
    pub table_version: String,
    pub loaded_at: UnixMillis,
    /// The last time a check confirmed that `table_version` is the current one.
    pub checked_at: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoredRecipe {
    pub blueprint_type_id: TypeId,
    pub product_type_id: TypeId,
    pub product_per_run: u64,
    pub time_seconds: u64,
    pub materials: Vec<(TypeId, u64)>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CostState {
    pub indices_observed_at: Option<UnixMillis>,
    pub prices_observed_at: Option<UnixMillis>,
    pub loaded_at: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ObsState {
    pub observed_at: Option<UnixMillis>,
    pub synced_at: UnixMillis,
    pub rows: u64,
}

fn opt_millis(value: Option<i64>) -> Option<UnixMillis> {
    value.map(UnixMillis)
}

fn db_character(c: EveCharacterId) -> Result<i64, IndustryError> {
    c.to_db().map_err(storage)
}

fn big(value: u64) -> Result<i64, StorageError> {
    i64::try_from(value).map_err(|e| StorageError::Query(e.to_string()))
}

impl IndustryStore {
    // ---- SDE recipes ----

    /// Replaces the recipe snapshot with `recipes`, unless `table_version` is already loaded.
    /// `true` when it replaced. A material listed twice in one recipe has its quantities added.
    pub async fn replace_sde_recipes(
        &self,
        release_id: &str,
        table_version: &str,
        recipes: &[SdeRecipe],
        now: UnixMillis,
    ) -> Result<bool, IndustryError> {
        let mut blueprint = Vec::with_capacity(recipes.len());
        let mut product = Vec::with_capacity(recipes.len());
        let mut per_run = Vec::with_capacity(recipes.len());
        let mut seconds = Vec::with_capacity(recipes.len());
        let (mut m_bp, mut m_type, mut m_qty) = (Vec::new(), Vec::new(), Vec::new());
        for r in recipes {
            blueprint.push(i64::from(r.blueprint_type_id.get()));
            product.push(i64::from(r.product_type_id.get()));
            per_run.push(int(r.product_per_run)?);
            seconds.push(int(r.time_seconds)?);
            let mut sums: BTreeMap<u32, u64> = BTreeMap::new();
            for (type_id, quantity) in &r.materials {
                let slot = sums.entry(type_id.get()).or_insert(0);
                *slot = slot.saturating_add(*quantity);
            }
            for (type_id, quantity) in sums {
                m_bp.push(i64::from(r.blueprint_type_id.get()));
                m_type.push(i64::from(type_id));
                m_qty.push(int(quantity)?);
            }
        }
        let outcome: Result<bool, StorageError> = retry_transaction(self.db(), 4, || async {
            let mut tx = self.db().begin().await?;
            let current: Option<String> = sqlx::query_scalar(
                "SELECT table_version FROM industry_sde_state WHERE id = 1 FOR UPDATE",
            )
            .fetch_optional(&mut *tx)
            .await?;
            if current.as_deref() == Some(table_version) {
                return Ok(false);
            }
            sqlx::query("DELETE FROM industry_sde_recipes")
                .execute(&mut *tx)
                .await?;
            sqlx::query(
                "INSERT INTO industry_sde_recipes (blueprint_type_id, product_type_id,
                    product_per_run, time_seconds)
                 SELECT * FROM UNNEST($1::BIGINT[], $2::BIGINT[], $3::BIGINT[], $4::BIGINT[])",
            )
            .bind(&blueprint)
            .bind(&product)
            .bind(&per_run)
            .bind(&seconds)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "INSERT INTO industry_sde_recipe_materials (blueprint_type_id, type_id, base_quantity)
                 SELECT * FROM UNNEST($1::BIGINT[], $2::BIGINT[], $3::BIGINT[])",
            )
            .bind(&m_bp)
            .bind(&m_type)
            .bind(&m_qty)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "INSERT INTO industry_sde_state (id, release_id, table_version, loaded_at, checked_at)
                 VALUES (1, $1, $2, $3, $3)
                 ON CONFLICT (id) DO UPDATE SET release_id = EXCLUDED.release_id,
                    table_version = EXCLUDED.table_version, loaded_at = EXCLUDED.loaded_at,
                    checked_at = EXCLUDED.checked_at",
            )
            .bind(release_id)
            .bind(table_version)
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(true)
        })
        .await;
        outcome.map_err(storage)
    }

    pub async fn sde_state(&self) -> Result<Option<SdeState>, IndustryError> {
        let row = sqlx::query(
            "SELECT release_id, table_version, loaded_at, checked_at FROM industry_sde_state
             WHERE id = 1",
        )
        .fetch_optional(self.db().pool())
        .await
        .map_err(storage)?;
        row.map(|r| {
            Ok(SdeState {
                release_id: r.try_get("release_id").map_err(storage)?,
                table_version: r.try_get("table_version").map_err(storage)?,
                loaded_at: UnixMillis(r.try_get("loaded_at").map_err(storage)?),
                checked_at: UnixMillis(r.try_get("checked_at").map_err(storage)?),
            })
        })
        .transpose()
    }

    /// Records that a check found `table_version` still current. A check of an older version
    /// (a refresh won the race) changes nothing.
    pub async fn confirm_sde_version(
        &self,
        table_version: &str,
        now: UnixMillis,
    ) -> Result<(), IndustryError> {
        sqlx::query(
            "UPDATE industry_sde_state SET checked_at = GREATEST(checked_at, $2)
             WHERE id = 1 AND table_version = $1",
        )
        .bind(table_version)
        .bind(now.as_i64())
        .execute(self.db().pool())
        .await
        .map_err(storage)?;
        Ok(())
    }

    pub async fn sde_recipe(
        &self,
        blueprint_type: TypeId,
    ) -> Result<Option<StoredRecipe>, IndustryError> {
        Ok(self
            .sde_recipe_versioned(blueprint_type)
            .await?
            .map(|r| r.0))
    }

    /// A recipe with the SDE release it came from, read from one snapshot so a refresh that
    /// commits meanwhile cannot mix an old header, new materials and the wrong release.
    pub async fn sde_recipe_versioned(
        &self,
        blueprint_type: TypeId,
    ) -> Result<Option<(StoredRecipe, String)>, IndustryError> {
        let id = i64::from(blueprint_type.get());
        let mut tx = self.db().begin().await.map_err(storage)?;
        sqlx::query("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY")
            .execute(&mut *tx)
            .await
            .map_err(storage)?;
        let release: Option<String> =
            sqlx::query_scalar("SELECT release_id FROM industry_sde_state WHERE id = 1")
                .fetch_optional(&mut *tx)
                .await
                .map_err(storage)?;
        let head = sqlx::query(
            "SELECT product_type_id, product_per_run, time_seconds FROM industry_sde_recipes
             WHERE blueprint_type_id = $1",
        )
        .bind(id)
        .fetch_optional(&mut *tx)
        .await
        .map_err(storage)?;
        let (Some(head), Some(release)) = (head, release) else {
            return Ok(None);
        };
        let materials = sqlx::query(
            "SELECT type_id, base_quantity FROM industry_sde_recipe_materials
             WHERE blueprint_type_id = $1 ORDER BY type_id",
        )
        .bind(id)
        .fetch_all(&mut *tx)
        .await
        .map_err(storage)?;
        let type_id = |v: i64| u32::try_from(v).map(TypeId::new).map_err(storage);
        tx.commit().await.map_err(storage)?;
        let recipe = StoredRecipe {
            blueprint_type_id: blueprint_type,
            product_type_id: type_id(head.try_get("product_type_id").map_err(storage)?)?,
            product_per_run: uint(head.try_get("product_per_run").map_err(storage)?)?,
            time_seconds: uint(head.try_get("time_seconds").map_err(storage)?)?,
            materials: materials
                .iter()
                .map(|r| {
                    Ok((
                        type_id(r.try_get("type_id").map_err(storage)?)?,
                        uint(r.try_get("base_quantity").map_err(storage)?)?,
                    ))
                })
                .collect::<Result<_, IndustryError>>()?,
        };
        Ok(Some((recipe, release)))
    }

    // ---- public cost data ----

    /// Replaces the cost indices and adjusted prices with the given lists.
    pub async fn replace_cost_data(
        &self,
        indices: &[EsiCostIndex],
        prices: &[EsiPrice],
        indices_observed_at: Option<UnixMillis>,
        prices_observed_at: Option<UnixMillis>,
        now: UnixMillis,
    ) -> Result<(), IndustryError> {
        let systems: Vec<i64> = indices.iter().map(|i| i64::from(i.system_id)).collect();
        let ppb = indices
            .iter()
            .map(|i| int(i.manufacturing_ppb))
            .collect::<Result<Vec<_>, _>>()?;
        let types: Vec<i64> = prices.iter().map(|p| i64::from(p.type_id.get())).collect();
        let hundredths = prices
            .iter()
            .map(|p| p.adjusted_hundredths.map(int).transpose())
            .collect::<Result<Vec<Option<i64>>, _>>()?;
        let outcome: Result<(), StorageError> = retry_transaction(self.db(), 4, || async {
            let mut tx = self.db().begin().await?;
            sqlx::query("DELETE FROM industry_cost_indices")
                .execute(&mut *tx)
                .await?;
            sqlx::query("DELETE FROM industry_adjusted_prices")
                .execute(&mut *tx)
                .await?;
            sqlx::query(
                "INSERT INTO industry_cost_indices (system_id, manufacturing_ppb)
                 SELECT * FROM UNNEST($1::BIGINT[], $2::BIGINT[])",
            )
            .bind(&systems)
            .bind(&ppb)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "INSERT INTO industry_adjusted_prices (type_id, adjusted_hundredths)
                 SELECT * FROM UNNEST($1::BIGINT[], $2::BIGINT[])",
            )
            .bind(&types)
            .bind(&hundredths)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "INSERT INTO industry_cost_state (id, indices_observed_at, prices_observed_at, loaded_at)
                 VALUES (1, $1, $2, $3)
                 ON CONFLICT (id) DO UPDATE SET indices_observed_at = EXCLUDED.indices_observed_at,
                    prices_observed_at = EXCLUDED.prices_observed_at, loaded_at = EXCLUDED.loaded_at",
            )
            .bind(indices_observed_at.map(UnixMillis::as_i64))
            .bind(prices_observed_at.map(UnixMillis::as_i64))
            .bind(now.as_i64())
            .execute(&mut *tx)
            .await?;
            tx.commit().await.map_err(StorageError::from)?;
            Ok(())
        })
        .await;
        outcome.map_err(storage)
    }

    pub async fn cost_state(&self) -> Result<Option<CostState>, IndustryError> {
        let row = sqlx::query(
            "SELECT indices_observed_at, prices_observed_at, loaded_at FROM industry_cost_state
             WHERE id = 1",
        )
        .fetch_optional(self.db().pool())
        .await
        .map_err(storage)?;
        row.map(|r| {
            Ok(CostState {
                indices_observed_at: opt_millis(r.try_get("indices_observed_at").map_err(storage)?),
                prices_observed_at: opt_millis(r.try_get("prices_observed_at").map_err(storage)?),
                loaded_at: UnixMillis(r.try_get("loaded_at").map_err(storage)?),
            })
        })
        .transpose()
    }

    /// The manufacturing cost index of `system` in parts per billion; `None` when unknown.
    pub async fn cost_index(&self, system: u32) -> Result<Option<u64>, IndustryError> {
        let value: Option<i64> = sqlx::query_scalar(
            "SELECT manufacturing_ppb FROM industry_cost_indices WHERE system_id = $1",
        )
        .bind(i64::from(system))
        .fetch_optional(self.db().pool())
        .await
        .map_err(storage)?;
        value.map(uint).transpose()
    }

    /// Adjusted prices of `types`: absent when ESI never listed the type, `None` when it listed
    /// it without a price.
    pub async fn adjusted_prices(
        &self,
        types: &[TypeId],
    ) -> Result<HashMap<TypeId, Option<u64>>, IndustryError> {
        let ids: Vec<i64> = types.iter().map(|t| i64::from(t.get())).collect();
        let rows = sqlx::query(
            "SELECT type_id, adjusted_hundredths FROM industry_adjusted_prices
             WHERE type_id = ANY($1::BIGINT[])",
        )
        .bind(&ids)
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        rows.iter()
            .map(|r| {
                let id: i64 = r.try_get("type_id").map_err(storage)?;
                let price: Option<i64> = r.try_get("adjusted_hundredths").map_err(storage)?;
                Ok((
                    TypeId::new(u32::try_from(id).map_err(storage)?),
                    price.map(uint).transpose()?,
                ))
            })
            .collect()
    }
}

/// Records when a list was observed and how many rows it holds, inside the replacing transaction.
async fn record_state(
    tx: &mut sqlx::PgConnection,
    w: &WorkspaceId,
    character: i64,
    source: ObsSource,
    observed_at: Option<UnixMillis>,
    now: UnixMillis,
    rows: usize,
) -> Result<(), StorageError> {
    sqlx::query(
        "INSERT INTO industry_observation_state
            (workspace_id, character_id, source, observed_at, synced_at, row_count)
         VALUES ($1, $2, $3, $4, $5, $6)
         ON CONFLICT (workspace_id, character_id, source) DO UPDATE SET
            observed_at = EXCLUDED.observed_at, synced_at = EXCLUDED.synced_at,
            row_count = EXCLUDED.row_count",
    )
    .bind(w.as_str())
    .bind(character)
    .bind(source.text())
    .bind(observed_at.map(UnixMillis::as_i64))
    .bind(now.as_i64())
    .bind(big(rows as u64)?)
    .execute(tx)
    .await?;
    Ok(())
}

fn finish(outcome: Result<bool, StorageError>) -> Result<(), IndustryError> {
    match outcome {
        Ok(true) => Ok(()),
        Ok(false) => Err(IndustryError::NotFound),
        Err(e) => Err(storage(e)),
    }
}

/// One list of a character's observations, checked and then written inside a shared transaction.
trait ObservedList: Sync {
    fn check(&self) -> Result<(), IndustryError>;
    fn write<'a>(
        &'a self,
        tx: &'a mut sqlx::PgConnection,
        w: &'a WorkspaceId,
        c: i64,
        now: UnixMillis,
    ) -> BoxFuture<'a, Result<(), StorageError>>;
}

struct BlueprintList<'a> {
    observed_at: Option<UnixMillis>,
    rows: &'a [EsiBlueprint],
}

impl ObservedList for BlueprintList<'_> {
    fn check(&self) -> Result<(), IndustryError> {
        let rows = self.rows;
        if rows.len() > MAX_BLUEPRINTS {
            return Err(IndustryError::Invalid("too many blueprints to store"));
        }
        if rows.iter().any(|b| b.me > 10 || b.te > 20) {
            return Err(IndustryError::Invalid("a blueprint level is out of range"));
        }
        Ok(())
    }

    fn write<'a>(
        &'a self,
        tx: &'a mut sqlx::PgConnection,
        w: &'a WorkspaceId,
        c: i64,
        now: UnixMillis,
    ) -> BoxFuture<'a, Result<(), StorageError>> {
        Box::pin(async move {
            let rows = self.rows;
            let item: Vec<i64> = rows
                .iter()
                .map(|b| big(b.item_id))
                .collect::<Result<_, _>>()?;
            let kind: Vec<i64> = rows.iter().map(|b| i64::from(b.type_id.get())).collect();
            let location: Vec<i64> = rows
                .iter()
                .map(|b| big(b.location_id))
                .collect::<Result<_, _>>()?;
            let flag: Vec<&str> = rows.iter().map(|b| b.location_flag.as_str()).collect();
            let quantity: Vec<i64> = rows.iter().map(|b| b.quantity).collect();
            let runs: Vec<i64> = rows.iter().map(|b| b.runs).collect();
            let me: Vec<i16> = rows.iter().map(|b| i16::from(b.me)).collect();
            let te: Vec<i16> = rows.iter().map(|b| i16::from(b.te)).collect();
            sqlx::query(
                "DELETE FROM industry_character_blueprints
                 WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "INSERT INTO industry_character_blueprints (workspace_id, character_id,
                    item_id, type_id, location_id, location_flag, quantity, runs,
                    me_level, te_level)
                 SELECT $1, $2, * FROM UNNEST($3::BIGINT[], $4::BIGINT[], $5::BIGINT[],
                    $6::TEXT[], $7::BIGINT[], $8::BIGINT[], $9::SMALLINT[], $10::SMALLINT[])",
            )
            .bind(w.as_str())
            .bind(c)
            .bind(&item)
            .bind(&kind)
            .bind(&location)
            .bind(&flag)
            .bind(&quantity)
            .bind(&runs)
            .bind(&me)
            .bind(&te)
            .execute(&mut *tx)
            .await?;
            record_state(
                tx,
                w,
                c,
                ObsSource::Blueprints,
                self.observed_at,
                now,
                rows.len(),
            )
            .await?;
            Ok(())
        })
    }
}

struct JobList<'a> {
    observed_at: Option<UnixMillis>,
    rows: &'a [EsiJob],
}

impl ObservedList for JobList<'_> {
    fn check(&self) -> Result<(), IndustryError> {
        let rows = self.rows;
        if rows.len() > MAX_JOBS {
            return Err(IndustryError::Invalid("too many jobs to store"));
        }
        if rows.iter().any(|j| j.runs > MAX_JOB_RUNS * 100) {
            return Err(IndustryError::Invalid("a job run count is out of range"));
        }
        Ok(())
    }

    fn write<'a>(
        &'a self,
        tx: &'a mut sqlx::PgConnection,
        w: &'a WorkspaceId,
        c: i64,
        now: UnixMillis,
    ) -> BoxFuture<'a, Result<(), StorageError>> {
        Box::pin(async move {
            let rows = self.rows;
            let job: Vec<i64> = rows
                .iter()
                .map(|j| big(j.job_id))
                .collect::<Result<_, _>>()?;
            let activity: Vec<i64> = rows.iter().map(|j| i64::from(j.activity_id)).collect();
            let item: Vec<i64> = rows
                .iter()
                .map(|j| big(j.blueprint_id))
                .collect::<Result<_, _>>()?;
            let bp_type: Vec<i64> = rows
                .iter()
                .map(|j| i64::from(j.blueprint_type_id.get()))
                .collect();
            let product: Vec<Option<i64>> = rows
                .iter()
                .map(|j| j.product_type_id.map(|t| i64::from(t.get())))
                .collect();
            let runs: Vec<i64> = rows.iter().map(|j| big(j.runs)).collect::<Result<_, _>>()?;
            let facility: Vec<i64> = rows
                .iter()
                .map(|j| big(j.facility_id))
                .collect::<Result<_, _>>()?;
            let status: Vec<&str> = rows.iter().map(|j| j.status.as_str()).collect();
            let starts: Vec<i64> = rows.iter().map(|j| j.start_date.as_i64()).collect();
            let ends: Vec<i64> = rows.iter().map(|j| j.end_date.as_i64()).collect();
            sqlx::query(
                "DELETE FROM industry_character_jobs WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "INSERT INTO industry_character_jobs (workspace_id, character_id, job_id,
                    activity_id, blueprint_item_id, blueprint_type_id, product_type_id, runs,
                    facility_id, status, starts_at, ends_at)
                 SELECT $1, $2, * FROM UNNEST($3::BIGINT[], $4::BIGINT[], $5::BIGINT[],
                    $6::BIGINT[], $7::BIGINT[], $8::BIGINT[], $9::BIGINT[], $10::TEXT[],
                    $11::BIGINT[], $12::BIGINT[])",
            )
            .bind(w.as_str())
            .bind(c)
            .bind(&job)
            .bind(&activity)
            .bind(&item)
            .bind(&bp_type)
            .bind(&product)
            .bind(&runs)
            .bind(&facility)
            .bind(&status)
            .bind(&starts)
            .bind(&ends)
            .execute(&mut *tx)
            .await?;
            record_state(tx, w, c, ObsSource::Jobs, self.observed_at, now, rows.len()).await?;
            Ok(())
        })
    }
}

struct SkillList<'a> {
    observed_at: Option<UnixMillis>,
    rows: &'a [(u32, u8)],
}

impl ObservedList for SkillList<'_> {
    fn check(&self) -> Result<(), IndustryError> {
        let rows = self.rows;
        if rows.len() > MAX_SKILLS {
            return Err(IndustryError::Invalid("too many skills to store"));
        }
        if rows.iter().any(|(_, level)| *level > 5) {
            return Err(IndustryError::Invalid("a skill level is out of range"));
        }
        Ok(())
    }

    fn write<'a>(
        &'a self,
        tx: &'a mut sqlx::PgConnection,
        w: &'a WorkspaceId,
        c: i64,
        now: UnixMillis,
    ) -> BoxFuture<'a, Result<(), StorageError>> {
        Box::pin(async move {
            let rows = self.rows;
            let ids: Vec<i64> = rows.iter().map(|(id, _)| i64::from(*id)).collect();
            let levels: Vec<i16> = rows.iter().map(|(_, l)| i16::from(*l)).collect();
            sqlx::query(
                "DELETE FROM industry_character_skills WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "INSERT INTO industry_character_skills (workspace_id, character_id, skill_id, level)
                 SELECT $1, $2, * FROM UNNEST($3::BIGINT[], $4::SMALLINT[])",
            )
            .bind(w.as_str())
            .bind(c)
            .bind(&ids)
            .bind(&levels)
            .execute(&mut *tx)
            .await?;
            record_state(
                tx,
                w,
                c,
                ObsSource::Skills,
                self.observed_at,
                now,
                rows.len(),
            )
            .await?;
            Ok(())
        })
    }
}

struct StandingList<'a> {
    observed_at: Option<UnixMillis>,
    rows: &'a [EsiStanding],
}

impl ObservedList for StandingList<'_> {
    fn check(&self) -> Result<(), IndustryError> {
        let rows = self.rows;
        if rows.len() > MAX_STANDINGS {
            return Err(IndustryError::Invalid("too many standings to store"));
        }
        if rows
            .iter()
            .any(|s| s.standing_milli.unsigned_abs() > 10_000)
        {
            return Err(IndustryError::Invalid("a standing is out of range"));
        }
        Ok(())
    }

    fn write<'a>(
        &'a self,
        tx: &'a mut sqlx::PgConnection,
        w: &'a WorkspaceId,
        c: i64,
        now: UnixMillis,
    ) -> BoxFuture<'a, Result<(), StorageError>> {
        Box::pin(async move {
            let rows = self.rows;
            let from: Vec<i64> = rows
                .iter()
                .map(|s| big(s.from_id))
                .collect::<Result<_, _>>()?;
            let kind: Vec<&str> = rows.iter().map(|s| s.from_type.as_str()).collect();
            let milli: Vec<i64> = rows.iter().map(|s| i64::from(s.standing_milli)).collect();
            sqlx::query(
                "DELETE FROM industry_character_standings WHERE workspace_id = $1 AND character_id = $2",
            )
            .bind(w.as_str())
            .bind(c)
            .execute(&mut *tx)
            .await?;
            sqlx::query(
                "INSERT INTO industry_character_standings (workspace_id, character_id, from_id,
                    from_type, standing_milli)
                 SELECT $1, $2, * FROM UNNEST($3::BIGINT[], $4::TEXT[], $5::BIGINT[])",
            )
            .bind(w.as_str())
            .bind(c)
            .bind(&from)
            .bind(&kind)
            .bind(&milli)
            .execute(&mut *tx)
            .await?;
            record_state(
                tx,
                w,
                c,
                ObsSource::Standings,
                self.observed_at,
                now,
                rows.len(),
            )
            .await?;
            Ok(())
        })
    }
}

impl IndustryStore {
    pub async fn replace_blueprints(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        observed_at: Option<UnixMillis>,
        now: UnixMillis,
        rows: &[EsiBlueprint],
    ) -> Result<(), IndustryError> {
        let list = BlueprintList { observed_at, rows };
        self.replace_lists(w, character, now, &[&list]).await
    }

    pub async fn replace_jobs(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        observed_at: Option<UnixMillis>,
        now: UnixMillis,
        rows: &[EsiJob],
    ) -> Result<(), IndustryError> {
        let list = JobList { observed_at, rows };
        self.replace_lists(w, character, now, &[&list]).await
    }

    pub async fn replace_skills(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        observed_at: Option<UnixMillis>,
        now: UnixMillis,
        rows: &[(u32, u8)],
    ) -> Result<(), IndustryError> {
        let list = SkillList { observed_at, rows };
        self.replace_lists(w, character, now, &[&list]).await
    }

    pub async fn replace_standings(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        observed_at: Option<UnixMillis>,
        now: UnixMillis,
        rows: &[EsiStanding],
    ) -> Result<(), IndustryError> {
        let list = StandingList { observed_at, rows };
        self.replace_lists(w, character, now, &[&list]).await
    }

    /// Replaces a character's blueprints and jobs in one transaction: a failed write keeps both
    /// previous lists.
    pub async fn replace_industry(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        now: UnixMillis,
        blueprints: (Option<UnixMillis>, &[EsiBlueprint]),
        jobs: (Option<UnixMillis>, &[EsiJob]),
    ) -> Result<(), IndustryError> {
        let bp = BlueprintList {
            observed_at: blueprints.0,
            rows: blueprints.1,
        };
        let jb = JobList {
            observed_at: jobs.0,
            rows: jobs.1,
        };
        self.replace_lists(w, character, now, &[&bp, &jb]).await
    }

    /// Replaces a character's skills and standings in one transaction.
    pub async fn replace_skills_and_standings(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        now: UnixMillis,
        skills: (Option<UnixMillis>, &[(u32, u8)]),
        standings: (Option<UnixMillis>, &[EsiStanding]),
    ) -> Result<(), IndustryError> {
        let sk = SkillList {
            observed_at: skills.0,
            rows: skills.1,
        };
        let st = StandingList {
            observed_at: standings.0,
            rows: standings.1,
        };
        self.replace_lists(w, character, now, &[&sk, &st]).await
    }

    async fn replace_lists(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        now: UnixMillis,
        lists: &[&dyn ObservedList],
    ) -> Result<(), IndustryError> {
        for list in lists {
            list.check()?;
        }
        let c = db_character(character)?;
        finish(
            retry_transaction(self.db(), 4, || async {
                let mut tx = self.db().begin().await?;
                if !lock_workspace(&mut tx, w).await? {
                    return Ok(false);
                }
                for list in lists {
                    list.write(&mut tx, w, c, now).await?;
                }
                tx.commit().await.map_err(StorageError::from)?;
                Ok(true)
            })
            .await,
        )
    }

    pub async fn observation_state(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        source: ObsSource,
    ) -> Result<Option<ObsState>, IndustryError> {
        let row = sqlx::query(
            "SELECT observed_at, synced_at, row_count FROM industry_observation_state
             WHERE workspace_id = $1 AND character_id = $2 AND source = $3",
        )
        .bind(w.as_str())
        .bind(db_character(character)?)
        .bind(source.text())
        .fetch_optional(self.db().pool())
        .await
        .map_err(storage)?;
        row.map(|r| {
            Ok(ObsState {
                observed_at: opt_millis(r.try_get("observed_at").map_err(storage)?),
                synced_at: UnixMillis(r.try_get("synced_at").map_err(storage)?),
                rows: uint(r.try_get("row_count").map_err(storage)?)?,
            })
        })
        .transpose()
    }

    pub async fn blueprints_of(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Vec<EsiBlueprint>, IndustryError> {
        let rows = sqlx::query(
            "SELECT item_id, type_id, location_id, location_flag, quantity, runs, me_level, te_level
             FROM industry_character_blueprints WHERE workspace_id = $1 AND character_id = $2
             ORDER BY item_id",
        )
        .bind(w.as_str())
        .bind(db_character(character)?)
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        rows.iter()
            .map(|r| {
                Ok(EsiBlueprint {
                    item_id: uint(r.try_get("item_id").map_err(storage)?)?,
                    type_id: TypeId::new(
                        u32::try_from(r.try_get::<i64, _>("type_id").map_err(storage)?)
                            .map_err(storage)?,
                    ),
                    location_id: uint(r.try_get("location_id").map_err(storage)?)?,
                    location_flag: r.try_get("location_flag").map_err(storage)?,
                    quantity: r.try_get("quantity").map_err(storage)?,
                    runs: r.try_get("runs").map_err(storage)?,
                    me: u8::try_from(r.try_get::<i16, _>("me_level").map_err(storage)?)
                        .map_err(storage)?,
                    te: u8::try_from(r.try_get::<i16, _>("te_level").map_err(storage)?)
                        .map_err(storage)?,
                })
            })
            .collect()
    }

    pub async fn jobs_of(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Vec<EsiJob>, IndustryError> {
        let rows = sqlx::query(
            "SELECT job_id, activity_id, blueprint_item_id, blueprint_type_id, product_type_id,
                runs, facility_id, status, starts_at, ends_at
             FROM industry_character_jobs WHERE workspace_id = $1 AND character_id = $2
             ORDER BY job_id",
        )
        .bind(w.as_str())
        .bind(db_character(character)?)
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        let type_id = |v: i64| u32::try_from(v).map(TypeId::new).map_err(storage);
        rows.iter()
            .map(|r| {
                let product: Option<i64> = r.try_get("product_type_id").map_err(storage)?;
                Ok(EsiJob {
                    job_id: uint(r.try_get("job_id").map_err(storage)?)?,
                    activity_id: u32::try_from(
                        r.try_get::<i64, _>("activity_id").map_err(storage)?,
                    )
                    .map_err(storage)?,
                    blueprint_id: uint(r.try_get("blueprint_item_id").map_err(storage)?)?,
                    blueprint_type_id: type_id(r.try_get("blueprint_type_id").map_err(storage)?)?,
                    product_type_id: product.map(type_id).transpose()?,
                    runs: uint(r.try_get("runs").map_err(storage)?)?,
                    facility_id: uint(r.try_get("facility_id").map_err(storage)?)?,
                    status: r.try_get("status").map_err(storage)?,
                    start_date: UnixMillis(r.try_get("starts_at").map_err(storage)?),
                    end_date: UnixMillis(r.try_get("ends_at").map_err(storage)?),
                })
            })
            .collect()
    }

    /// The character's skill levels, or `None` when skills were never synced for it. A skill
    /// the character lacks is absent, which is not the same as not synced.
    pub async fn skills_of(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Option<Vec<(u32, u8)>>, IndustryError> {
        if self
            .observation_state(w, character, ObsSource::Skills)
            .await?
            .is_none()
        {
            return Ok(None);
        }
        let rows = sqlx::query(
            "SELECT skill_id, level FROM industry_character_skills
             WHERE workspace_id = $1 AND character_id = $2 ORDER BY skill_id",
        )
        .bind(w.as_str())
        .bind(db_character(character)?)
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        rows.iter()
            .map(|r| {
                Ok((
                    u32::try_from(r.try_get::<i64, _>("skill_id").map_err(storage)?)
                        .map_err(storage)?,
                    u8::try_from(r.try_get::<i16, _>("level").map_err(storage)?)
                        .map_err(storage)?,
                ))
            })
            .collect::<Result<Vec<_>, IndustryError>>()
            .map(Some)
    }

    pub async fn standings_of(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<Vec<EsiStanding>, IndustryError> {
        let rows = sqlx::query(
            "SELECT from_id, from_type, standing_milli FROM industry_character_standings
             WHERE workspace_id = $1 AND character_id = $2 ORDER BY from_id",
        )
        .bind(w.as_str())
        .bind(db_character(character)?)
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        rows.iter()
            .map(|r| {
                Ok(EsiStanding {
                    from_id: uint(r.try_get("from_id").map_err(storage)?)?,
                    from_type: r.try_get("from_type").map_err(storage)?,
                    standing_milli: i32::try_from(
                        r.try_get::<i64, _>("standing_milli").map_err(storage)?,
                    )
                    .map_err(storage)?,
                })
            })
            .collect()
    }

    /// Removes what was observed for one character, for the given lists only. Profiles and
    /// blueprints already adopted into plans stay.
    pub async fn purge_character_sources(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        sources: &[ObsSource],
    ) -> Result<u64, IndustryError> {
        let c = db_character(character)?;
        let outcome: Result<u64, StorageError> = retry_transaction(self.db(), 4, || async {
            let mut tx = self.db().begin().await?;
            let mut removed = 0;
            for source in sources {
                removed += match source {
                    ObsSource::Blueprints => {
                        sqlx::query(
                            "DELETE FROM industry_character_blueprints WHERE workspace_id = $1 AND character_id = $2",
                        )
                        .bind(w.as_str())
                        .bind(c)
                        .execute(&mut *tx)
                        .await?
                        .rows_affected()
                    }
                    ObsSource::Jobs => {
                        sqlx::query(
                            "DELETE FROM industry_character_jobs WHERE workspace_id = $1 AND character_id = $2",
                        )
                        .bind(w.as_str())
                        .bind(c)
                        .execute(&mut *tx)
                        .await?
                        .rows_affected()
                    }
                    ObsSource::Skills => {
                        sqlx::query(
                            "DELETE FROM industry_character_skills WHERE workspace_id = $1 AND character_id = $2",
                        )
                        .bind(w.as_str())
                        .bind(c)
                        .execute(&mut *tx)
                        .await?
                        .rows_affected()
                    }
                    ObsSource::Standings => {
                        sqlx::query(
                            "DELETE FROM industry_character_standings WHERE workspace_id = $1 AND character_id = $2",
                        )
                        .bind(w.as_str())
                        .bind(c)
                        .execute(&mut *tx)
                        .await?
                        .rows_affected()
                    }
                };
                sqlx::query(
                    "DELETE FROM industry_observation_state
                     WHERE workspace_id = $1 AND character_id = $2 AND source = $3",
                )
                .bind(w.as_str())
                .bind(c)
                .bind(source.text())
                .execute(&mut *tx)
                .await?;
            }
            tx.commit().await.map_err(StorageError::from)?;
            Ok(removed)
        })
        .await;
        outcome.map_err(storage)
    }

    /// Removes everything observed for one character.
    pub async fn purge_character_observations(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<u64, IndustryError> {
        self.purge_character_sources(
            w,
            character,
            &[
                ObsSource::Blueprints,
                ObsSource::Jobs,
                ObsSource::Skills,
                ObsSource::Standings,
            ],
        )
        .await
    }

    // ---- facility profiles ----

    pub async fn save_profile(
        &self,
        w: &WorkspaceId,
        p: &FacilityProfile,
    ) -> Result<(), IndustryError> {
        let name = p.name.trim();
        if name.is_empty() || name.chars().count() > 80 {
            return Err(IndustryError::Invalid(
                "a profile name is 1 to 80 characters",
            ));
        }
        if p.job_cost_bonus_bp > 10_000 || p.facility_tax_bp > 100_000 || p.surcharge_bp > 100_000 {
            return Err(IndustryError::Invalid("a percentage is out of range"));
        }
        for list in [&p.material_modifiers_bp, &p.time_modifiers_bp] {
            if list.len() > MAX_MODIFIERS || list.iter().any(|m| *m > 10_000) {
                return Err(IndustryError::Invalid(
                    "a facility reduction is out of range",
                ));
            }
        }
        let materials = modifiers_text(&p.material_modifiers_bp);
        let times = modifiers_text(&p.time_modifiers_bp);
        let outcome: Result<Result<(), IndustryError>, StorageError> =
            retry_transaction(self.db(), 4, || async {
                let mut tx = self.db().begin().await?;
                if !lock_workspace(&mut tx, w).await? {
                    return Ok(Err(IndustryError::NotFound));
                }
                let exists: Option<i64> = sqlx::query_scalar(
                    "SELECT 1::BIGINT FROM industry_facility_profiles
                     WHERE workspace_id = $1 AND name = $2",
                )
                .bind(w.as_str())
                .bind(name)
                .fetch_optional(&mut *tx)
                .await?;
                if exists.is_none() {
                    let count: i64 = sqlx::query_scalar(
                        "SELECT COUNT(*) FROM industry_facility_profiles WHERE workspace_id = $1",
                    )
                    .bind(w.as_str())
                    .fetch_one(&mut *tx)
                    .await?;
                    if count >= MAX_PROFILES {
                        return Ok(Err(IndustryError::Invalid("too many facility profiles")));
                    }
                }
                sqlx::query(
                    "INSERT INTO industry_facility_profiles (workspace_id, name, system_id,
                        facility_tax_bp, job_cost_bonus_bp, surcharge_bp, material_modifiers_bp,
                        time_modifiers_bp, is_npc_station)
                     VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
                     ON CONFLICT (workspace_id, name) DO UPDATE SET system_id = EXCLUDED.system_id,
                        facility_tax_bp = EXCLUDED.facility_tax_bp,
                        job_cost_bonus_bp = EXCLUDED.job_cost_bonus_bp,
                        surcharge_bp = EXCLUDED.surcharge_bp,
                        material_modifiers_bp = EXCLUDED.material_modifiers_bp,
                        time_modifiers_bp = EXCLUDED.time_modifiers_bp,
                        is_npc_station = EXCLUDED.is_npc_station",
                )
                .bind(w.as_str())
                .bind(name)
                .bind(i64::from(p.system_id))
                .bind(i64::from(p.facility_tax_bp))
                .bind(i64::from(p.job_cost_bonus_bp))
                .bind(i64::from(p.surcharge_bp))
                .bind(&materials)
                .bind(&times)
                .bind(p.is_npc_station)
                .execute(&mut *tx)
                .await?;
                tx.commit().await.map_err(StorageError::from)?;
                Ok(Ok(()))
            })
            .await;
        outcome.map_err(storage)?
    }

    pub async fn profiles(&self, w: &WorkspaceId) -> Result<Vec<FacilityProfile>, IndustryError> {
        let rows = sqlx::query(
            "SELECT name, system_id, facility_tax_bp, job_cost_bonus_bp, surcharge_bp,
                material_modifiers_bp, time_modifiers_bp, is_npc_station
             FROM industry_facility_profiles WHERE workspace_id = $1 ORDER BY name",
        )
        .bind(w.as_str())
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        rows.iter().map(profile_of).collect()
    }

    pub async fn profile(
        &self,
        w: &WorkspaceId,
        name: &str,
    ) -> Result<Option<FacilityProfile>, IndustryError> {
        let row = sqlx::query(
            "SELECT name, system_id, facility_tax_bp, job_cost_bonus_bp, surcharge_bp,
                material_modifiers_bp, time_modifiers_bp, is_npc_station
             FROM industry_facility_profiles WHERE workspace_id = $1 AND name = $2",
        )
        .bind(w.as_str())
        .bind(name)
        .fetch_optional(self.db().pool())
        .await
        .map_err(storage)?;
        row.as_ref().map(profile_of).transpose()
    }
}

fn profile_of(r: &sqlx::postgres::PgRow) -> Result<FacilityProfile, IndustryError> {
    let small = |column: &str| -> Result<u32, IndustryError> {
        u32::try_from(r.try_get::<i64, _>(column).map_err(storage)?).map_err(storage)
    };
    let materials: String = r.try_get("material_modifiers_bp").map_err(storage)?;
    let times: String = r.try_get("time_modifiers_bp").map_err(storage)?;
    Ok(FacilityProfile {
        name: r.try_get("name").map_err(storage)?,
        system_id: small("system_id")?,
        facility_tax_bp: small("facility_tax_bp")?,
        job_cost_bonus_bp: small("job_cost_bonus_bp")?,
        surcharge_bp: small("surcharge_bp")?,
        material_modifiers_bp: modifiers_parse(&materials)?,
        time_modifiers_bp: modifiers_parse(&times)?,
        is_npc_station: r.try_get("is_npc_station").map_err(storage)?,
    })
}

/// What an adoption writes: the plan-facing blueprint made from one observation and one recipe.
pub(crate) struct Adoption<'a> {
    pub character: EveCharacterId,
    pub item_id: u64,
    pub blueprint_type_id: TypeId,
    pub product_type_id: TypeId,
    pub product_per_run: u64,
    pub kind: BlueprintKind,
    pub runs_remaining: Option<u64>,
    pub me_level: u8,
    pub te_level: u8,
    pub recipe_version: &'a str,
    pub materials: &'a [(TypeId, u64)],
}

/// A reserved or installed plan whose blueprint was adopted from an observation.
#[derive(Debug, Clone)]
pub(crate) struct LiveAdoptedPlan {
    pub plan_id: String,
    pub runs: u64,
    pub character: EveCharacterId,
    pub item_id: u64,
}

impl IndustryStore {
    /// Creates the blueprint for an observation, or refreshes it when no live plan holds it.
    /// Returns its id either way.
    pub(crate) async fn adopt_blueprint_row(
        &self,
        w: &WorkspaceId,
        new_id: &str,
        a: &Adoption<'_>,
        now: UnixMillis,
    ) -> Result<String, IndustryError> {
        let character = db_character(a.character)?;
        let item = int(a.item_id)?;
        let runs = a.runs_remaining.map(int).transpose()?;
        let kind = if a.kind == BlueprintKind::Copy {
            "copy"
        } else {
            "original"
        };
        let materials: Vec<(i64, i64)> = a
            .materials
            .iter()
            .map(|(t, q)| Ok((i64::from(t.get()), int(*q)?)))
            .collect::<Result<_, IndustryError>>()?;
        let per_run = int(a.product_per_run)?;
        let outcome: Result<Result<String, IndustryError>, StorageError> =
            retry_transaction(self.db(), 4, || async {
                let mut tx = self.db().begin().await?;
                if !lock_workspace(&mut tx, w).await? {
                    return Ok(Err(IndustryError::NotFound));
                }
                let existing: Option<String> = sqlx::query_scalar(
                    "SELECT blueprint_id FROM industry_blueprints
                     WHERE workspace_id = $1 AND source_character_id = $2 AND source_item_id = $3
                     FOR UPDATE",
                )
                .bind(w.as_str())
                .bind(character)
                .bind(item)
                .fetch_optional(&mut *tx)
                .await?;
                let id = match existing {
                    Some(id) => {
                        let live: Option<i64> = sqlx::query_scalar(
                            "SELECT 1::BIGINT FROM industry_plans
                             WHERE blueprint_id = $1 AND state IN ('pending', 'reserved', 'installed')
                             LIMIT 1",
                        )
                        .bind(&id)
                        .fetch_optional(&mut *tx)
                        .await?;
                        if live.is_some() {
                            return Ok(Ok(id));
                        }
                        sqlx::query(
                            "UPDATE industry_blueprints SET blueprint_type_id = $2,
                                product_type_id = $3, product_per_run = $4, kind = $5,
                                runs_remaining = $6, me_level = $7, te_level = $8,
                                owner_character_id = $9, recipe_version = $10, updated_at = $11
                             WHERE blueprint_id = $1",
                        )
                        .bind(&id)
                        .bind(i64::from(a.blueprint_type_id.get()))
                        .bind(i64::from(a.product_type_id.get()))
                        .bind(per_run)
                        .bind(kind)
                        .bind(runs)
                        .bind(i64::from(a.me_level))
                        .bind(i64::from(a.te_level))
                        .bind(character)
                        .bind(a.recipe_version)
                        .bind(now.as_i64())
                        .execute(&mut *tx)
                        .await?;
                        sqlx::query("DELETE FROM industry_recipe_materials WHERE blueprint_id = $1")
                            .bind(&id)
                            .execute(&mut *tx)
                            .await?;
                        id
                    }
                    None => {
                        sqlx::query(
                            "INSERT INTO industry_blueprints (blueprint_id, workspace_id,
                                blueprint_type_id, product_type_id, product_per_run, kind,
                                runs_remaining, me_level, te_level, owner_character_id,
                                recipe_version, created_at, updated_at, source_character_id,
                                source_item_id)
                             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $12, $10, $13)",
                        )
                        .bind(new_id)
                        .bind(w.as_str())
                        .bind(i64::from(a.blueprint_type_id.get()))
                        .bind(i64::from(a.product_type_id.get()))
                        .bind(per_run)
                        .bind(kind)
                        .bind(runs)
                        .bind(i64::from(a.me_level))
                        .bind(i64::from(a.te_level))
                        .bind(character)
                        .bind(a.recipe_version)
                        .bind(now.as_i64())
                        .bind(item)
                        .execute(&mut *tx)
                        .await?;
                        new_id.to_owned()
                    }
                };
                for (type_id, quantity) in &materials {
                    sqlx::query(
                        "INSERT INTO industry_recipe_materials (blueprint_id, workspace_id, type_id,
                            base_quantity) VALUES ($1, $2, $3, $4)",
                    )
                    .bind(&id)
                    .bind(w.as_str())
                    .bind(type_id)
                    .bind(quantity)
                    .execute(&mut *tx)
                    .await?;
                }
                tx.commit().await.map_err(StorageError::from)?;
                Ok(Ok(id))
            })
            .await;
        outcome.map_err(storage)?
    }

    /// Item ids of `character`'s observed blueprints that already have a plan-facing blueprint.
    pub(crate) async fn adopted_items(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<std::collections::HashSet<u64>, IndustryError> {
        let rows: Vec<i64> = sqlx::query_scalar(
            "SELECT source_item_id FROM industry_blueprints
             WHERE workspace_id = $1 AND source_character_id = $2 AND source_item_id IS NOT NULL",
        )
        .bind(w.as_str())
        .bind(db_character(character)?)
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        rows.into_iter().map(uint).collect()
    }

    pub(crate) async fn live_adopted_plans(
        &self,
        w: &WorkspaceId,
    ) -> Result<Vec<LiveAdoptedPlan>, IndustryError> {
        let rows = sqlx::query(
            "SELECT p.plan_id, p.runs, b.source_character_id, b.source_item_id
             FROM industry_plans p JOIN industry_blueprints b ON b.blueprint_id = p.blueprint_id
             WHERE p.workspace_id = $1 AND p.state IN ('reserved', 'installed')
               AND b.source_item_id IS NOT NULL
             ORDER BY p.created_at, p.plan_id",
        )
        .bind(w.as_str())
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        rows.iter()
            .map(|r| {
                Ok(LiveAdoptedPlan {
                    plan_id: r.try_get("plan_id").map_err(storage)?,
                    runs: uint(r.try_get("runs").map_err(storage)?)?,
                    character: EveCharacterId::from_db(
                        r.try_get("source_character_id").map_err(storage)?,
                    )
                    .map_err(storage)?,
                    item_id: uint(r.try_get("source_item_id").map_err(storage)?)?,
                })
            })
            .collect()
    }

    /// Which plan each of a character's jobs already installed.
    pub(crate) async fn claimed_jobs(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
    ) -> Result<HashMap<u64, String>, IndustryError> {
        let rows = sqlx::query(
            "SELECT job_id, plan_id FROM industry_job_claims
             WHERE workspace_id = $1 AND character_id = $2",
        )
        .bind(w.as_str())
        .bind(db_character(character)?)
        .fetch_all(self.db().pool())
        .await
        .map_err(storage)?;
        rows.iter()
            .map(|r| {
                Ok((
                    uint(r.try_get("job_id").map_err(storage)?)?,
                    r.try_get("plan_id").map_err(storage)?,
                ))
            })
            .collect()
    }

    /// Gives a job to a plan. False when another plan already holds it; the same plan asking
    /// again keeps it.
    pub(crate) async fn claim_job(
        &self,
        w: &WorkspaceId,
        character: EveCharacterId,
        job_id: u64,
        plan_id: &str,
    ) -> Result<bool, IndustryError> {
        let holder: Option<String> = sqlx::query_scalar(
            "WITH claim AS (
                 INSERT INTO industry_job_claims (workspace_id, character_id, job_id, plan_id)
                 VALUES ($1, $2, $3, $4)
                 ON CONFLICT DO NOTHING
                 RETURNING plan_id
             )
             SELECT plan_id FROM claim
             UNION ALL
             SELECT plan_id FROM industry_job_claims
             WHERE workspace_id = $1 AND character_id = $2 AND job_id = $3
             LIMIT 1",
        )
        .bind(w.as_str())
        .bind(db_character(character)?)
        .bind(int(job_id)?)
        .bind(plan_id)
        .fetch_optional(self.db().pool())
        .await
        .map_err(storage)?;
        Ok(holder.as_deref() == Some(plan_id))
    }

    pub(crate) async fn release_job_claim(&self, plan_id: &str) -> Result<(), IndustryError> {
        sqlx::query("DELETE FROM industry_job_claims WHERE plan_id = $1")
            .bind(plan_id)
            .execute(self.db().pool())
            .await
            .map_err(storage)?;
        Ok(())
    }
}
