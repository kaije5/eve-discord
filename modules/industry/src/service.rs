//! The industry service: the one place that decides what a plan may do. Stock is reached only
//! through the kernel inventory port. The database state is the decision; the inventory calls that
//! follow (consume on install, release on cancel) are idempotent and are repeated by `recover`
//! until inventory has been told.

use std::sync::Arc;
use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{
    BlueprintKind, BlueprintView, Clock, GroupKey, IndustryConsole, IndustryError,
    IndustryOverview, InventoryReservations, NewBlueprint, NewPlan, PlanInputView, PlanView,
    PreviewDiff, PreviewLine, ReservationError, ReservationId, ReserveRequest, ShortfallLine,
    TypeId, UnixMillis, WorkspaceId,
};

use crate::rules::{self, Stored, MAX_BASE_QUANTITY, MAX_INPUT_QUANTITY};
use crate::store::{rule_error, BlueprintRow, IndustryStore, Phase, PlanRow};

const MAX_TEXT: usize = 80;
const MAX_MATERIALS: usize = 50;
/// A `pending` plan older than this is an abandoned creation and is cancelled by `recover`.
const PENDING_STALE: Duration = Duration::from_secs(600);
/// Plans `recover` reads per round trip; it keeps reading until none are left.
const RECOVER_BATCH: i64 = 100;

/// Behaviour switches of one deployment.
#[derive(Debug, Clone, Copy)]
pub struct IndustrySettings {
    /// When false no plan is created. Installing, delivering, cancelling and reading still work,
    /// and nothing already reserved or installed is released.
    pub plans_enabled: bool,
}

pub struct IndustryService {
    store: IndustryStore,
    reservations: Arc<dyn InventoryReservations>,
    clock: Arc<dyn Clock>,
    settings: IndustrySettings,
}

fn clean(text: &str, message: &'static str) -> Result<String, IndustryError> {
    let trimmed = text.trim();
    let ok = (1..=MAX_TEXT).contains(&trimmed.chars().count())
        && trimmed.chars().all(|c| !c.is_control());
    if ok {
        Ok(trimmed.to_owned())
    } else {
        Err(IndustryError::Invalid(message))
    }
}

fn new_id() -> String {
    uuid::Uuid::new_v4().simple().to_string()
}

fn stored(phase: Phase) -> Stored {
    match phase {
        Phase::Pending | Phase::Reserved => Stored::Reserved,
        Phase::Installed => Stored::Installed,
        Phase::Delivered => Stored::Delivered,
        Phase::Cancelled => Stored::Cancelled,
    }
}

pub(crate) fn blueprint_view(b: BlueprintRow) -> BlueprintView {
    BlueprintView {
        id: b.id,
        blueprint_type_id: b.blueprint_type_id,
        product_type_id: b.product_type_id,
        product_per_run: b.product_per_run,
        kind: b.kind,
        runs_remaining: b.runs_remaining,
        committed_runs: b.committed_runs,
        me_level: b.me_level,
        te_level: b.te_level,
        owner: b.owner,
        recipe_version: b.recipe_version,
        materials: b.materials,
    }
}

fn expected_output(runs: u64, per_run: u64) -> u64 {
    runs.saturating_mul(per_run)
}

impl IndustryService {
    #[must_use]
    pub fn new(
        store: IndustryStore,
        reservations: Arc<dyn InventoryReservations>,
        clock: Arc<dyn Clock>,
        settings: IndustrySettings,
    ) -> Self {
        Self {
            store,
            reservations,
            clock,
            settings,
        }
    }

    fn view(&self, row: &PlanRow) -> PlanView {
        PlanView {
            id: row.id.clone(),
            name: row.name.clone(),
            blueprint_id: row.blueprint_id.clone(),
            product_type_id: row.product_type_id,
            runs: row.runs,
            facility_modifiers_bp: row.modifiers_bp.clone(),
            inputs: row
                .inputs
                .iter()
                .map(|i| PlanInputView {
                    type_id: i.type_id,
                    quantity: i.quantity,
                    reservation_held: i.reservation_id.is_some() && !i.settled,
                })
                .collect(),
            status: rules::job_status(stored(row.phase), row.ends_at, self.clock.now()),
            ends_at: row.ends_at,
            install_fee: row.install_fee,
            expected_output: expected_output(row.runs, row.product_per_run),
            delivered_output: row.delivered,
            version: row.version,
        }
    }

    async fn load(&self, w: &WorkspaceId, plan_id: &str) -> Result<PlanRow, IndustryError> {
        self.store
            .plan(w, plan_id)
            .await?
            .filter(|p| p.phase != Phase::Pending)
            .ok_or(IndustryError::NotFound)
    }

    /// Tells inventory what the stored state decided: consume after install, release after
    /// cancel. Safe to repeat. An input whose reservation inventory no longer knows is settled.
    async fn settle(&self, row: &PlanRow) -> Result<(), IndustryError> {
        let mut failed = false;
        for input in &row.inputs {
            let Some(raw) = input.reservation_id.as_deref().filter(|_| !input.settled) else {
                continue;
            };
            let Ok(id) = raw.parse::<ReservationId>() else {
                // Not an id inventory could know: nothing to tell it, so do not retry forever.
                self.store
                    .settle_input(&row.workspace, &row.id, input.type_id)
                    .await?;
                continue;
            };
            let result = match row.phase {
                Phase::Installed | Phase::Delivered => {
                    self.reservations.consume(&row.workspace, &id).await
                }
                Phase::Cancelled => self.reservations.release(&row.workspace, &id).await,
                Phase::Pending | Phase::Reserved => continue,
            };
            match result {
                Ok(()) | Err(ReservationError::NotFound | ReservationError::WrongState) => {
                    self.store
                        .settle_input(&row.workspace, &row.id, input.type_id)
                        .await?;
                }
                Err(error) => {
                    tracing::warn!(%error, "industry could not settle a reservation yet");
                    failed = true;
                }
            }
        }
        if failed {
            Err(IndustryError::Unavailable)
        } else {
            Ok(())
        }
    }

    /// Finishes interrupted work: tells inventory about installed and cancelled plans, and
    /// cancels creations abandoned half way. Returns how many plans were handled.
    pub async fn recover(&self) -> Result<u32, IndustryError> {
        let now = self.clock.now();
        let stale = UnixMillis(
            now.as_i64()
                .saturating_sub(i64::try_from(PENDING_STALE.as_millis()).unwrap_or(i64::MAX)),
        );
        let mut handled = 0;
        let mut failed = false;
        let mut after = String::new();
        loop {
            let batch = self.store.unsettled(stale, &after, RECOVER_BATCH).await?;
            let Some((_, last)) = batch.last() else {
                break;
            };
            after.clone_from(last);
            let full = i64::try_from(batch.len()).is_ok_and(|n| n == RECOVER_BATCH);
            for (w, plan_id) in batch {
                let Some(row) = self.store.plan(&w, &plan_id).await? else {
                    continue;
                };
                let done = if row.phase == Phase::Pending {
                    self.abandon_pending(&row).await
                } else {
                    self.settle(&row).await
                };
                // One plan that cannot be finished now must not hold back the others.
                match done {
                    Ok(()) => handled += 1,
                    Err(IndustryError::Unavailable) => failed = true,
                    Err(other) => return Err(other),
                }
            }
            if !full {
                break;
            }
        }
        if failed {
            Err(IndustryError::Unavailable)
        } else {
            Ok(handled)
        }
    }

    /// A creation that stopped before `mark_reserved`: the reservations it may hold are only
    /// known by their deterministic keys, so ask for each key again (the same request returns
    /// the same reservation) and release what comes back.
    async fn abandon_pending(&self, row: &PlanRow) -> Result<(), IndustryError> {
        for input in &row.inputs {
            let request = self.request(row, input.type_id, input.quantity);
            match self.reservations.reserve(&row.workspace, request).await {
                Ok(reservation) => {
                    self.reservations
                        .release(&row.workspace, &reservation.id)
                        .await
                        .map_err(|_| IndustryError::Unavailable)?;
                }
                // These mean the request never made a reservation, so there is nothing to release.
                Err(
                    ReservationError::Insufficient { .. }
                    | ReservationError::Disabled
                    | ReservationError::Invalid,
                ) => {}
                Err(_) => return Err(IndustryError::Unavailable),
            }
        }
        self.store.discard_pending(&row.workspace, &row.id).await
    }

    fn request(&self, row: &PlanRow, type_id: TypeId, quantity: u64) -> ReserveRequest {
        ReserveRequest {
            idempotency_key: format!("industry:{}:{}", row.id, type_id.get()),
            owner_ref: format!("industry:{}", row.id),
            group: GroupKey {
                source: row.source,
                location_id: row.location_id,
                type_id,
            },
            quantity,
        }
    }
}

fn validate_blueprint(b: &NewBlueprint) -> Result<(), IndustryError> {
    clean(
        &b.recipe_version,
        "Name the recipe version in 1 to 80 characters.",
    )?;
    if b.product_per_run == 0 || b.product_per_run > MAX_BASE_QUANTITY {
        return Err(IndustryError::Invalid("Products per run is out of range."));
    }
    if b.me_level > 10 || b.te_level > 20 {
        return Err(IndustryError::Invalid("ME is 0 to 10 and TE is 0 to 20."));
    }
    match (b.kind, b.runs_remaining) {
        (BlueprintKind::Original, None) => {}
        (BlueprintKind::Copy, Some(runs)) if (1..=rules::MAX_JOB_RUNS * 100).contains(&runs) => {}
        (BlueprintKind::Original, Some(_)) => {
            return Err(IndustryError::Invalid("An original has no run count."))
        }
        (BlueprintKind::Copy, _) => {
            return Err(IndustryError::Invalid("A copy needs its runs left."))
        }
    }
    if b.materials.is_empty() || b.materials.len() > MAX_MATERIALS {
        return Err(IndustryError::Invalid("List 1 to 50 materials."));
    }
    let mut seen = std::collections::BTreeSet::new();
    for (type_id, base) in &b.materials {
        if *base == 0 || *base > MAX_BASE_QUANTITY || !seen.insert(*type_id) {
            return Err(IndustryError::Invalid(
                "Each material needs a distinct type and a quantity above zero.",
            ));
        }
    }
    Ok(())
}

impl IndustryConsole for IndustryService {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<IndustryOverview, IndustryError>> {
        Box::pin(async move {
            let blueprints = self
                .store
                .blueprints(w)
                .await?
                .into_iter()
                .map(blueprint_view)
                .collect();
            let plans = self
                .store
                .plans(w)
                .await?
                .iter()
                .map(|p| self.view(p))
                .collect();
            Ok(IndustryOverview {
                blueprints,
                plans,
                plans_enabled: self.settings.plans_enabled,
            })
        })
    }

    fn add_blueprint<'a>(
        &'a self,
        w: &'a WorkspaceId,
        blueprint: NewBlueprint,
    ) -> BoxFuture<'a, Result<BlueprintView, IndustryError>> {
        Box::pin(async move {
            validate_blueprint(&blueprint)?;
            let id = new_id();
            self.store
                .insert_blueprint(w, &id, &blueprint, self.clock.now())
                .await?;
            let row = self
                .store
                .blueprint(w, &id)
                .await?
                .ok_or(IndustryError::NotFound)?;
            Ok(blueprint_view(row))
        })
    }

    fn create_plan<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan: NewPlan,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async move {
            if !self.settings.plans_enabled {
                return Err(IndustryError::Frozen);
            }
            let name = clean(&plan.name, "Use 1 to 80 characters without line breaks.")?;
            let blueprint = self
                .store
                .blueprint(w, &plan.blueprint_id)
                .await?
                .ok_or(IndustryError::NotFound)?;
            if blueprint.committed_runs > 0 {
                return Err(IndustryError::Conflict);
            }
            rules::validate_runs(
                blueprint.kind,
                blueprint.runs_remaining,
                blueprint.committed_runs,
                plan.runs,
            )
            .map_err(rule_error)?;
            let mut inputs = Vec::with_capacity(blueprint.materials.len());
            for (type_id, base) in &blueprint.materials {
                let need = rules::material_need(
                    *base,
                    plan.runs,
                    blueprint.me_level,
                    &plan.facility_modifiers_bp,
                )
                .map_err(rule_error)?;
                if need > MAX_INPUT_QUANTITY {
                    return Err(IndustryError::Invalid(
                        "A material quantity is more than stock can hold. Use fewer runs.",
                    ));
                }
                inputs.push((*type_id, need));
            }
            // Read every shortfall first, so the pilot sees the whole list at once and nothing is
            // reserved for a plan that cannot be completed.
            let mut shortfall = Vec::new();
            for (type_id, needed) in &inputs {
                let group = GroupKey {
                    source: plan.source,
                    location_id: plan.location_id,
                    type_id: *type_id,
                };
                let free = self
                    .reservations
                    .available(w, group)
                    .await
                    .map_err(|_| IndustryError::Unavailable)?
                    .available;
                if free < *needed {
                    shortfall.push(ShortfallLine {
                        type_id: *type_id,
                        needed: *needed,
                        available: free,
                    });
                }
            }
            if !shortfall.is_empty() {
                return Err(IndustryError::Shortfall(shortfall));
            }
            let plan_id = new_id();
            let plan = NewPlan { name, ..plan };
            self.store
                .insert_pending(w, &plan_id, &plan, &inputs, self.clock.now())
                .await?;
            let pending = self
                .store
                .plan(w, &plan_id)
                .await?
                .ok_or(IndustryError::NotFound)?;
            let mut made: Vec<(TypeId, ReservationId)> = Vec::new();
            let mut failure = None;
            // True when the failed request may still have created a reservation we never saw.
            let mut may_have_committed = false;
            for (type_id, quantity) in &inputs {
                match self
                    .reservations
                    .reserve(w, self.request(&pending, *type_id, *quantity))
                    .await
                {
                    Ok(r) => made.push((*type_id, r.id)),
                    Err(e) => {
                        may_have_committed = !matches!(
                            e,
                            ReservationError::Insufficient { .. }
                                | ReservationError::Disabled
                                | ReservationError::Invalid
                                | ReservationError::Conflict
                        );
                        failure = Some((*type_id, *quantity, e));
                        break;
                    }
                }
            }
            if let Some((type_id, needed, error)) = failure {
                let mut released = true;
                for (_, id) in &made {
                    if self.reservations.release(w, id).await.is_err() {
                        released = false;
                    }
                }
                // The plan row holds the only copy of the keys. A failed release, or a request
                // whose reply was lost, leaves it `pending`: `recover` asks for each key again
                // and releases what comes back.
                if released && !may_have_committed {
                    self.store.discard_pending(w, &plan_id).await?;
                }
                return Err(match error {
                    ReservationError::Insufficient { available } => {
                        IndustryError::Shortfall(vec![ShortfallLine {
                            type_id,
                            needed,
                            available,
                        }])
                    }
                    _ => IndustryError::Unavailable,
                });
            }
            let ids: Vec<(TypeId, String)> = made
                .iter()
                .map(|(t, id)| (*t, id.as_str().to_owned()))
                .collect();
            self.store
                .mark_reserved(w, &plan_id, &ids, self.clock.now())
                .await?;
            Ok(self.view(&self.load(w, &plan_id).await?))
        })
    }

    fn install<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
        expected_version: u64,
        ends_at: UnixMillis,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async move {
            let row = self.load(w, plan_id).await?;
            if row.phase != Phase::Reserved || row.version != expected_version {
                return Err(IndustryError::Conflict);
            }
            if ends_at.as_i64() <= 0 {
                return Err(IndustryError::Invalid("Enter the job's end time."));
            }
            self.store
                .install(w, plan_id, expected_version, ends_at, self.clock.now())
                .await?;
            let row = self.load(w, plan_id).await?;
            if self.settle(&row).await.is_err() {
                // The plan is installed; `recover` consumes the reservations later.
                tracing::warn!("industry install recorded, inventory not yet told");
            }
            Ok(self.view(&self.load(w, plan_id).await?))
        })
    }

    fn deliver<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
        quantity: u64,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async move {
            let row = self.load(w, plan_id).await?;
            if row.phase != Phase::Installed {
                return Err(IndustryError::Conflict);
            }
            let now = self.clock.now();
            if row.ends_at.is_none_or(|end| end > now) {
                return Err(IndustryError::Invalid("The job has not finished yet."));
            }
            let expected = expected_output(row.runs, row.product_per_run);
            if quantity == 0 || quantity > expected {
                return Err(IndustryError::Invalid(
                    "Deliver between 1 and the planned output.",
                ));
            }
            self.store.deliver(w, plan_id, quantity, now).await?;
            Ok(self.view(&self.load(w, plan_id).await?))
        })
    }

    fn cancel<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
    ) -> BoxFuture<'a, Result<PlanView, IndustryError>> {
        Box::pin(async move {
            let row = self.load(w, plan_id).await?;
            match row.phase {
                Phase::Cancelled => {
                    // Repeating a cancel is harmless; finish telling inventory if it is pending.
                    let _ = self.settle(&row).await;
                    return Ok(self.view(&self.load(w, plan_id).await?));
                }
                Phase::Reserved => {}
                _ => return Err(IndustryError::Conflict),
            }
            self.store
                .cancel(w, plan_id, &[Phase::Reserved], self.clock.now())
                .await?;
            let row = self.load(w, plan_id).await?;
            if self.settle(&row).await.is_err() {
                tracing::warn!("industry cancel recorded, inventory not yet told");
            }
            Ok(self.view(&self.load(w, plan_id).await?))
        })
    }

    fn check_preview<'a>(
        &'a self,
        w: &'a WorkspaceId,
        plan_id: &'a str,
        lines: Vec<PreviewLine>,
    ) -> BoxFuture<'a, Result<Vec<PreviewDiff>, IndustryError>> {
        Box::pin(async move {
            let row = self.load(w, plan_id).await?;
            let ours: Vec<(TypeId, u64)> =
                row.inputs.iter().map(|i| (i.type_id, i.quantity)).collect();
            Ok(rules::compare_preview(&ours, &lines))
        })
    }
}
