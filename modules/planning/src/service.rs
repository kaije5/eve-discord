//! The planning service: the one place that decides what a goal needs and what the planner may
//! suggest. It reads other modules only through kernel ports, reserves nothing and buys nothing.
//! Port data is gathered outside any transaction; the write that follows names the goal version
//! it was computed from, so an edit made meanwhile makes the refresh a `Conflict`, not a guess.

use std::collections::{HashMap, HashSet};
use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, CollectedMovement, CollectedMovements, DeliveredLine, ExceptionKind, ExceptionView,
    ExpectedProduction, GoalEdit, GoalState, GoalView, GroupKey, IndustryConsole,
    InventoryReservations, JobStatus, LinePolicy, LinePosition, LineSpec, NewGoal, PlanningConsole,
    PlanningError, PlanningOverview, SuggestionKind, SuggestionStatus, SuggestionView,
    TripDeliveries, TypeId, UnixMillis, WorkspaceId,
};

use crate::rules::{self, Forecast, GoalInput, LineInput, Pools, Position};
use crate::store::{
    GoalRow, NewGoalRow, PlanningStore, ReceiptKind, ReceiptRow, RefreshWrite, Snapshot,
    StatusChange, SuggestionRow, SuggestionWrite,
};

/// Largest quantity of one input or product; inventory refuses more than this per reservation.
pub const MAX_QUANTITY: u64 = 2_147_483_647;
const MAX_LINES: usize = 50;
const MAX_TEXT: usize = 80;
const REF_PREFIX: &str = "planning:";

/// Behaviour switches of one deployment.
#[derive(Debug, Clone, Copy)]
pub struct PlanningSettings {
    /// When false the planner writes no suggestion and refuses to commit one. Goals, receipts,
    /// plan links and exports keep working, and committed suggestions are never touched.
    pub suggestions_enabled: bool,
}

pub struct PlanningService {
    store: PlanningStore,
    inventory: Arc<dyn InventoryReservations>,
    expected: Arc<dyn ExpectedProduction>,
    collected: Arc<dyn CollectedMovements>,
    industry: Arc<dyn IndustryConsole>,
    trips: Arc<dyn TripDeliveries>,
    clock: Arc<dyn Clock>,
    settings: PlanningSettings,
}

fn new_id() -> String {
    uuid::Uuid::new_v4().simple().to_string()
}

fn unavailable(error: impl std::fmt::Display) -> PlanningError {
    tracing::warn!(%error, "planning could not read another module");
    PlanningError::Unavailable
}

fn clean(text: &str) -> Result<String, PlanningError> {
    let trimmed = text.trim();
    let ok = (1..=MAX_TEXT).contains(&trimmed.chars().count())
        && trimmed.chars().all(|c| !c.is_control());
    if ok {
        Ok(trimmed.to_owned())
    } else {
        Err(PlanningError::Invalid(
            "the name must be 1 to 80 characters",
        ))
    }
}

fn check_lines(product: TypeId, lines: &[LineSpec]) -> Result<(), PlanningError> {
    if lines.is_empty() || lines.len() > MAX_LINES {
        return Err(PlanningError::Invalid("a goal needs 1 to 50 inputs"));
    }
    let mut seen = HashSet::new();
    for l in lines {
        if l.quantity == 0 || l.quantity > MAX_QUANTITY {
            return Err(PlanningError::Invalid(
                "every input needs a quantity from 1 to 2147483647",
            ));
        }
        if !seen.insert(l.type_id) {
            return Err(PlanningError::Invalid("an input is listed twice"));
        }
        if l.type_id == product {
            return Err(PlanningError::Invalid("a goal cannot need its own product"));
        }
    }
    Ok(())
}

fn check_units(units: u64) -> Result<(), PlanningError> {
    if units == 0 || units > MAX_QUANTITY {
        Err(PlanningError::Invalid("units must be from 1 to 2147483647"))
    } else {
        Ok(())
    }
}

pub(crate) fn requirement_ref(goal: &str, line_no: u32, revision: u32) -> String {
    format!("{REF_PREFIX}{goal}:{line_no}:{revision}")
}

/// `planning:{goal}:{line}:{revision}` to the goal id and line number.
fn parse_ref(text: &str) -> Option<(&str, u32)> {
    let rest = text.strip_prefix(REF_PREFIX)?;
    let mut parts = rest.split(':');
    let goal = parts.next()?;
    let line = parts.next()?.parse().ok()?;
    parts.next()?.parse::<u32>().ok()?;
    parts.next().is_none().then_some((goal, line))
}

/// What a refresh computed for one active goal.
struct Computed {
    positions: HashMap<u32, Position>,
}

/// Receipts of one goal merged with what this refresh adds: `(kind, source)` to `(line, qty)`.
fn merged_receipts(
    existing: &[&ReceiptRow],
    added: &[(u32, ReceiptKind, String, u64)],
) -> HashMap<(ReceiptKind, String), (u32, u64)> {
    let mut map: HashMap<(ReceiptKind, String), (u32, u64)> = existing
        .iter()
        .map(|r| ((r.kind, r.source_id.clone()), (r.line_no, r.quantity)))
        .collect();
    for (line, kind, id, qty) in added {
        let entry = map.entry((*kind, id.clone())).or_insert((*line, 0));
        entry.1 = entry.1.max(*qty);
    }
    map
}

fn received_on(
    merged: &HashMap<(ReceiptKind, String), (u32, u64)>,
    line: u32,
    kind: ReceiptKind,
) -> u64 {
    merged
        .iter()
        .filter(|((k, _), (l, _))| *k == kind && *l == line)
        .map(|(_, (_, q))| *q)
        .sum()
}

impl PlanningService {
    #[must_use]
    #[allow(clippy::too_many_arguments)]
    pub fn new(
        store: PlanningStore,
        inventory: Arc<dyn InventoryReservations>,
        expected: Arc<dyn ExpectedProduction>,
        collected: Arc<dyn CollectedMovements>,
        industry: Arc<dyn IndustryConsole>,
        trips: Arc<dyn TripDeliveries>,
        clock: Arc<dyn Clock>,
        settings: PlanningSettings,
    ) -> Self {
        Self {
            store,
            inventory,
            expected,
            collected,
            industry,
            trips,
            clock,
            settings,
        }
    }

    /// The goal as stored, with the three amounts only where `computed` has them.
    fn view(
        &self,
        row: &GoalRow,
        receipts: &[ReceiptRow],
        computed: Option<&Computed>,
    ) -> GoalView {
        let mine: Vec<&ReceiptRow> = receipts.iter().filter(|r| r.goal_id == row.id).collect();
        let merged = merged_receipts(&mine, &[]);
        let consumed = row.consumed_at.is_some();
        let blocked = |line: u32| {
            row.suggestions
                .iter()
                .any(|s| s.line_no == line && s.status == SuggestionStatus::Missed)
        };
        let lines: Vec<LinePosition> = row
            .lines
            .iter()
            .filter(|l| l.active)
            .map(|l| {
                let p = computed.and_then(|c| c.positions.get(&l.line_no));
                LinePosition {
                    line_no: l.line_no,
                    revision: l.revision,
                    type_id: l.type_id,
                    quantity: l.quantity,
                    policy: l.policy,
                    received: received_on(&merged, l.line_no, ReceiptKind::Pickup)
                        + received_on(&merged, l.line_no, ReceiptKind::Trip),
                    needed_now: p.map_or(0, |p| p.needed_now),
                    expected_locally: p.map_or(0, |p| p.expected_locally),
                    still_to_buy: p.map_or(0, |p| p.still_to_buy),
                    blocked: blocked(l.line_no),
                }
            })
            .collect();
        let suggestions: Vec<SuggestionView> = row
            .suggestions
            .iter()
            .map(|s| SuggestionView {
                id: s.id.clone(),
                line_no: s.line_no,
                line_revision: s.line_revision,
                type_id: s.type_id,
                kind: s.kind,
                quantity: s.quantity,
                status: s.status,
                requirement_ref: requirement_ref(&row.id, s.line_no, s.line_revision),
                due_at: s.due_at,
                received: received_on(&merged, s.line_no, receipt_kind(s.kind)),
            })
            .collect();
        let mut exceptions = Vec::new();
        for s in &row.suggestions {
            match s.status {
                SuggestionStatus::Missed => exceptions.push(ExceptionView {
                    goal_id: row.id.clone(),
                    line_no: s.line_no,
                    kind: ExceptionKind::MissedPickup,
                }),
                SuggestionStatus::Committed => {
                    let line = row.lines.iter().find(|l| l.line_no == s.line_no);
                    let outdated = match line {
                        None => true,
                        Some(l) if !l.active || l.revision != s.line_revision => true,
                        Some(l) => match (computed, consumed) {
                            (Some(c), false) => c.positions.get(&l.line_no).is_some_and(|p| {
                                let target =
                                    match s.kind {
                                        SuggestionKind::Pickup => p.expected_locally,
                                        SuggestionKind::Shopping => p.still_to_buy,
                                    } + received_on(&merged, l.line_no, receipt_kind(s.kind));
                                target != s.quantity
                            }),
                            _ => false,
                        },
                    };
                    if outdated {
                        exceptions.push(ExceptionView {
                            goal_id: row.id.clone(),
                            line_no: s.line_no,
                            kind: ExceptionKind::CommittedOutdated,
                        });
                    }
                }
                _ => {}
            }
        }
        GoalView {
            id: row.id.clone(),
            name: row.name.clone(),
            product_type_id: row.product,
            units: row.units,
            source: row.source,
            location_id: row.location_id,
            state: row.state,
            version: row.version,
            plan_id: row.plan_id.clone(),
            inputs_consumed: consumed,
            delivered_output: row.delivered_output,
            surplus_exportable: rules::export_limit(row.delivered_output, row.units, row.exported),
            exported: row.exported,
            lines,
            suggestions,
            exceptions,
        }
    }

    fn plain_views(&self, snap: &Snapshot) -> Vec<GoalView> {
        snap.goals
            .iter()
            .map(|g| self.view(g, &snap.receipts, None))
            .collect()
    }

    /// Reconciles every active goal of the workspace in creation order, writes what changed and
    /// returns all goals. Goals compete for one stock and forecast pool, oldest first.
    async fn sync(&self, w: &WorkspaceId) -> Result<Vec<GoalView>, PlanningError> {
        let snap = self.store.snapshot(w).await?;
        let active: Vec<&GoalRow> = snap
            .goals
            .iter()
            .filter(|g| g.state == GoalState::Active)
            .collect();
        if active.is_empty() {
            return Ok(self.plain_views(&snap));
        }
        let now = self.clock.now();

        let forecast_lines = self.expected.expected(w).await.map_err(unavailable)?;
        let movements = self.collected.collected(w).await.map_err(unavailable)?;
        let deliveries = self
            .trips
            .delivered(w, REF_PREFIX)
            .await
            .map_err(unavailable)?;
        let plans = if active.iter().any(|g| g.plan_id.is_some()) {
            self.industry.overview(w).await.map_err(unavailable)?.plans
        } else {
            Vec::new()
        };

        let mut pools = Pools::default();
        for f in &forecast_lines {
            let Some(amount) = f.quantity.amount else {
                continue;
            };
            if f.until.is_some_and(|u| u <= now) || amount == 0 {
                continue;
            }
            let entry = pools.forecast.entry(f.type_id).or_insert(Forecast {
                amount: 0,
                until: None,
            });
            entry.amount = entry.amount.saturating_add(amount);
            entry.until = match (entry.until, f.until) {
                (Some(a), Some(b)) => Some(a.min(b)),
                (a, b) => a.or(b),
            };
        }
        for g in &active {
            if g.consumed_at.is_some() {
                continue;
            }
            for l in g.lines.iter().filter(|l| l.active) {
                let key = GroupKey {
                    source: g.source,
                    location_id: g.location_id,
                    type_id: l.type_id,
                };
                if let std::collections::hash_map::Entry::Vacant(slot) = pools.stock.entry(key) {
                    let a = self
                        .inventory
                        .available(w, key)
                        .await
                        .map_err(unavailable)?;
                    slot.insert(a.available);
                }
            }
        }

        let mut claimed: HashSet<(ReceiptKind, String)> = snap
            .receipts
            .iter()
            .map(|r| (r.kind, r.source_id.clone()))
            .collect();
        let mut computed: HashMap<String, Computed> = HashMap::new();
        for g in active {
            let (write, c) = self.plan_goal(
                g,
                &snap,
                &deliveries,
                &movements,
                &plans,
                &mut pools,
                &mut claimed,
                now,
            );
            match self
                .store
                .apply_refresh(w, &g.id, g.version, &write, now)
                .await
            {
                Ok(()) => {
                    computed.insert(g.id.clone(), c);
                }
                // Another refresh or an edit got there first; its state is what the view shows.
                Err(PlanningError::Conflict) => {}
                Err(e) => return Err(e),
            }
        }

        let fresh = self.store.snapshot(w).await?;
        Ok(fresh
            .goals
            .iter()
            .map(|g| self.view(g, &fresh.receipts, computed.get(&g.id)))
            .collect())
    }

    /// Decides everything one active goal writes. Pure over its inputs apart from the pools and
    /// the claimed set it updates.
    #[allow(clippy::too_many_arguments)]
    fn plan_goal(
        &self,
        g: &GoalRow,
        snap: &Snapshot,
        deliveries: &[DeliveredLine],
        movements: &[CollectedMovement],
        plans: &[kernel::PlanView],
        pools: &mut Pools,
        claimed: &mut HashSet<(ReceiptKind, String)>,
        now: UnixMillis,
    ) -> (RefreshWrite, Computed) {
        let mut write = RefreshWrite::default();
        let mine: Vec<&ReceiptRow> = snap.receipts.iter().filter(|r| r.goal_id == g.id).collect();
        let type_of = |line: u32| {
            g.lines
                .iter()
                .find(|l| l.line_no == line)
                .map(|l| l.type_id)
        };

        // Receipts from delivered trip lines: a line's cumulative total, raised never lowered.
        for d in deliveries {
            let Some((goal_id, line_no)) = parse_ref(&d.requirement_ref) else {
                continue;
            };
            if goal_id != g.id || type_of(line_no) != Some(d.type_id) || d.delivered == 0 {
                continue;
            }
            let stored = mine
                .iter()
                .find(|r| r.kind == ReceiptKind::Trip && r.source_id == d.line_id)
                .map(|r| r.quantity);
            if stored.is_none_or(|q| q < d.delivered) {
                write
                    .receipts
                    .push((line_no, ReceiptKind::Trip, d.line_id.clone(), d.delivered));
            }
        }
        // Receipts from confirmed pickups made after the pilot committed to waiting.
        for s in g
            .suggestions
            .iter()
            .filter(|s| s.kind == SuggestionKind::Pickup)
            .filter(|s| {
                matches!(
                    s.status,
                    SuggestionStatus::Committed | SuggestionStatus::Missed
                )
            })
        {
            let Some(since) = s.committed_at else {
                continue;
            };
            let merged = merged_receipts(&mine, &write.receipts);
            let mut have = received_on(&merged, s.line_no, ReceiptKind::Pickup)
                .saturating_sub(s.received_baseline);
            let mut candidates: Vec<&CollectedMovement> = movements
                .iter()
                .filter(|m| m.type_id == s.type_id && m.confirmed_at >= since && m.quantity > 0)
                .collect();
            candidates.sort_by(|a, b| {
                (a.confirmed_at, &a.pickup_id).cmp(&(b.confirmed_at, &b.pickup_id))
            });
            for m in candidates {
                if have >= s.quantity {
                    break;
                }
                if claimed.insert((ReceiptKind::Pickup, m.pickup_id.clone())) {
                    write.receipts.push((
                        s.line_no,
                        ReceiptKind::Pickup,
                        m.pickup_id.clone(),
                        m.quantity,
                    ));
                    have += m.quantity;
                }
            }
        }
        let merged = merged_receipts(&mine, &write.receipts);

        // The linked industry plan: reserved inputs are in hand, an installed job has consumed
        // them (once), a delivered one reports its output, a cancelled one is unlinked.
        let plan = g
            .plan_id
            .as_deref()
            .and_then(|id| plans.iter().find(|p| p.id == id));
        let mut reserved: HashMap<TypeId, u64> = HashMap::new();
        if let Some(p) = plan {
            match p.status {
                JobStatus::Reserved => {
                    for i in p.inputs.iter().filter(|i| i.reservation_held) {
                        *reserved.entry(i.type_id).or_default() += i.quantity;
                    }
                }
                JobStatus::Running | JobStatus::Finished | JobStatus::Delivered => {
                    write.consumed = g.consumed_at.is_none();
                }
                JobStatus::Cancelled => write.clear_plan = true,
            }
            if p.status == JobStatus::Delivered {
                if let Some(out) = p.delivered_output {
                    write.delivered_output = (g.delivered_output != Some(out)).then_some(out);
                    write.completed = true;
                }
            }
        }
        let consumed = g.consumed_at.is_some() || write.consumed;

        // Suggestion bookkeeping: fulfilled, missed.
        let mut missed_lines: HashSet<u32> = HashSet::new();
        for s in &g.suggestions {
            let status = match s.status {
                SuggestionStatus::Committed | SuggestionStatus::Missed => {
                    let got = received_on(&merged, s.line_no, receipt_kind(s.kind))
                        .saturating_sub(s.received_baseline);
                    if got >= s.quantity {
                        Some(SuggestionStatus::Fulfilled)
                    } else if s.kind == SuggestionKind::Pickup
                        && s.status == SuggestionStatus::Committed
                        && s.due_at.is_some_and(|d| now >= d)
                    {
                        Some(SuggestionStatus::Missed)
                    } else {
                        None
                    }
                }
                _ => None,
            };
            if let Some(to) = status {
                write.status_changes.push(StatusChange {
                    id: s.id.clone(),
                    from: s.status,
                    to,
                });
            }
            if status.unwrap_or(s.status) == SuggestionStatus::Missed {
                missed_lines.insert(s.line_no);
            }
        }

        let input = GoalInput {
            id: g.id.clone(),
            source: g.source,
            location_id: g.location_id,
            consumed,
            lines: g
                .lines
                .iter()
                .filter(|l| l.active)
                .map(|l| LineInput {
                    line_no: l.line_no,
                    type_id: l.type_id,
                    quantity: l.quantity,
                    policy: l.policy,
                    received: received_on(&merged, l.line_no, ReceiptKind::Pickup)
                        + received_on(&merged, l.line_no, ReceiptKind::Trip),
                    reserved_by_plan: reserved.get(&l.type_id).copied().unwrap_or(0),
                    blocked: missed_lines.contains(&l.line_no),
                })
                .collect(),
        };
        let positions: HashMap<u32, Position> = rules::partition(pools, &input)
            .into_iter()
            .map(|p| (p.line_no, p))
            .collect();

        if consumed || !self.settings.suggestions_enabled {
            write.supersede_open = true;
        } else {
            for l in g.lines.iter().filter(|l| l.active) {
                if missed_lines.contains(&l.line_no) {
                    continue;
                }
                let Some(p) = positions.get(&l.line_no) else {
                    continue;
                };
                for (kind, qty) in [
                    (SuggestionKind::Pickup, p.expected_locally),
                    (SuggestionKind::Shopping, p.still_to_buy),
                ] {
                    let due_at = if kind == SuggestionKind::Pickup {
                        p.due_at
                    } else {
                        None
                    };
                    let existing: Option<&SuggestionRow> = g.suggestions.iter().find(|s| {
                        s.line_no == l.line_no && s.line_revision == l.revision && s.kind == kind
                    });
                    match existing {
                        None if qty > 0 => write.suggestions.push(SuggestionWrite {
                            id: new_id(),
                            line_no: l.line_no,
                            revision: l.revision,
                            kind,
                            type_id: l.type_id,
                            quantity: qty,
                            due_at,
                        }),
                        Some(s) if s.status == SuggestionStatus::Superseded && qty > 0 => {
                            write.suggestions.push(SuggestionWrite {
                                id: s.id.clone(),
                                line_no: l.line_no,
                                revision: l.revision,
                                kind,
                                type_id: l.type_id,
                                quantity: qty,
                                due_at,
                            });
                        }
                        Some(s) if s.status == SuggestionStatus::Open => {
                            if qty == 0 {
                                write.status_changes.push(StatusChange {
                                    id: s.id.clone(),
                                    from: SuggestionStatus::Open,
                                    to: SuggestionStatus::Superseded,
                                });
                            } else if s.quantity != qty || s.due_at != due_at {
                                write.suggestions.push(SuggestionWrite {
                                    id: s.id.clone(),
                                    line_no: l.line_no,
                                    revision: l.revision,
                                    kind,
                                    type_id: l.type_id,
                                    quantity: qty,
                                    due_at,
                                });
                            }
                        }
                        _ => {}
                    }
                }
            }
        }
        (write, Computed { positions })
    }

    /// The goal after a change: refreshed when the other modules answer, as stored when they
    /// do not. The change itself already happened, so a failed read must not hide it.
    async fn view_for(&self, w: &WorkspaceId, goal: &str) -> Result<GoalView, PlanningError> {
        if let Ok(views) = self.sync(w).await {
            if let Some(v) = views.into_iter().find(|v| v.id == goal) {
                return Ok(v);
            }
        }
        let snap = self.store.snapshot(w).await?;
        self.plain_views(&snap)
            .into_iter()
            .find(|v| v.id == goal)
            .ok_or(PlanningError::NotFound)
    }

    /// Edges product to inputs of every active goal except `skip`, for the cycle check.
    fn edges(snap: &Snapshot, skip: Option<&str>) -> HashMap<TypeId, Vec<TypeId>> {
        let mut edges: HashMap<TypeId, Vec<TypeId>> = HashMap::new();
        for g in snap
            .goals
            .iter()
            .filter(|g| g.state == GoalState::Active && Some(g.id.as_str()) != skip)
        {
            edges
                .entry(g.product)
                .or_default()
                .extend(g.lines.iter().filter(|l| l.active).map(|l| l.type_id));
        }
        edges
    }

    fn check_cycle(
        snap: &Snapshot,
        skip: Option<&str>,
        product: TypeId,
        lines: &[LineSpec],
    ) -> Result<(), PlanningError> {
        let mut edges = Self::edges(snap, skip);
        edges
            .entry(product)
            .or_default()
            .extend(lines.iter().map(|l| l.type_id));
        if rules::creates_cycle(&edges, product) {
            Err(PlanningError::Invalid(
                "that would make a product need itself through another goal",
            ))
        } else {
            Ok(())
        }
    }
}

fn receipt_kind(kind: SuggestionKind) -> ReceiptKind {
    match kind {
        SuggestionKind::Pickup => ReceiptKind::Pickup,
        SuggestionKind::Shopping => ReceiptKind::Trip,
    }
}

impl PlanningConsole for PlanningService {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<PlanningOverview, PlanningError>> {
        Box::pin(async move {
            Ok(PlanningOverview {
                goals: self.sync(w).await?,
                suggestions_enabled: self.settings.suggestions_enabled,
            })
        })
    }

    fn create_goal<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal: NewGoal,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            let name = clean(&goal.name)?;
            check_units(goal.units)?;
            check_lines(goal.product_type_id, &goal.lines)?;
            let snap = self.store.snapshot(w).await?;
            Self::check_cycle(&snap, None, goal.product_type_id, &goal.lines)?;
            let id = new_id();
            self.store
                .insert_goal(
                    w,
                    &NewGoalRow {
                        id: &id,
                        name: &name,
                        product: goal.product_type_id,
                        units: goal.units,
                        source: goal.source,
                        location_id: goal.location_id,
                        lines: &goal.lines,
                    },
                    self.clock.now(),
                )
                .await?;
            self.view_for(w, &id).await
        })
    }

    fn edit_goal<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
        edit: GoalEdit,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            let name = clean(&edit.name)?;
            check_units(edit.units)?;
            let snap = self.store.snapshot(w).await?;
            let row = snap
                .goals
                .iter()
                .find(|g| g.id == goal_id)
                .ok_or(PlanningError::NotFound)?;
            check_lines(row.product, &edit.lines)?;
            Self::check_cycle(&snap, Some(goal_id), row.product, &edit.lines)?;
            self.store
                .edit_goal(
                    w,
                    goal_id,
                    version,
                    &name,
                    edit.units,
                    &edit.lines,
                    self.clock.now(),
                )
                .await?;
            self.view_for(w, goal_id).await
        })
    }

    fn refresh<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            self.sync(w)
                .await?
                .into_iter()
                .find(|v| v.id == goal_id)
                .ok_or(PlanningError::NotFound)
        })
    }

    fn commit<'a>(
        &'a self,
        w: &'a WorkspaceId,
        suggestion_id: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            if !self.settings.suggestions_enabled {
                return Err(PlanningError::SuggestionsOff);
            }
            let goal = self
                .store
                .commit_suggestion(w, suggestion_id, self.clock.now())
                .await?;
            self.view_for(w, &goal).await
        })
    }

    fn replan<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
        line_no: u32,
        policy: LinePolicy,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            self.store
                .replan(w, goal_id, version, line_no, policy, self.clock.now())
                .await?;
            self.view_for(w, goal_id).await
        })
    }

    fn link_plan<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
        plan_id: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            let snap = self.store.snapshot(w).await?;
            let row = snap
                .goals
                .iter()
                .find(|g| g.id == goal_id)
                .ok_or(PlanningError::NotFound)?;
            let plans = self.industry.overview(w).await.map_err(unavailable)?.plans;
            let plan = plans
                .iter()
                .find(|p| p.id == plan_id)
                .ok_or(PlanningError::NotFound)?;
            if plan.product_type_id != row.product || plan.status == JobStatus::Cancelled {
                return Err(PlanningError::Invalid(
                    "that plan does not make this goal's product or was cancelled",
                ));
            }
            self.store
                .set_plan(w, goal_id, version, plan_id, self.clock.now())
                .await?;
            self.view_for(w, goal_id).await
        })
    }

    fn export_surplus<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        quantity: u64,
        key: &'a str,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            if quantity == 0 || quantity > MAX_QUANTITY {
                return Err(PlanningError::Invalid(
                    "quantity must be from 1 to 2147483647",
                ));
            }
            if !(1..=64).contains(&key.len()) {
                return Err(PlanningError::Invalid("the key must be 1 to 64 characters"));
            }
            // Observe the plan first so the limit rests on what industry reports now.
            self.refresh(w, goal_id).await?;
            self.store
                .record_export(w, goal_id, quantity, key, self.clock.now())
                .await?;
            self.view_for(w, goal_id).await
        })
    }

    fn cancel_goal<'a>(
        &'a self,
        w: &'a WorkspaceId,
        goal_id: &'a str,
        version: u64,
    ) -> BoxFuture<'a, Result<GoalView, PlanningError>> {
        Box::pin(async move {
            self.store
                .cancel(w, goal_id, version, self.clock.now())
                .await?;
            self.view_for(w, goal_id).await
        })
    }
}
