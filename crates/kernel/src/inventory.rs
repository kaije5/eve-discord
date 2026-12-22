//! Ports and shared types for stock (P03). The `inventory` module decides whether a unit is
//! available; other modules reach it only through these types.

use std::collections::HashMap;

use futures_util::future::BoxFuture;

use crate::{EveCharacterId, IdError, PortError, TypeId, UnixMillis, WorkspaceId};

/// A volume in micro cubic metres (1 m³ = 1_000_000), so SDE volumes stay exact integers.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct Volume(pub u64);

impl Volume {
    /// The volume of `quantity` units; `None` on overflow.
    #[must_use]
    pub fn checked_mul(self, quantity: u64) -> Option<Volume> {
        self.0.checked_mul(quantity).map(Volume)
    }
}

/// Static item volumes from the SDE. Never calls ESI.
pub trait TypeVolumes: Send + Sync {
    /// `None` when the type is unknown or the SDE carries no volume for it: unknown stays unknown.
    fn volume(&self, type_id: TypeId) -> BoxFuture<'_, Result<Option<Volume>, PortError>>;
}

/// Static SDE categories of item types (ship, module, charge, blueprint, ...). Never calls ESI.
pub trait TypeCategories: Send + Sync {
    /// The SDE category id of each type asked for. A type that is unknown, unpublished or has no
    /// category is absent from the map: unknown stays unknown, and callers must not guess.
    fn categories<'a>(
        &'a self,
        type_ids: &'a [TypeId],
    ) -> BoxFuture<'a, Result<HashMap<TypeId, u32>, PortError>>;
}

/// Where a quantity was observed from. Manual entries are a source of their own and are never
/// merged with a character's synced assets.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum StockSource {
    Character(EveCharacterId),
    Manual,
}

/// One stack group: a source, the root location (station, structure or system id; for manual
/// entries a private location id) and an item type.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub struct GroupKey {
    pub source: StockSource,
    pub location_id: u64,
    pub type_id: TypeId,
}

/// The random identifier of one reservation: 128 bits as 32 lowercase hex characters. It names a
/// row, it grants nothing; every use is authorized against the caller's workspace.
#[derive(Debug, Clone, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub struct ReservationId(String);

impl ReservationId {
    const LEN: usize = 32;

    #[must_use]
    pub fn as_str(&self) -> &str {
        &self.0
    }
}

impl std::str::FromStr for ReservationId {
    type Err = IdError;

    fn from_str(raw: &str) -> Result<Self, Self::Err> {
        let valid = raw.len() == Self::LEN
            && raw
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b));
        if valid {
            Ok(Self(raw.to_owned()))
        } else {
            Err(IdError::InvalidReservation)
        }
    }
}

impl std::fmt::Display for ReservationId {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(&self.0)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReservationState {
    Active,
    Released,
    Consumed,
}

/// A request to hold `quantity` units of one group. The same `idempotency_key` with the same
/// body returns the same reservation; with a different body it is a conflict.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ReserveRequest {
    pub idempotency_key: String,
    /// A caller-chosen reference (for example a trip line); opaque to inventory.
    pub owner_ref: String,
    pub group: GroupKey,
    pub quantity: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Reservation {
    pub id: ReservationId,
    pub group: GroupKey,
    pub quantity: u64,
    pub state: ReservationState,
}

/// The numbers behind "available" for one group. `eligible` is confirmed on-hand stock that can
/// be used; `deficit` is reserved quantity no longer represented in `eligible`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Availability {
    pub eligible: u64,
    pub reserved: u64,
    pub floor: u64,
    pub available: u64,
    pub deficit: u64,
}

/// A reservation failure. Text is safe to show.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum ReservationError {
    #[error("only {available} available")]
    Insufficient { available: u64 },
    #[error("new reservations are switched off")]
    Disabled,
    #[error("the request is not valid")]
    Invalid,
    #[error("reservation not found")]
    NotFound,
    #[error("the reservation was already released or consumed")]
    WrongState,
    #[error("that idempotency key was used for a different request")]
    Conflict,
    #[error("stock is unavailable")]
    Unavailable,
}

/// What later modules call. Only inventory decides whether a unit is available (ADR 0030).
pub trait InventoryReservations: Send + Sync {
    fn available<'a>(
        &'a self,
        w: &'a WorkspaceId,
        group: GroupKey,
    ) -> BoxFuture<'a, Result<Availability, ReservationError>>;
    /// Atomic: of concurrent requests for the last units exactly the fitting ones succeed.
    fn reserve<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: ReserveRequest,
    ) -> BoxFuture<'a, Result<Reservation, ReservationError>>;
    /// Idempotent for a reservation already released; `WrongState` after consume.
    fn release<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>>;
    /// Idempotent for a reservation already consumed; `WrongState` after release.
    fn consume<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a ReservationId,
    ) -> BoxFuture<'a, Result<(), ReservationError>>;
}

// A port failure can also carry a category for logs; inventory maps it to `Unavailable`.
impl From<PortError> for ReservationError {
    fn from(_: PortError) -> Self {
        ReservationError::Unavailable
    }
}

/// What kind of place a stock line is at.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LocationClass {
    Station,
    SolarSystem,
    /// A structure or any place the static data cannot name; the id and a private alias remain.
    Other,
    /// An id the asset list pointed to but did not contain.
    Missing,
}

/// One row of the stock table: one source, one location, one item type.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StockLine {
    pub source: StockSource,
    pub location_id: u64,
    pub location_class: LocationClass,
    /// The private alias if there is one, else the NPC station name; `None` when unnamed.
    pub location_label: Option<String>,
    pub has_alias: bool,
    pub type_id: TypeId,
    pub type_name: Option<String>,
    pub eligible: u64,
    pub assembled: u64,
    pub fitted: u64,
    pub hold: u64,
    pub non_transferable: u64,
    pub unresolved: u64,
    pub reserved: u64,
    pub available: u64,
    pub deficit: u64,
    pub floor: u64,
    /// Change of `eligible` since the previous complete snapshot; `None` for manual stock and
    /// for a first snapshot.
    pub eligible_change: Option<i64>,
    /// Volume of the eligible units in micro cubic metres; `None` when the SDE has no volume.
    pub eligible_volume_micro_m3: Option<u64>,
}

/// When a character's assets were last read completely.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct SnapshotInfo {
    pub character_id: EveCharacterId,
    pub committed_at: UnixMillis,
    pub observed_at: Option<UnixMillis>,
    pub skipped_invalid: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ManualLine {
    pub stock_id: String,
    pub location_id: u64,
    pub location_label: Option<String>,
    pub type_id: TypeId,
    pub type_name: Option<String>,
    pub quantity: u64,
    pub author: String,
    pub updated_at: UnixMillis,
    pub version: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FloorLine {
    pub type_id: TypeId,
    pub type_name: Option<String>,
    pub quantity: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StockOverview {
    pub lines: Vec<StockLine>,
    pub snapshots: Vec<SnapshotInfo>,
    pub manual: Vec<ManualLine>,
    pub floors: Vec<FloorLine>,
    pub reservations_enabled: bool,
}

/// A stock console failure. `Invalid` text is safe to show.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum StockError {
    #[error("{0}")]
    Invalid(&'static str),
    #[error("not found")]
    NotFound,
    #[error("the entry changed or already exists")]
    Conflict,
    #[error("stock is unavailable")]
    Unavailable,
}

/// What the web layer calls. Every method takes the workspace of the signed-in session.
pub trait StockConsole: Send + Sync {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<StockOverview, StockError>>;
    fn add_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
        type_id: TypeId,
        quantity: u64,
    ) -> BoxFuture<'a, Result<ManualLine, StockError>>;
    fn update_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        stock_id: &'a str,
        quantity: u64,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<ManualLine, StockError>>;
    fn delete_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        stock_id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), StockError>>;
    fn set_alias<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
        alias: &'a str,
    ) -> BoxFuture<'a, Result<(), StockError>>;
    fn clear_alias<'a>(
        &'a self,
        w: &'a WorkspaceId,
        location_id: u64,
    ) -> BoxFuture<'a, Result<(), StockError>>;
    /// Zero clears the floor.
    fn set_floor<'a>(
        &'a self,
        w: &'a WorkspaceId,
        type_id: TypeId,
        quantity: u64,
    ) -> BoxFuture<'a, Result<(), StockError>>;
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn volume_multiplication_overflow_is_none() {
        assert_eq!(Volume(10_000).checked_mul(3), Some(Volume(30_000)));
        assert_eq!(Volume(u64::MAX).checked_mul(2), None);
    }

    #[test]
    fn reservation_id_accepts_32_lowercase_hex_only() {
        let ok = "0123456789abcdef0123456789abcdef";
        assert_eq!(ok.parse::<ReservationId>().unwrap().as_str(), ok);
        assert!("0123456789ABCDEF0123456789abcdef"
            .parse::<ReservationId>()
            .is_err());
        assert!("short".parse::<ReservationId>().is_err());
    }

    #[test]
    fn reservation_error_text_is_safe_to_show() {
        let shown = ReservationError::Insufficient { available: 4 }.to_string();
        assert!(shown.contains('4'));
        for e in [
            ReservationError::Disabled,
            ReservationError::Invalid,
            ReservationError::NotFound,
            ReservationError::WrongState,
            ReservationError::Conflict,
            ReservationError::Unavailable,
        ] {
            assert!(!e.to_string().is_empty());
        }
    }

    #[test]
    fn stock_source_orders_manual_after_characters() {
        let a = StockSource::Character(crate::EveCharacterId::new(5));
        assert!(a < StockSource::Manual);
    }
}
