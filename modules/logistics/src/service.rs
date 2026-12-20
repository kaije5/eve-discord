//! The trip service: the one place that decides what a trip may do. The web API and Discord
//! both call it, so both show one state. Stock is reached only through kernel ports.

use std::collections::BTreeMap;
use std::hash::{DefaultHasher, Hash, Hasher};
use std::sync::Arc;
use std::time::Duration;

use kernel::{
    CatalogLookup, Clock, CustodyEvent, DiscordWorkspaces, ExitReport, ExitView, HoldSpec,
    HoldView, InventoryReservations, Leg, LineView, NewTrip, StockConsole, TripEdit, TripError,
    TripSummary, TripView, TypeId, TypeVolumes, WorkspaceId,
};
use sqlx::PgConnection;

use crate::rules::{self, LineState};
use crate::store::{self, EventRow, HoldRow, LineRow, TripRow};
use crate::TripStore;

pub(crate) const MAX_TRIPS: u64 = 200;
pub(crate) const MAX_HOLDS: u64 = 20;
pub(crate) const MAX_ACCEPTED_TYPES: usize = 50;
const MAX_TEXT: usize = 80;

/// Behaviour switches and limits of one deployment.
#[derive(Debug, Clone, Copy)]
pub struct TripSettings {
    /// How old a manual exit report may be before a wormhole route needs a new one.
    pub exit_stale_after: Duration,
    /// When false no trip, line or allocation is created; reading, collecting, delivering,
    /// resolving custody and cancelling still work.
    pub dispatch_enabled: bool,
}

pub struct TripService {
    pub(crate) store: TripStore,
    pub(crate) reservations: Arc<dyn InventoryReservations>,
    pub(crate) volumes: Arc<dyn TypeVolumes>,
    pub(crate) catalog: Arc<dyn CatalogLookup>,
    pub(crate) stock: Arc<dyn StockConsole>,
    pub(crate) clock: Arc<dyn Clock>,
    pub(crate) settings: TripSettings,
    stock_locks: [tokio::sync::Mutex<()>; 64],
    pub(crate) discord: Option<Arc<dyn DiscordWorkspaces>>,
}

/// Trimmed, 1 to 80 characters, no control characters.
pub(crate) fn clean(text: &str) -> Result<String, TripError> {
    let trimmed = text.trim();
    let ok = (1..=MAX_TEXT).contains(&trimmed.chars().count())
        && trimmed.chars().all(|c| !c.is_control());
    if ok {
        Ok(trimmed.to_owned())
    } else {
        Err(TripError::Invalid(
            "Use 1 to 80 characters without line breaks.",
        ))
    }
}

/// A 32-character lowercase hex id that sorts in creation order within a process: 12 hex digits
/// of milliseconds, 8 of a counter that breaks ties inside one millisecond, 12 random. PostgreSQL
/// has no insertion-order column to fall back on (SQLite had `rowid`), so holds and lines are
/// listed by id. Ids from several processes order by time and are unique either way.
pub(crate) fn new_id() -> String {
    static LAST: std::sync::Mutex<(u64, u32)> = std::sync::Mutex::new((0, 0));
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |d| u64::try_from(d.as_millis()).unwrap_or(u64::MAX))
        & 0xffff_ffff_ffff;
    let (ms, counter) = {
        // A poisoned lock only means another thread panicked after storing a valid pair.
        let mut last = LAST
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        *last = if now > last.0 {
            (now, 0)
        } else {
            (last.0, last.1.wrapping_add(1))
        };
        *last
    };
    let random = uuid::Uuid::new_v4().simple().to_string();
    format!("{ms:012x}{counter:08x}{}", &random[..12])
}

pub(crate) fn line_state(l: &LineRow) -> LineState {
    LineState {
        leg: l.leg,
        quantity: l.quantity,
        allocated: l.reservation_id.is_some() || l.leg == Leg::Return,
        collected: l.collected,
        delivered: l.delivered,
        returned: l.returned,
        lost: l.lost,
    }
}

/// Everything about one trip, read in one transaction.
pub(crate) struct Record {
    pub trip: TripRow,
    pub holds: Vec<HoldRow>,
    pub lines: Vec<LineRow>,
    pub events: Vec<EventRow>,
}

pub(crate) async fn record(
    conn: &mut PgConnection,
    w: &WorkspaceId,
    id: &str,
) -> Result<Record, TripError> {
    Ok(Record {
        trip: store::trip_row(conn, w, id).await?,
        holds: store::holds(conn, w, id).await?,
        lines: store::lines(conn, w, id).await?,
        events: store::events(conn, w, id).await?,
    })
}

impl TripService {
    #[allow(clippy::too_many_arguments)]
    #[must_use]
    pub fn new(
        store: TripStore,
        reservations: Arc<dyn InventoryReservations>,
        volumes: Arc<dyn TypeVolumes>,
        catalog: Arc<dyn CatalogLookup>,
        stock: Arc<dyn StockConsole>,
        clock: Arc<dyn Clock>,
        settings: TripSettings,
    ) -> Self {
        Self {
            store,
            reservations,
            volumes,
            catalog,
            stock,
            clock,
            settings,
            stock_locks: std::array::from_fn(|_| tokio::sync::Mutex::new(())),
            discord: None,
        }
    }

    /// Serialize stock mutations for a workspace in this process, without holding a database
    /// transaction across inventory calls. A fixed number of locks bounds memory use. This only
    /// saves work: correctness across processes rests on the trip row lock (`bump`), the
    /// conditional line updates and the reservation's idempotency key.
    pub(crate) async fn lock_stock(
        &self,
        workspace: &WorkspaceId,
    ) -> tokio::sync::MutexGuard<'_, ()> {
        let mut hash = DefaultHasher::new();
        workspace.as_str().hash(&mut hash);
        self.stock_locks[(hash.finish() % 64) as usize].lock().await
    }

    /// Lets Discord find a user's workspace. Without it Discord users have no trips.
    #[must_use]
    pub fn with_discord(mut self, discord: Arc<dyn DiscordWorkspaces>) -> Self {
        self.discord = Some(discord);
        self
    }

    pub(crate) fn require_dispatch(&self) -> Result<(), TripError> {
        if self.settings.dispatch_enabled {
            Ok(())
        } else {
            Err(TripError::Paused)
        }
    }

    pub(crate) async fn view(&self, rec: Record) -> TripView {
        let now = self.clock.now();
        let states: Vec<LineState> = rec.lines.iter().map(line_state).collect();
        let mut names: BTreeMap<u32, Option<String>> = BTreeMap::new();
        for line in &rec.lines {
            if let std::collections::btree_map::Entry::Vacant(slot) =
                names.entry(line.type_id.get())
            {
                slot.insert(self.catalog.item_name(line.type_id).await.ok().flatten());
            }
        }
        let volume_of = |l: &LineRow| l.quantity.saturating_mul(l.unit_volume_micro_m3);
        let holds = rec
            .holds
            .iter()
            .map(|h| {
                let used = |leg: Leg| {
                    rec.lines
                        .iter()
                        .filter(|l| l.hold_id == h.id && l.leg == leg)
                        .map(volume_of)
                        .fold(0u64, u64::saturating_add)
                };
                HoldView {
                    id: h.id.clone(),
                    name: h.name.clone(),
                    capacity_micro_m3: h.capacity_micro_m3,
                    accepted: h.accepted.clone(),
                    used_outbound_micro_m3: used(Leg::Outbound),
                    used_return_micro_m3: used(Leg::Return),
                }
            })
            .collect();
        let lines = rec
            .lines
            .iter()
            .map(|l| LineView {
                id: l.id.clone(),
                leg: l.leg,
                type_id: l.type_id,
                type_name: names.get(&l.type_id.get()).cloned().flatten(),
                quantity: l.quantity,
                hold_id: l.hold_id.clone(),
                loaded_volume_micro_m3: volume_of(l),
                source: l.source,
                requirement_ref: l.requirement_ref.clone(),
                value_limit_hundredths: l.value_limit_hundredths,
                allocated: line_state(l).allocated,
                collected: l.collected,
                delivered: l.delivered,
                returned: l.returned,
                lost: l.lost,
            })
            .collect();
        let history = rec
            .events
            .iter()
            .map(|e| CustodyEvent {
                at: e.at,
                kind: e.kind,
                type_id: e.type_id,
                quantity: e.quantity,
                total_after: e.total_after,
                channel: e.channel,
            })
            .collect();
        let exit = rec.trip.exit.as_ref().map(|(label, kind, at)| ExitView {
            label: label.clone(),
            kind: *kind,
            reported_at: *at,
            state: rules::exit_state(*at, now, self.settings.exit_stale_after),
        });
        TripView {
            id: rec.trip.id.clone(),
            name: rec.trip.name.clone(),
            version: rec.trip.version,
            phase: rules::trip_phase(rec.trip.cancelled_at.is_some(), &states),
            custody_open: rules::custody_open(&states),
            origin_label: rec.trip.origin_label.clone(),
            destination_label: rec.trip.destination_label.clone(),
            outbound: rec.trip.outbound,
            inbound: rec.trip.inbound,
            exit,
            holds,
            lines,
            history,
            dispatch_enabled: self.settings.dispatch_enabled,
        }
    }

    /// Reads one trip in one transaction.
    pub async fn get(&self, w: &WorkspaceId, trip: &str) -> Result<TripView, TripError> {
        let mut tx = store::read_tx(self.store.db()).await?;
        let rec = record(&mut tx, w, trip).await?;
        drop(tx);
        Ok(self.view(rec).await)
    }

    pub async fn list(&self, w: &WorkspaceId) -> Result<Vec<TripSummary>, TripError> {
        let mut tx = store::read_tx(self.store.db()).await?;
        let trips = store::trip_rows(&mut tx, w).await?;
        let lines = store::all_lines(&mut tx, w).await?;
        drop(tx);
        Ok(trips
            .into_iter()
            .map(|t| {
                let mine: Vec<&LineRow> = lines.iter().filter(|l| l.trip_id == t.id).collect();
                let states: Vec<LineState> = mine.iter().map(|l| line_state(l)).collect();
                TripSummary {
                    id: t.id.clone(),
                    name: t.name.clone(),
                    version: t.version,
                    phase: rules::trip_phase(t.cancelled_at.is_some(), &states),
                    custody_open: rules::custody_open(&states),
                    updated_at: t.updated_at,
                    to_collect: if t.cancelled_at.is_some() {
                        0
                    } else {
                        mine.iter().map(|l| l.quantity - l.collected).sum()
                    },
                    in_custody: mine
                        .iter()
                        .map(|l| l.collected - l.delivered - l.returned - l.lost)
                        .sum(),
                }
            })
            .collect())
    }

    pub async fn create(&self, w: &WorkspaceId, new: NewTrip) -> Result<TripView, TripError> {
        self.require_dispatch()?;
        let (name, origin, destination) = (
            clean(&new.name)?,
            clean(&new.origin_label)?,
            clean(&new.destination_label)?,
        );
        let id = new_id();
        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        // Count and insert under the workspace lock, or two creates could both pass the limit.
        if !store::lock_workspace(&mut tx, w).await? {
            return Err(TripError::NotFound);
        }
        if store::count_open_trips(&mut tx, w).await? >= MAX_TRIPS {
            return Err(TripError::Blocked(
                "Too many open trips. Finish or cancel one first.",
            ));
        }
        store::insert_trip(&mut tx, w, &id, &name, &origin, &destination, now).await?;
        let rec = record(&mut tx, w, &id).await?;
        tx.commit().await.map_err(store::storage)?;
        Ok(self.view(rec).await)
    }

    pub async fn edit(
        &self,
        w: &WorkspaceId,
        trip: &str,
        version: u64,
        edit: TripEdit,
    ) -> Result<TripView, TripError> {
        let (name, origin, destination) = (
            clean(&edit.name)?,
            clean(&edit.origin_label)?,
            clean(&edit.destination_label)?,
        );
        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        store::bump(&mut tx, w, trip, version, now).await?;
        store::update_header(&mut tx, w, trip, &edit, &name, &origin, &destination).await?;
        let rec = record(&mut tx, w, trip).await?;
        tx.commit().await.map_err(store::storage)?;
        Ok(self.view(rec).await)
    }

    pub async fn add_hold(
        &self,
        w: &WorkspaceId,
        trip: &str,
        version: u64,
        hold: HoldSpec,
    ) -> Result<TripView, TripError> {
        let name = clean(&hold.name)?;
        if hold.capacity_micro_m3 == 0 || store::int(hold.capacity_micro_m3).is_err() {
            return Err(TripError::Invalid("Capacity must be more than zero."));
        }
        let accepted: Option<Vec<TypeId>> = hold.accepted.map(|mut list| {
            list.sort();
            list.dedup();
            list
        });
        if accepted
            .as_ref()
            .is_some_and(|l| l.len() > MAX_ACCEPTED_TYPES)
        {
            return Err(TripError::Invalid("A hold can list at most 50 item types."));
        }
        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        store::bump(&mut tx, w, trip, version, now).await?;
        if store::count_holds(&mut tx, trip).await? >= MAX_HOLDS {
            return Err(TripError::Blocked("Too many holds on this trip."));
        }
        store::insert_hold(
            &mut tx,
            w,
            trip,
            &new_id(),
            &name,
            hold.capacity_micro_m3,
            accepted.as_deref(),
        )
        .await?;
        let rec = record(&mut tx, w, trip).await?;
        tx.commit().await.map_err(store::storage)?;
        Ok(self.view(rec).await)
    }

    pub async fn remove_hold(
        &self,
        w: &WorkspaceId,
        trip: &str,
        version: u64,
        hold: &str,
    ) -> Result<TripView, TripError> {
        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        store::bump(&mut tx, w, trip, version, now).await?;
        let in_use = store::lines(&mut tx, w, trip)
            .await?
            .iter()
            .any(|l| l.hold_id == hold);
        if in_use {
            return Err(TripError::Blocked(
                "Remove the lines in this hold before removing it.",
            ));
        }
        if !store::delete_hold(&mut tx, w, trip, hold).await? {
            return Err(TripError::NotFound);
        }
        let rec = record(&mut tx, w, trip).await?;
        tx.commit().await.map_err(store::storage)?;
        Ok(self.view(rec).await)
    }

    /// Sets the exit report, or confirms it again. The report time is now.
    pub async fn report_exit(
        &self,
        w: &WorkspaceId,
        trip: &str,
        version: u64,
        exit: ExitReport,
    ) -> Result<TripView, TripError> {
        let label = clean(&exit.label)?;
        let now = self.clock.now();
        let mut tx = self.store.db().begin().await.map_err(store::storage)?;
        store::bump(&mut tx, w, trip, version, now).await?;
        store::set_exit(&mut tx, w, trip, &label, exit.kind, now).await?;
        let rec = record(&mut tx, w, trip).await?;
        tx.commit().await.map_err(store::storage)?;
        Ok(self.view(rec).await)
    }
}
