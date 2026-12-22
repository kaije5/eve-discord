//! Types and the console port of the finance module (P09, ADR 0036). The web layer reaches the
//! module only through [`FinanceConsole`]. Discriminants are stable lowercase tokens
//! (`&'static str`) because they are shown to the browser as they are. ISK is hundredths.

use futures_util::future::BoxFuture;

use crate::{UnixMillis, WorkspaceId};

/// One sale and what is known about its result. `status` is `realized` or `unresolved`; an
/// unresolved sale carries a `reason`: `basis_unknown`, `fees_unreconciled` or
/// `journal_mismatch`. `profit` exists only for a realized sale. `basis` covers only the units
/// whose cost is known; `unknown_quantity` units have none.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SaleView {
    pub id: String,
    /// `manual` or `wallet`.
    pub origin: &'static str,
    pub type_id: u32,
    pub quantity: u64,
    pub unit_price: i64,
    pub gross: i64,
    /// `None` until a journal tax row or the pilot's figure confirms them.
    pub fees: Option<i64>,
    pub basis: i64,
    pub unknown_quantity: u64,
    pub status: &'static str,
    pub reason: Option<&'static str>,
    pub profit: Option<i64>,
    pub category: &'static str,
    pub character_id: Option<String>,
    pub sold_at: UnixMillis,
    pub version: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LotView {
    pub id: String,
    pub origin: &'static str,
    pub type_id: u32,
    pub quantity: u64,
    /// Units no sale has used up yet.
    pub remaining: u64,
    /// `None`: the pilot does not know what was paid.
    pub unit_cost: Option<i64>,
    pub fees: i64,
    pub category: &'static str,
    pub character_id: Option<String>,
    pub acquired_at: UnixMillis,
    pub version: u64,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TransferView {
    pub id: String,
    /// `isk` or `goods`.
    pub kind: &'static str,
    pub from_character: String,
    pub to_character: String,
    pub type_id: Option<u32>,
    pub quantity: Option<u64>,
    pub amount: Option<i64>,
    pub moved_at: UnixMillis,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct WalletSourceView {
    pub character_id: String,
    pub committed_at: UnixMillis,
    pub observed_at: Option<UnixMillis>,
    pub skipped_invalid: u32,
    pub skipped_other: u32,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FinanceOverview {
    pub sales: Vec<SaleView>,
    pub lots: Vec<LotView>,
    pub transfers: Vec<TransferView>,
    pub sources: Vec<WalletSourceView>,
    /// Profit of realized sales only. Transfers never count.
    pub realized_total: i64,
    /// Proceeds of sales that have no realized result yet.
    pub unresolved_gross: i64,
    pub unresolved_sales: u32,
    /// Cost still carried by unsold units whose cost is known.
    pub unsold_cost: i64,
    /// Unsold units whose cost is not known.
    pub unsold_cost_unknown_quantity: u64,
    pub imports_enabled: bool,
}

/// A purchase as typed. ISK stays text until the service parses it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LotRequest {
    pub type_id: u32,
    pub quantity: u64,
    /// `None` or empty: unknown.
    pub unit_cost: Option<String>,
    pub fees: String,
    pub character_id: Option<u64>,
    pub location_id: Option<u64>,
    pub acquired_at: Option<UnixMillis>,
    pub category: String,
    pub note: String,
}

/// A sale as typed.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SaleRequest {
    pub type_id: u32,
    pub quantity: u64,
    pub unit_price: String,
    /// `None` or empty: not entered yet, so the sale stays unreconciled.
    pub fees: Option<String>,
    pub character_id: Option<u64>,
    pub location_id: Option<u64>,
    pub sold_at: Option<UnixMillis>,
    pub category: String,
    pub note: String,
}

/// A move between the pilot's own characters. `kind` is `isk` or `goods`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TransferRequest {
    pub kind: String,
    pub from_character: u64,
    pub to_character: u64,
    pub type_id: Option<u32>,
    pub quantity: Option<u64>,
    pub amount: Option<String>,
    pub moved_at: Option<UnixMillis>,
    pub note: String,
}

/// Which record an edit names.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FinanceRecord {
    Lot,
    Sale,
    Transfer,
}

/// A finance console failure. `Invalid` text is safe to show.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
pub enum FinanceError {
    #[error("{0}")]
    Invalid(&'static str),
    #[error("not found")]
    NotFound,
    #[error("the entry changed")]
    Conflict,
    #[error("finance is unavailable")]
    Unavailable,
}

/// What the web layer calls. Every method takes the workspace of the signed-in session. Nothing
/// here moves goods or ISK.
pub trait FinanceConsole: Send + Sync {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<FinanceOverview, FinanceError>>;
    fn add_lot<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: LotRequest,
    ) -> BoxFuture<'a, Result<String, FinanceError>>;
    fn add_sale<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: SaleRequest,
    ) -> BoxFuture<'a, Result<String, FinanceError>>;
    fn add_transfer<'a>(
        &'a self,
        w: &'a WorkspaceId,
        request: TransferRequest,
    ) -> BoxFuture<'a, Result<String, FinanceError>>;
    /// Sets what the pilot says an activity was. `record` is `Lot` or `Sale`.
    fn classify<'a>(
        &'a self,
        w: &'a WorkspaceId,
        record: FinanceRecord,
        id: &'a str,
        category: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), FinanceError>>;
    /// Enters the fees of a sale the journal does not cover. Never replaces journal fees.
    fn set_sale_fees<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        fees: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), FinanceError>>;
    /// Removes a manual record. Imported records cannot be removed this way.
    fn delete<'a>(
        &'a self,
        w: &'a WorkspaceId,
        record: FinanceRecord,
        id: &'a str,
    ) -> BoxFuture<'a, Result<(), FinanceError>>;
}
