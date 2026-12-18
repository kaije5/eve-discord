//! Types and the console port of the obligations module (P04, ADR 0031). The web layer reaches
//! the module only through [`ObligationsConsole`]. Discriminants are stable lowercase tokens
//! (`&'static str`), not Rust enums, because they are shown to the browser as they are.

use futures_util::future::BoxFuture;

use crate::{UnixMillis, WorkspaceId};

/// One item line of an obligation. `side` is `"give"` or `"receive"`; `kind` is `"stack"`,
/// `"singleton"` or `"blueprint_copy"`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ObligationItemView {
    pub type_id: u32,
    pub type_name: Option<String>,
    pub quantity: u64,
    pub side: &'static str,
    pub kind: &'static str,
}

/// One appraised line. `basis` is `"bid"` or `"ask"`. `status` is `priced`, `partial`, `stale`,
/// `no_orders`, `not_collected`, `unknown_location` or `unpriced`. `value` is ISK hundredths for
/// `priced_quantity` units and is an estimate.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AppraisalLineView {
    pub type_id: u32,
    pub type_name: Option<String>,
    pub quantity: u64,
    pub side: &'static str,
    pub basis: &'static str,
    pub status: &'static str,
    pub priced_quantity: u64,
    pub value: i64,
    pub ladder_cut: bool,
    pub observed_at: Option<UnixMillis>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct AppraisalView {
    pub lines: Vec<AppraisalLineView>,
    pub receive_liquidation: i64,
    pub give_replacement: i64,
    pub isk_in: i64,
    pub isk_out: i64,
    pub complete: bool,
    pub net_estimate: Option<i64>,
}

/// What the character could hand over of one requested item, from inventory.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StockCheckView {
    pub type_id: u32,
    pub type_name: Option<String>,
    pub needed: u64,
    /// `None` when stock cannot answer (inventory off, or the location unknown).
    pub available: Option<u64>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EvidenceView {
    /// `accepted` or `completed`.
    pub kind: &'static str,
    pub actor_id: String,
    pub at: UnixMillis,
    pub first_seen_at: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PlaceView {
    pub id: String,
    pub label: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ObligationView {
    pub id: String,
    /// `esi` or `manual`.
    pub origin: &'static str,
    /// `item_exchange` or `courier`.
    pub kind: &'static str,
    /// `issuer`, `assignee` or `acceptor`; `None` for manual entries.
    pub role: Option<&'static str>,
    /// `open`, `expired`, `in_progress`, `overdue`, `settled` or `closed`.
    pub phase: &'static str,
    pub title: String,
    pub character_id: Option<String>,
    pub contract_id: Option<String>,
    pub start: Option<PlaceView>,
    pub end: Option<PlaceView>,
    pub isk_in: i64,
    pub isk_out: i64,
    pub collateral: i64,
    pub volume_micro_m3: Option<u64>,
    pub deadline_at: Option<UnixMillis>,
    pub issued_at: Option<UnixMillis>,
    pub accepted_at: Option<UnixMillis>,
    pub completed_at: Option<UnixMillis>,
    /// `none`, `pending`, `known`, `hidden` or `sealed`.
    pub items_state: &'static str,
    pub items: Vec<ObligationItemView>,
    pub appraisal: Option<AppraisalView>,
    /// Why there is no appraisal (`hidden`, `sealed`, `pending`, `none`, `not_open`).
    pub appraisal_note: Option<&'static str>,
    pub stock: Vec<StockCheckView>,
    pub evidence: Vec<EvidenceView>,
    pub evidence_conflict: bool,
    /// An open contract that ESI no longer lists.
    pub vanished: bool,
    /// `not_required`, `awaiting_assets`, `needs_review`, `no_asset_data` or `acknowledged`.
    pub reconciliation: &'static str,
    pub version: u64,
    pub updated_at: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ContractSourceView {
    pub character_id: String,
    pub committed_at: UnixMillis,
    pub observed_at: Option<UnixMillis>,
    pub skipped_invalid: u32,
    pub skipped_other: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ObligationsOverview {
    pub obligations: Vec<ObligationView>,
    pub sources: Vec<ContractSourceView>,
    pub imports_enabled: bool,
    pub reminders_enabled: bool,
    /// Volume of couriers the character has accepted and not settled, plus open manual ones.
    pub committed_volume_micro_m3: u64,
}

/// One item of a manual exchange as typed.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ManualItemRequest {
    pub type_id: u32,
    pub quantity: u64,
    /// `true`: the character hands it over.
    pub give: bool,
}

/// A manual obligation as typed in the browser. ISK and volume stay text until the service
/// parses them.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ManualRequest {
    /// `item_exchange` or `courier`.
    pub kind: String,
    pub title: String,
    pub start_location_id: Option<u64>,
    pub end_location_id: Option<u64>,
    pub isk_in: String,
    pub isk_out: String,
    pub collateral: String,
    pub volume_m3: Option<String>,
    pub expires_at: Option<UnixMillis>,
    pub items: Vec<ManualItemRequest>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ManualStatus {
    Open,
    Done,
    Cancelled,
}

/// An obligations console failure. `Invalid` text is safe to show.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum ObligationError {
    #[error("{0}")]
    Invalid(&'static str),
    #[error("not found")]
    NotFound,
    #[error("the entry changed")]
    Conflict,
    #[error("obligations are unavailable")]
    Unavailable,
}

/// What the web layer calls. Every method takes the workspace of the signed-in session. Nothing
/// here moves goods or ISK or changes stock.
pub trait ObligationsConsole: Send + Sync {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<ObligationsOverview, ObligationError>>;
    fn add_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: ManualRequest,
    ) -> BoxFuture<'a, Result<ObligationView, ObligationError>>;
    fn set_manual_status<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        status: ManualStatus,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>>;
    fn delete_manual<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>>;
    /// Marks a settled contract as reviewed at the version the player saw.
    fn acknowledge<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), ObligationError>>;
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn error_text_is_safe_to_show() {
        for e in [
            ObligationError::Invalid("bad"),
            ObligationError::NotFound,
            ObligationError::Conflict,
            ObligationError::Unavailable,
        ] {
            assert!(!e.to_string().is_empty());
        }
    }
}
