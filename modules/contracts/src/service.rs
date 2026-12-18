//! The obligations console: validation of manual entries, views with the clock applied,
//! appraisal from market depth, stock checks and reconciliation. Nothing here moves goods or
//! ISK, and nothing creates stock (ADR 0031).

use std::collections::HashMap;
use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    AppraisalLineView, AppraisalView, AssetObservations, CatalogLookup, Clock, ContractSourceView,
    DepthQuote, EvidenceView, GroupKey, InventoryReservations, Isk, ManualItemRequest,
    ManualRequest, ManualStatus, MarketDemand, MarketDepth, ObligationError, ObligationItemView,
    ObligationView, ObligationsConsole, ObligationsOverview, PlaceView, StockCheckView,
    StockSource, TypeId, UnixMillis, WorkspaceId,
};

use crate::demand::DemandPublisher;
use crate::{
    appraise, phase, Appraisal, Basis, ContractKind, ContractsError, EvidenceKind, ItemKind,
    ItemsState, LineInput, LineStatus, NewItem, NewManual, Obligation, Origin, Phase, Role, Side,
    SqliteContractsStore, Status,
};

/// Manual entries one workspace may hold.
pub const MAX_MANUAL: u64 = 200;
const MAX_ITEMS: usize = 100;
const MAX_TITLE: usize = 80;
const MAX_QUANTITY: u64 = 1_000_000_000_000;
const MICRO: u64 = 1_000_000;
/// Written on manual rows; the console has no finer actor than the signed-in workspace.
const AUTHOR: &str = "web";

pub struct ObligationsDeps {
    pub store: SqliteContractsStore,
    pub clock: Arc<dyn Clock>,
    pub depth: Arc<dyn MarketDepth>,
    /// `None` when inventory is off: settled contracts then have no asset data.
    pub assets: Option<Arc<dyn AssetObservations>>,
    pub demand: Arc<dyn MarketDemand>,
    pub catalog: Arc<dyn CatalogLookup>,
    /// `None` when inventory is off.
    pub stock: Option<Arc<dyn InventoryReservations>>,
    pub imports_enabled: bool,
    pub reminders_enabled: bool,
}

pub struct ObligationsService {
    store: SqliteContractsStore,
    clock: Arc<dyn Clock>,
    depth: Arc<dyn MarketDepth>,
    assets: Option<Arc<dyn AssetObservations>>,
    catalog: Arc<dyn CatalogLookup>,
    stock: Option<Arc<dyn InventoryReservations>>,
    publisher: DemandPublisher,
    imports_enabled: bool,
    reminders_enabled: bool,
}

fn unavailable<E>(_: E) -> ObligationError {
    ObligationError::Unavailable
}

// Price and check availability once per fungible stack on each side of the exchange.
fn combined_stacks(items: &[NewItem]) -> Result<Vec<NewItem>, ObligationError> {
    let mut positions = HashMap::new();
    let mut combined: Vec<NewItem> = Vec::with_capacity(items.len());
    for item in items {
        if item.kind == ItemKind::Stack {
            let position = *positions
                .entry((item.type_id, item.side))
                .or_insert(combined.len());
            if let Some(stack) = combined.get_mut(position) {
                stack.quantity = stack
                    .quantity
                    .checked_add(item.quantity)
                    .ok_or(ObligationError::Unavailable)?;
                continue;
            }
        }
        combined.push(*item);
    }
    Ok(combined)
}

fn map(e: ContractsError) -> ObligationError {
    match e {
        ContractsError::Invalid(text) => ObligationError::Invalid(text),
        ContractsError::NotFound => ObligationError::NotFound,
        ContractsError::Conflict => ObligationError::Conflict,
        ContractsError::Storage(_) | ContractsError::Range(_) => ObligationError::Unavailable,
    }
}

fn isk(text: &str, what: &'static str) -> Result<i64, ObligationError> {
    Isk::parse(text.trim())
        .map(Isk::hundredths)
        .map_err(|_| ObligationError::Invalid(what))
}

/// Cubic metres as typed, to millionths. At most six decimals, no sign.
fn volume(text: &str) -> Result<u64, ObligationError> {
    const BAD: ObligationError =
        ObligationError::Invalid("Enter the volume in m³ as a positive number.");
    let text = text.trim();
    let (whole, frac) = text.split_once('.').unwrap_or((text, ""));
    let digits = |s: &str| s.bytes().all(|b| b.is_ascii_digit());
    if whole.is_empty() || !digits(whole) || !digits(frac) || frac.len() > 6 {
        return Err(BAD);
    }
    let whole: u64 = whole.parse().map_err(|_| BAD)?;
    let frac_value: u64 = if frac.is_empty() {
        0
    } else {
        let padded = format!("{frac:0<6}");
        padded.parse().map_err(|_| BAD)?
    };
    let micro = whole
        .checked_mul(MICRO)
        .and_then(|w| w.checked_add(frac_value))
        .ok_or(BAD)?;
    if micro == 0 || i64::try_from(micro).is_err() {
        return Err(BAD);
    }
    Ok(micro)
}

fn line_status(status: LineStatus) -> &'static str {
    match status {
        LineStatus::Priced => "priced",
        LineStatus::Partial => "partial",
        LineStatus::Stale => "stale",
        LineStatus::NoOrders => "no_orders",
        LineStatus::NotCollected => "not_collected",
        LineStatus::UnknownLocation => "unknown_location",
        LineStatus::Unpriced => "unpriced",
    }
}

fn role_str(role: Role) -> &'static str {
    match role {
        Role::Issuer => "issuer",
        Role::Assignee => "assignee",
        Role::Acceptor => "acceptor",
    }
}

fn phase_str(phase: Phase) -> &'static str {
    match phase {
        Phase::Open => "open",
        Phase::Expired => "expired",
        Phase::InProgress => "in_progress",
        Phase::Overdue => "overdue",
        Phase::Settled => "settled",
        Phase::Closed => "closed",
    }
}

fn items_state_str(state: ItemsState) -> &'static str {
    match state {
        ItemsState::None => "none",
        ItemsState::Pending => "pending",
        ItemsState::Known => "known",
        ItemsState::Hidden => "hidden",
        ItemsState::Sealed => "sealed",
    }
}

/// Names and quotes looked up once per overview.
#[derive(Default)]
struct Lookups {
    types: HashMap<u32, Option<String>>,
    places: HashMap<u64, Option<String>>,
    quotes: HashMap<(u64, u32), DepthQuote>,
}

impl ObligationsService {
    #[must_use]
    pub fn new(deps: ObligationsDeps) -> Self {
        Self {
            publisher: DemandPublisher::new(
                deps.store.clone(),
                deps.demand,
                deps.catalog.clone(),
                deps.clock.clone(),
            ),
            store: deps.store,
            clock: deps.clock,
            depth: deps.depth,
            assets: deps.assets,
            catalog: deps.catalog,
            stock: deps.stock,
            imports_enabled: deps.imports_enabled,
            reminders_enabled: deps.reminders_enabled,
        }
    }

    async fn type_name(
        &self,
        cache: &mut Lookups,
        type_id: TypeId,
    ) -> Result<Option<String>, ObligationError> {
        if let Some(known) = cache.types.get(&type_id.get()) {
            return Ok(known.clone());
        }
        let name = self.catalog.item_name(type_id).await.map_err(unavailable)?;
        cache.types.insert(type_id.get(), name.clone());
        Ok(name)
    }

    async fn place(
        &self,
        cache: &mut Lookups,
        id: Option<u64>,
    ) -> Result<Option<PlaceView>, ObligationError> {
        let Some(id) = id else { return Ok(None) };
        if let std::collections::hash_map::Entry::Vacant(slot) = cache.places.entry(id) {
            let label = self
                .catalog
                .station(id)
                .await
                .map_err(unavailable)?
                .map(|s| s.name);
            slot.insert(label);
        }
        Ok(Some(PlaceView {
            id: id.to_string(),
            label: cache.places.get(&id).cloned().flatten(),
        }))
    }

    async fn quote(
        &self,
        cache: &mut Lookups,
        location: u64,
        type_id: TypeId,
    ) -> Result<DepthQuote, ObligationError> {
        let key = (location, type_id.get());
        if let Some(q) = cache.quotes.get(&key) {
            return Ok(q.clone());
        }
        let q = self
            .depth
            .depth(location, type_id)
            .await
            .map_err(unavailable)?;
        cache.quotes.insert(key, q.clone());
        Ok(q)
    }

    async fn appraisal(
        &self,
        cache: &mut Lookups,
        o: &Obligation,
        location: u64,
    ) -> Result<AppraisalView, ObligationError> {
        let mut lines = Vec::with_capacity(o.items.len());
        for item in combined_stacks(&o.items)? {
            let quote = self.quote(cache, location, item.type_id).await?;
            lines.push((
                LineInput {
                    type_id: item.type_id,
                    quantity: item.quantity,
                    side: item.side,
                    kind: item.kind,
                },
                quote,
            ));
        }
        let Appraisal {
            lines,
            receive_liquidation,
            give_replacement,
            isk_in,
            isk_out,
            complete,
            net_estimate,
        } = appraise(&lines, o.isk_in, o.isk_out);
        let mut views = Vec::with_capacity(lines.len());
        for l in lines {
            views.push(AppraisalLineView {
                type_id: l.type_id.get(),
                type_name: self.type_name(cache, l.type_id).await?,
                quantity: l.quantity,
                side: l.side.as_str(),
                basis: match l.basis {
                    Basis::Bid => "bid",
                    Basis::Ask => "ask",
                },
                status: line_status(l.status),
                priced_quantity: l.priced_quantity,
                value: l.value,
                ladder_cut: l.ladder_cut,
                observed_at: l.observed_at,
            });
        }
        Ok(AppraisalView {
            lines: views,
            receive_liquidation,
            give_replacement,
            isk_in,
            isk_out,
            complete,
            net_estimate,
        })
    }

    /// What the character's stock could hand over of the items the other side asks for.
    async fn stock_checks(
        &self,
        cache: &mut Lookups,
        w: &WorkspaceId,
        o: &Obligation,
    ) -> Result<Vec<StockCheckView>, ObligationError> {
        let (Some(character), Some(start)) = (o.character_id, o.start_location_id) else {
            return Ok(Vec::new());
        };
        if o.origin != Origin::Esi
            || o.role == Some(Role::Issuer)
            || o.items_state != ItemsState::Known
        {
            return Ok(Vec::new());
        }
        let mut checks = Vec::new();
        for item in combined_stacks(&o.items)?
            .into_iter()
            .filter(|i| i.side == Side::Give && i.kind == ItemKind::Stack)
        {
            let available = match &self.stock {
                None => None,
                Some(stock) => stock
                    .available(
                        w,
                        GroupKey {
                            source: StockSource::Character(character),
                            location_id: start,
                            type_id: item.type_id,
                        },
                    )
                    .await
                    .ok()
                    .map(|a| a.available),
            };
            checks.push(StockCheckView {
                type_id: item.type_id.get(),
                type_name: self.type_name(cache, item.type_id).await?,
                needed: item.quantity,
                available,
            });
        }
        Ok(checks)
    }

    async fn reconciliation(
        &self,
        w: &WorkspaceId,
        o: &Obligation,
    ) -> Result<&'static str, ObligationError> {
        let Some(character) = o.character_id else {
            return Ok("not_required");
        };
        if o.status != Status::Finished || o.kind != ContractKind::ItemExchange {
            return Ok("not_required");
        }
        if o.acknowledged_version == Some(o.version) {
            return Ok("acknowledged");
        }
        let observed = match &self.assets {
            None => None,
            Some(assets) => assets.latest(w, character).await.map_err(unavailable)?,
        };
        let settled_at = o.completed_at.unwrap_or(o.updated_at);
        Ok(match observed {
            None => "no_asset_data",
            Some(at) if at < settled_at => "awaiting_assets",
            Some(_) => "needs_review",
        })
    }

    async fn view(
        &self,
        cache: &mut Lookups,
        w: &WorkspaceId,
        o: &Obligation,
        now: UnixMillis,
    ) -> Result<ObligationView, ObligationError> {
        let the_phase = phase(o.status, o.deadline_at, now);
        let live = matches!(the_phase, Phase::Open | Phase::InProgress | Phase::Overdue);
        let (appraisal, appraisal_note) = match o.items_state {
            ItemsState::Hidden => (None, Some("hidden")),
            ItemsState::Sealed => (None, Some("sealed")),
            ItemsState::Pending => (None, Some("pending")),
            ItemsState::None => (None, Some("none")),
            ItemsState::Known if !live => (None, Some("not_open")),
            ItemsState::Known => match o.start_location_id {
                None => (None, Some("none")),
                Some(location) => (Some(self.appraisal(cache, o, location).await?), None),
            },
        };
        let stock = if live {
            self.stock_checks(cache, w, o).await?
        } else {
            Vec::new()
        };
        let mut items = Vec::with_capacity(o.items.len());
        for i in &o.items {
            items.push(ObligationItemView {
                type_id: i.type_id.get(),
                type_name: self.type_name(cache, i.type_id).await?,
                quantity: i.quantity,
                side: i.side.as_str(),
                kind: i.kind.as_str(),
            });
        }
        Ok(ObligationView {
            id: o.id.clone(),
            origin: match o.origin {
                Origin::Esi => "esi",
                Origin::Manual => "manual",
            },
            kind: match o.kind {
                ContractKind::ItemExchange => "item_exchange",
                ContractKind::Courier => "courier",
            },
            role: o.role.map(role_str),
            phase: phase_str(the_phase),
            title: o.title.clone(),
            character_id: o.character_id.map(|c| c.get().to_string()),
            contract_id: o.contract_id.map(|c| c.to_string()),
            start: self.place(cache, o.start_location_id).await?,
            end: self.place(cache, o.end_location_id).await?,
            isk_in: o.isk_in,
            isk_out: o.isk_out,
            collateral: o.collateral,
            volume_micro_m3: o.volume_micro_m3,
            deadline_at: o.deadline_at,
            issued_at: o.issued_at,
            accepted_at: o.accepted_at,
            completed_at: o.completed_at,
            items_state: items_state_str(o.items_state),
            items,
            appraisal,
            appraisal_note,
            stock,
            evidence: o
                .evidence
                .iter()
                .map(|e| EvidenceView {
                    kind: match e.kind {
                        EvidenceKind::Accepted => "accepted",
                        EvidenceKind::Completed => "completed",
                    },
                    actor_id: e.actor_id.to_string(),
                    at: e.at,
                    first_seen_at: e.first_seen_at,
                })
                .collect(),
            evidence_conflict: o.evidence_conflict,
            vanished: o.vanished,
            reconciliation: self.reconciliation(w, o).await?,
            version: o.version,
            updated_at: o.updated_at,
        })
    }

    /// Volume the character is on the hook to move: couriers it accepted and has not settled,
    /// plus manual couriers still open. An offer nobody accepted commits nothing.
    fn committed_volume(obligations: &[Obligation], now: UnixMillis) -> u64 {
        obligations
            .iter()
            .filter(|o| o.kind == ContractKind::Courier)
            .filter(|o| {
                let live = matches!(
                    phase(o.status, o.deadline_at, now),
                    Phase::Open | Phase::InProgress | Phase::Overdue
                );
                match o.origin {
                    Origin::Manual => live,
                    Origin::Esi => o.status == Status::InProgress && o.role != Some(Role::Issuer),
                }
            })
            .filter_map(|o| o.volume_micro_m3)
            .fold(0_u64, u64::saturating_add)
    }

    async fn validate(
        &self,
        w: &WorkspaceId,
        request: ManualRequest,
        now: UnixMillis,
    ) -> Result<NewManual, ObligationError> {
        let kind = match request.kind.as_str() {
            "item_exchange" => ContractKind::ItemExchange,
            "courier" => ContractKind::Courier,
            _ => return Err(ObligationError::Invalid("Choose item exchange or courier.")),
        };
        let title = request.title.trim().to_owned();
        if title.is_empty() || title.chars().count() > MAX_TITLE {
            return Err(ObligationError::Invalid(
                "The title must be 1 to 80 characters.",
            ));
        }
        let isk_in = isk(
            &request.isk_in,
            "Enter the ISK you receive as a plain number.",
        )?;
        let isk_out = isk(&request.isk_out, "Enter the ISK you pay as a plain number.")?;
        let collateral = isk(
            &request.collateral,
            "Enter the collateral as a plain number.",
        )?;
        if let Some(at) = request.expires_at {
            if at <= now {
                return Err(ObligationError::Invalid(
                    "The deadline must be in the future.",
                ));
            }
        }
        for place in [request.start_location_id, request.end_location_id]
            .into_iter()
            .flatten()
        {
            if place == 0 || i64::try_from(place).is_err() {
                return Err(ObligationError::Invalid("That location id is not valid."));
            }
        }
        let (volume_micro_m3, items) = match kind {
            ContractKind::Courier => {
                if !request.items.is_empty() {
                    return Err(ObligationError::Invalid(
                        "A courier package is sealed: do not list items.",
                    ));
                }
                let text = request
                    .volume_m3
                    .as_deref()
                    .ok_or(ObligationError::Invalid(
                        "A courier needs its volume in m³.",
                    ))?;
                (Some(volume(text)?), Vec::new())
            }
            ContractKind::ItemExchange => {
                if request.start_location_id.is_none() {
                    return Err(ObligationError::Invalid(
                        "An item exchange needs the station where it is made.",
                    ));
                }
                (None, self.validate_items(&request.items).await?)
            }
        };
        if self.store.count_manual(w).await.map_err(map)? >= MAX_MANUAL {
            return Err(ObligationError::Invalid(
                "You have reached the limit of manual entries. Delete some first.",
            ));
        }
        Ok(NewManual {
            kind,
            title,
            start_location_id: request.start_location_id,
            end_location_id: request.end_location_id,
            isk_in,
            isk_out,
            collateral,
            volume_micro_m3,
            expires_at: request.expires_at,
            items,
        })
    }

    async fn validate_items(
        &self,
        items: &[ManualItemRequest],
    ) -> Result<Vec<NewItem>, ObligationError> {
        if items.is_empty() || items.len() > MAX_ITEMS {
            return Err(ObligationError::Invalid("List 1 to 100 items."));
        }
        let mut known: HashMap<u32, bool> = HashMap::new();
        let mut out = Vec::with_capacity(items.len());
        for item in items {
            if item.quantity == 0 || item.quantity > MAX_QUANTITY {
                return Err(ObligationError::Invalid(
                    "Each quantity must be at least 1.",
                ));
            }
            let exists = match known.get(&item.type_id) {
                Some(e) => *e,
                None => {
                    let e = self
                        .catalog
                        .item_name(TypeId::new(item.type_id))
                        .await
                        .map_err(unavailable)?
                        .is_some();
                    known.insert(item.type_id, e);
                    e
                }
            };
            if !exists {
                return Err(ObligationError::Invalid(
                    "Unknown item. Pick it from the list.",
                ));
            }
            out.push(NewItem {
                type_id: TypeId::new(item.type_id),
                quantity: item.quantity,
                side: if item.give { Side::Give } else { Side::Receive },
                kind: ItemKind::Stack,
            });
        }
        Ok(out)
    }

    /// Demand is derived data: a failure to publish it must not undo what the player did.
    async fn refresh_demand(&self, w: &WorkspaceId) {
        if let Err(e) = self.publisher.refresh(w).await {
            tracing::warn!(error = %e, "contracts market demand refresh failed");
        }
    }
}

impl ObligationsConsole for ObligationsService {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<ObligationsOverview, ObligationError>> {
        Box::pin(async move {
            let now = self.clock.now();
            let obligations = self.store.list(w).await.map_err(map)?;
            let sources = self.store.sources(w).await.map_err(map)?;
            let mut cache = Lookups::default();
            let mut views = Vec::with_capacity(obligations.len());
            for o in &obligations {
                views.push(self.view(&mut cache, w, o, now).await?);
            }
            Ok(ObligationsOverview {
                obligations: views,
                sources: sources
                    .into_iter()
                    .map(|s| ContractSourceView {
                        character_id: s.character_id.get().to_string(),
                        committed_at: s.committed_at,
                        observed_at: s.observed_at,
                        skipped_invalid: s.skipped_invalid,
                        skipped_other: s.skipped_other,
                    })
                    .collect(),
                imports_enabled: self.imports_enabled,
                reminders_enabled: self.reminders_enabled,
                committed_volume_micro_m3: Self::committed_volume(&obligations, now),
            })
        })
    }

    fn add_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: ManualRequest,
    ) -> BoxFuture<'a, Result<ObligationView, ObligationError>> {
        Box::pin(async move {
            let now = self.clock.now();
            let manual = self.validate(w, request, now).await?;
            let id = self
                .store
                .insert_manual(w, &manual, AUTHOR, now)
                .await
                .map_err(map)?;
            self.refresh_demand(w).await;
            let stored = self
                .store
                .get(w, &id)
                .await
                .map_err(map)?
                .ok_or(ObligationError::Unavailable)?;
            let mut cache = Lookups::default();
            self.view(&mut cache, w, &stored, now).await
        })
    }

    fn set_manual_status<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        status: ManualStatus,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>> {
        Box::pin(async move {
            let status = match status {
                ManualStatus::Open => Status::Outstanding,
                ManualStatus::Done => Status::Finished,
                ManualStatus::Cancelled => Status::Closed,
            };
            self.store
                .set_manual_status(w, id, status, expected_version, self.clock.now())
                .await
                .map_err(map)?;
            self.refresh_demand(w).await;
            Ok(())
        })
    }

    fn delete_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>> {
        Box::pin(async move {
            self.store
                .delete_manual(w, id, expected_version)
                .await
                .map_err(map)?;
            self.refresh_demand(w).await;
            Ok(())
        })
    }

    fn acknowledge<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>> {
        Box::pin(async move {
            self.store
                .acknowledge(w, id, expected_version, AUTHOR, self.clock.now())
                .await
                .map_err(map)
        })
    }
}
