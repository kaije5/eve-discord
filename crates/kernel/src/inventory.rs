//! Ports and shared types for stock (P03). The `inventory` module decides whether a unit is
//! available; other modules reach it only through these types.

use futures_util::future::BoxFuture;

use crate::{EveCharacterId, IdError, PortError, TypeId, WorkspaceId};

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
