//! Ports and shared types for Planetary Industry colonies (P06, ADR 0035). The `colonies` module
//! owns the layouts, forecasts and pickups; other modules and the web layer see only these types.
//!
//! Nothing here can be reserved or counted as stock: a forecast is an estimate. Goods enter stock
//! only through inventory, after a confirmed pickup shows up in an asset sync or is typed in.

use futures_util::future::BoxFuture;

use crate::{EveCharacterId, TypeId, UnixMillis, WorkspaceId};

/// How a number is known. `Assumed` values are derived from observations with stated assumptions
/// (constant yield, no storage limit); only `Observed` values were read from ESI.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Basis {
    Observed,
    Assumed,
    Unknown,
}

/// A quantity and how it is known. `Unknown` carries no amount: unknown is not zero.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Quantity {
    pub amount: Option<u64>,
    pub basis: Basis,
}

impl Quantity {
    #[must_use]
    pub const fn observed(amount: u64) -> Self {
        Self {
            amount: Some(amount),
            basis: Basis::Observed,
        }
    }

    #[must_use]
    pub const fn assumed(amount: u64) -> Self {
        Self {
            amount: Some(amount),
            basis: Basis::Assumed,
        }
    }

    #[must_use]
    pub const fn unknown() -> Self {
        Self {
            amount: None,
            basis: Basis::Unknown,
        }
    }
}

/// What a colony needs the pilot to know. A set: several can hold at once.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord)]
pub enum ColonyFlag {
    /// An extractor with no route out: its output goes nowhere.
    UnroutedExtractor,
    /// A recipe input with no route into the factory.
    MissingInput(TypeId),
    /// A factory whose recipe is not in the static data: nothing is forecast for it.
    UnknownRecipe,
    /// Storage contents were not observed, or capacity is not modeled.
    StorageUncertain,
    /// The layout is older than the staleness limit.
    StaleLayout,
    /// The extractor's program has ended.
    ExtractorExpired,
}

/// Where an expected quantity comes from.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ExpectedKind {
    Extraction,
    Production,
}

/// A forecast. It has no reservation handle on purpose: only inventory decides what is available,
/// and a forecast is never in inventory.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ExpectedLine {
    pub character: EveCharacterId,
    pub planet_id: u64,
    pub pin_id: u64,
    pub type_id: TypeId,
    pub kind: ExpectedKind,
    /// Always `Assumed`.
    pub quantity: Quantity,
    /// The forecast is valid until here (an extractor's expiry), if bounded.
    pub until: Option<UnixMillis>,
    /// When the layout it was derived from was read.
    pub observed_at: UnixMillis,
}

/// A pickup the pilot confirmed. The only colony quantity other modules may treat as moved.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct CollectedMovement {
    pub pickup_id: String,
    pub character: EveCharacterId,
    pub planet_id: u64,
    pub type_id: TypeId,
    pub quantity: u64,
    pub confirmed_at: UnixMillis,
}

/// Read-only forecasts for planning (P08). Never allocatable.
pub trait ExpectedProduction: Send + Sync {
    fn expected<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<ExpectedLine>, ColonyError>>;
}

/// Read-only confirmed pickups for planning and reconciliation.
pub trait CollectedMovements: Send + Sync {
    fn collected<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Vec<CollectedMovement>, ColonyError>>;
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PickupState {
    Proposed,
    Confirmed,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PickupView {
    pub pickup_id: String,
    pub character: EveCharacterId,
    pub planet_id: u64,
    pub type_id: TypeId,
    /// What was proposed, from a forecast or an observation.
    pub proposed: Quantity,
    /// What the pilot reported collecting; `None` until confirmed.
    pub collected: Option<u64>,
    pub state: PickupState,
    pub proposed_at: UnixMillis,
    pub confirmed_at: Option<UnixMillis>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PinView {
    pub pin_id: u64,
    pub type_id: TypeId,
    pub expiry: Option<UnixMillis>,
    /// Observed contents; `None` when ESI reported none for this pin.
    pub contents: Option<Vec<(TypeId, u64)>>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ColonyView {
    pub character: EveCharacterId,
    pub planet_id: u64,
    pub planet_type: String,
    pub last_update: UnixMillis,
    pub observed_at: UnixMillis,
    pub pins: Vec<PinView>,
    pub flags: Vec<ColonyFlag>,
    pub expected: Vec<ExpectedLine>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ColoniesOverview {
    pub colonies: Vec<ColonyView>,
    pub pickups: Vec<PickupView>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum ColonyError {
    #[error("not found")]
    NotFound,
    #[error("the request is not valid")]
    Invalid,
    #[error("the pickup is in a state that does not allow this")]
    WrongState,
    #[error("the request conflicts with an earlier one")]
    Conflict,
    #[error("colonies are switched off")]
    Disabled,
    #[error("colonies are unavailable")]
    Unavailable,
}

/// What the web layer calls. Every method takes the workspace of the signed-in session.
pub trait ColoniesConsole: Send + Sync {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<ColoniesOverview, ColonyError>>;
    /// Records a pickup proposal no larger than the current forecast and observation allow.
    fn propose_pickup<'a>(
        &'a self,
        w: &'a WorkspaceId,
        character: EveCharacterId,
        planet_id: u64,
        type_id: TypeId,
        quantity: u64,
    ) -> BoxFuture<'a, Result<PickupView, ColonyError>>;
    /// Confirms collecting `collected` units. Repeating the same `key` returns the same pickup.
    fn confirm_pickup<'a>(
        &'a self,
        w: &'a WorkspaceId,
        pickup_id: &'a str,
        collected: u64,
        key: &'a str,
    ) -> BoxFuture<'a, Result<PickupView, ColonyError>>;
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unknown_quantity_has_no_amount() {
        assert_eq!(Quantity::unknown().amount, None);
        assert_ne!(Quantity::unknown(), Quantity::assumed(0));
    }

    #[test]
    fn constructors_carry_their_basis() {
        assert_eq!(Quantity::observed(5).basis, Basis::Observed);
        assert_eq!(Quantity::assumed(5).basis, Basis::Assumed);
    }

    #[test]
    fn error_text_is_safe_to_show() {
        for e in [
            ColonyError::NotFound,
            ColonyError::Invalid,
            ColonyError::WrongState,
            ColonyError::Conflict,
            ColonyError::Disabled,
            ColonyError::Unavailable,
        ] {
            assert!(!e.to_string().is_empty());
        }
    }
}
