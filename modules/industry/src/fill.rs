//! Fills industry plans from EVE data (L01, ADR 0038). Reads the SDE recipe snapshot, public cost
//! data and a character's observations; saves nothing but the adopted blueprint. Every figure is
//! either known or `Err` with the reasons it is unknown: a missing input never becomes zero.

use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    BlueprintKind, BlueprintView, Clock, DataFreshness, DataSource, EveCharacterId,
    FacilityProfile, FormulaStatus, IndustryConsole, IndustryError, IndustryFill, Isk, JobMatch,
    Known, ObservedBlueprint, ObservedBlueprints, PlanDraft, PlanJobMatch, PlanView,
    PrefillRequest, TypeId, UnixMillis, Unknown, WorkspaceId,
};
use platform_eve::EsiBlueprint;

use crate::fill_store::{Adoption, ObsSource};
use crate::rules::cost::{self, CostInputs};
use crate::rules::{self, time, MAX_BASE_QUANTITY};
use crate::service::{blueprint_view, IndustryService};
use crate::IndustryStore;

const INDUSTRY_SKILL: u32 = 3380;
const ADVANCED_INDUSTRY_SKILL: u32 = 3388;
const MASS_PRODUCTION_SKILL: u32 = 3387;
const ADVANCED_MASS_PRODUCTION_SKILL: u32 = 24625;
/// ESI's activity id for manufacturing.
const MANUFACTURING: u32 = 1;

/// A source is stale when its last sync is older than three times its interval.
const BLUEPRINTS_STALE: Duration = Duration::from_secs(90 * 60);
const JOBS_STALE: Duration = Duration::from_secs(90 * 60);
const SKILLS_STALE: Duration = Duration::from_secs(18 * 3600);
const COST_STALE: Duration = Duration::from_secs(3 * 3600);
const RECIPES_STALE: Duration = Duration::from_secs(3 * 24 * 3600);

/// Behaviour switches of one deployment.
#[derive(Debug, Clone)]
pub struct FillSettings {
    /// The formula version the owner has checked against the game; empty until then.
    pub formula_checked_version: String,
}

pub struct IndustryFillService {
    store: IndustryStore,
    console: Arc<IndustryService>,
    clock: Arc<dyn Clock>,
    settings: FillSettings,
}

fn freshness(
    source: DataSource,
    now: UnixMillis,
    observed_at: Option<UnixMillis>,
    synced_at: Option<UnixMillis>,
    limit: Duration,
) -> DataFreshness {
    let limit_ms = i64::try_from(limit.as_millis()).unwrap_or(i64::MAX);
    let stale = synced_at.is_none_or(|at| now.as_i64().saturating_sub(at.as_i64()) > limit_ms);
    DataFreshness {
        source,
        observed_at,
        stale,
    }
}

fn level(skills: &[(u32, u8)], skill: u32) -> u8 {
    skills
        .iter()
        .find(|(id, _)| *id == skill)
        .map_or(0, |(_, l)| *l)
}

fn to_isk(hundredths: u128) -> Result<Isk, Unknown> {
    i64::try_from(hundredths)
        .map(Isk::from_hundredths)
        .map_err(|_| Unknown::TooLarge)
}

/// What an observation says about the blueprint: a copy has runs, anything else is an original.
fn observed(b: &EsiBlueprint, adopted: bool) -> ObservedBlueprint {
    let copy = b.quantity == -2;
    ObservedBlueprint {
        item_id: b.item_id,
        blueprint_type_id: b.type_id,
        kind: if copy {
            BlueprintKind::Copy
        } else {
            BlueprintKind::Original
        },
        runs_remaining: if copy {
            u64::try_from(b.runs).ok()
        } else {
            None
        },
        me_level: b.me,
        te_level: b.te,
        location_id: b.location_id,
        adopted,
    }
}

impl IndustryFillService {
    #[must_use]
    pub fn new(
        store: IndustryStore,
        console: Arc<IndustryService>,
        clock: Arc<dyn Clock>,
        settings: FillSettings,
    ) -> Self {
        Self {
            store,
            console,
            clock,
            settings,
        }
    }

    async fn blueprint_freshness(
        &self,
        w: &WorkspaceId,
        c: EveCharacterId,
    ) -> Result<DataFreshness, IndustryError> {
        let state = self
            .store
            .observation_state(w, c, ObsSource::Blueprints)
            .await?;
        Ok(freshness(
            DataSource::Blueprints,
            self.clock.now(),
            state.as_ref().and_then(|s| s.observed_at),
            state.map(|s| s.synced_at),
            BLUEPRINTS_STALE,
        ))
    }

    async fn find_observed(
        &self,
        w: &WorkspaceId,
        c: EveCharacterId,
        item_id: u64,
    ) -> Result<EsiBlueprint, IndustryError> {
        self.store
            .blueprints_of(w, c)
            .await?
            .into_iter()
            .find(|b| b.item_id == item_id)
            .ok_or(IndustryError::NotFound)
    }

    async fn recipe(
        &self,
        blueprint_type: TypeId,
    ) -> Result<(crate::fill_store::StoredRecipe, String), IndustryError> {
        const NO_RECIPE: IndustryError =
            IndustryError::Invalid("No manufacturing recipe is loaded for this blueprint.");
        let recipe = self
            .store
            .sde_recipe(blueprint_type)
            .await?
            .ok_or(NO_RECIPE)?;
        let state = self.store.sde_state().await?.ok_or(NO_RECIPE)?;
        Ok((recipe, format!("sde:{}", state.release_id)))
    }

    async fn draft(
        &self,
        w: &WorkspaceId,
        req: &PrefillRequest,
    ) -> Result<PlanDraft, IndustryError> {
        let now = self.clock.now();
        let bp = self.find_observed(w, req.character, req.item_id).await?;
        let seen = observed(&bp, false);
        rules::validate_runs(seen.kind, seen.runs_remaining, 0, req.runs)
            .map_err(crate::store::rule_error)?;
        let (recipe, recipe_version) = self.recipe(bp.type_id).await?;
        let profile = match &req.profile {
            Some(name) => Some(
                self.store
                    .profile(w, name)
                    .await?
                    .ok_or(IndustryError::NotFound)?,
            ),
            None => None,
        };
        let material_mods = profile
            .as_ref()
            .map(|p| p.material_modifiers_bp.clone())
            .unwrap_or_default();
        let mut materials = Vec::with_capacity(recipe.materials.len());
        for (type_id, base) in &recipe.materials {
            let need = rules::material_need(*base, req.runs, seen.me_level, &material_mods)
                .map_err(crate::store::rule_error)?;
            materials.push((*type_id, need));
        }

        let types: Vec<TypeId> = recipe.materials.iter().map(|(t, _)| *t).collect();
        let prices = self.store.adjusted_prices(&types).await?;
        let lines: Vec<(u64, Option<u64>)> = recipe
            .materials
            .iter()
            .map(|(t, base)| (*base, prices.get(t).copied().flatten()))
            .collect();
        let eiv_value = cost::eiv(&lines, req.runs);
        let eiv: Known<Isk> = match &eiv_value {
            Ok(v) => to_isk(*v).map_err(|u| vec![u]),
            Err(missing) => Err(missing
                .iter()
                .map(|i| Unknown::NoAdjustedPrice(recipe.materials[*i].0))
                .collect()),
        };

        let install_cost = self
            .install_cost(&profile, eiv_value.as_ref().ok().copied(), &eiv)
            .await?;

        let skills = self.store.skills_of(w, req.character).await?;
        let jobs_state = self
            .store
            .observation_state(w, req.character, ObsSource::Jobs)
            .await?;
        let job_seconds = match (&skills, &profile) {
            (None, _) => Err(vec![Unknown::NoSkills]),
            (Some(_), None) => Err(vec![Unknown::NoFacilityProfile]),
            (Some(s), Some(p)) => time::job_seconds(
                recipe.time_seconds,
                seen.te_level,
                &p.time_modifiers_bp,
                level(s, INDUSTRY_SKILL),
                level(s, ADVANCED_INDUSTRY_SKILL),
            )
            .map_err(|_| vec![Unknown::TooLarge]),
        };
        let free_slots = match (&skills, &jobs_state) {
            (None, _) => Err(vec![Unknown::NoSkills]),
            (Some(_), None) => Err(vec![Unknown::NoJobs]),
            (Some(s), Some(_)) => {
                let total = time::slots(
                    level(s, MASS_PRODUCTION_SKILL),
                    level(s, ADVANCED_MASS_PRODUCTION_SKILL),
                );
                let running = self
                    .store
                    .jobs_of(w, req.character)
                    .await?
                    .iter()
                    .filter(|j| j.activity_id == MANUFACTURING)
                    .count();
                Ok(total.saturating_sub(u32::try_from(running).unwrap_or(u32::MAX)))
            }
        };

        let skills_state = self
            .store
            .observation_state(w, req.character, ObsSource::Skills)
            .await?;
        let cost_state = self.store.cost_state().await?;
        let sde = self.store.sde_state().await?;
        let freshness = vec![
            self.blueprint_freshness(w, req.character).await?,
            freshness(
                DataSource::Skills,
                now,
                skills_state.as_ref().and_then(|s| s.observed_at),
                skills_state.map(|s| s.synced_at),
                SKILLS_STALE,
            ),
            freshness(
                DataSource::Jobs,
                now,
                jobs_state.as_ref().and_then(|s| s.observed_at),
                jobs_state.map(|s| s.synced_at),
                JOBS_STALE,
            ),
            freshness(
                DataSource::CostIndices,
                now,
                cost_state.as_ref().and_then(|s| s.indices_observed_at),
                cost_state.as_ref().map(|s| s.loaded_at),
                COST_STALE,
            ),
            freshness(
                DataSource::AdjustedPrices,
                now,
                cost_state.as_ref().and_then(|s| s.prices_observed_at),
                cost_state.map(|s| s.loaded_at),
                COST_STALE,
            ),
            freshness(
                DataSource::Recipes,
                now,
                None,
                sde.map(|s| s.loaded_at),
                RECIPES_STALE,
            ),
        ];
        let formula = FormulaStatus::from_checked_version(&self.settings.formula_checked_version);
        Ok(PlanDraft {
            blueprint_type_id: bp.type_id,
            product_type_id: recipe.product_type_id,
            runs: req.runs,
            me_level: seen.me_level,
            te_level: seen.te_level,
            facility_modifiers_bp: material_mods,
            materials,
            eiv,
            install_cost,
            job_seconds,
            free_slots,
            recipe_version,
            freshness,
            formula,
            label: formula.label(),
        })
    }

    /// Install cost, or every reason it is unknown.
    async fn install_cost(
        &self,
        profile: &Option<FacilityProfile>,
        eiv: Option<u128>,
        eiv_known: &Known<Isk>,
    ) -> Result<Known<Isk>, IndustryError> {
        let mut unknown = Vec::new();
        let Some(profile) = profile else {
            // Without a facility nothing else can be said; the price gaps are still worth naming.
            let mut reasons = vec![Unknown::NoFacilityProfile];
            if let Err(missing) = eiv_known {
                reasons.extend(missing.clone());
            }
            return Ok(Err(reasons));
        };
        let index = self.store.cost_index(profile.system_id).await?;
        if index.is_none() {
            unknown.push(Unknown::NoCostIndex);
        }
        if let Err(missing) = eiv_known {
            unknown.extend(missing.clone());
        }
        let (Some(index), Some(eiv)) = (index, eiv) else {
            return Ok(Err(unknown));
        };
        let inputs = CostInputs {
            cost_index_ppb: index,
            job_cost_bonus_bp: profile.job_cost_bonus_bp,
            facility_tax_bp: profile.facility_tax_bp,
            surcharge_bp: profile.surcharge_bp,
        };
        Ok(cost::install_cost(eiv, &inputs)
            .map_err(|_| vec![Unknown::TooLarge])
            .and_then(|h| to_isk(u128::from(h)).map_err(|u| vec![u])))
    }

    async fn reconciled(&self, w: &WorkspaceId) -> Result<Vec<PlanJobMatch>, IndustryError> {
        let now = self.clock.now();
        let plans = self.store.live_adopted_plans(w).await?;
        let mut by_character: HashMap<
            EveCharacterId,
            (Vec<platform_eve::EsiJob>, Option<UnixMillis>),
        > = HashMap::new();
        let mut out = Vec::with_capacity(plans.len());
        for plan in plans {
            if let std::collections::hash_map::Entry::Vacant(slot) =
                by_character.entry(plan.character)
            {
                let jobs = self.store.jobs_of(w, plan.character).await?;
                let observed_at = self
                    .store
                    .observation_state(w, plan.character, ObsSource::Jobs)
                    .await?
                    .and_then(|s| s.observed_at);
                slot.insert((jobs, observed_at));
            }
            let (jobs, observed_at) = &by_character[&plan.character];
            let mut candidates = jobs.iter().filter(|j| {
                j.activity_id == MANUFACTURING
                    && j.blueprint_id == plan.item_id
                    && j.runs == plan.runs
                    && matches!(j.status.as_str(), "active" | "paused" | "ready")
            });
            let matched = match (candidates.next(), candidates.next()) {
                (Some(job), None) => {
                    if job.status == "ready" || job.end_date <= now {
                        JobMatch::ReadyToDeliver {
                            ends_at: job.end_date,
                        }
                    } else {
                        JobMatch::Running {
                            ends_at: job.end_date,
                        }
                    }
                }
                _ => JobMatch::NoJobSeen,
            };
            out.push(PlanJobMatch {
                plan_id: plan.plan_id,
                matched,
                observed_at: *observed_at,
            });
        }
        Ok(out)
    }
}

impl IndustryFill for IndustryFillService {
    fn save_profile<'a>(
        &'a self,
        w: &'a WorkspaceId,
        profile: FacilityProfile,
    ) -> BoxFuture<'a, Result<(), IndustryError>> {
        Box::pin(async move { self.store.save_profile(w, &profile).await })
    }

    fn profiles<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<FacilityProfile>, IndustryError>> {
        Box::pin(async move { self.store.profiles(w).await })
    }

    fn observed_blueprints<'a>(
        &'a self,
        w: &'a WorkspaceId,
        character: EveCharacterId,
    ) -> BoxFuture<'a, Result<ObservedBlueprints, IndustryError>> {
        Box::pin(async move {
            let adopted = self.store.adopted_items(w, character).await?;
            let blueprints = self
                .store
                .blueprints_of(w, character)
                .await?
                .iter()
                .map(|b| observed(b, adopted.contains(&b.item_id)))
                .collect();
            Ok(ObservedBlueprints {
                blueprints,
                freshness: self.blueprint_freshness(w, character).await?,
            })
        })
    }

    fn prefill<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: PrefillRequest,
    ) -> BoxFuture<'a, Result<PlanDraft, IndustryError>> {
        Box::pin(async move { self.draft(w, &request).await })
    }

    fn adopt_blueprint<'a>(
        &'a self,
        w: &'a WorkspaceId,
        character: EveCharacterId,
        item_id: u64,
    ) -> BoxFuture<'a, Result<BlueprintView, IndustryError>> {
        Box::pin(async move {
            let bp = self.find_observed(w, character, item_id).await?;
            let seen = observed(&bp, false);
            let (recipe, recipe_version) = self.recipe(bp.type_id).await?;
            if recipe.materials.iter().any(|(_, q)| *q > MAX_BASE_QUANTITY) {
                return Err(IndustryError::Invalid("A recipe quantity is out of range."));
            }
            let id = uuid::Uuid::new_v4().simple().to_string();
            let id = self
                .store
                .adopt_blueprint_row(
                    w,
                    &id,
                    &Adoption {
                        character,
                        item_id,
                        blueprint_type_id: bp.type_id,
                        product_type_id: recipe.product_type_id,
                        product_per_run: recipe.product_per_run,
                        kind: seen.kind,
                        runs_remaining: seen.runs_remaining,
                        me_level: seen.me_level,
                        te_level: seen.te_level,
                        recipe_version: &recipe_version,
                        materials: &recipe.materials,
                    },
                    self.clock.now(),
                )
                .await?;
            let row = self
                .store
                .blueprint(w, &id)
                .await?
                .ok_or(IndustryError::NotFound)?;
            Ok(blueprint_view(row))
        })
    }

    fn reconcile<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<PlanJobMatch>, IndustryError>> {
        Box::pin(async move { self.reconciled(w).await })
    }

    fn install_from_job<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async move {
            let found = self
                .reconciled(w)
                .await?
                .into_iter()
                .find(|m| m.plan_id == plan_id);
            match found.map(|m| m.matched) {
                Some(JobMatch::Running { ends_at } | JobMatch::ReadyToDeliver { ends_at }) => {
                    self.console
                        .install(w, plan_id, expected_version, ends_at)
                        .await
                }
                _ => Err(IndustryError::Invalid(
                    "No matching job was seen for this plan.",
                )),
            }
        })
    }
}
