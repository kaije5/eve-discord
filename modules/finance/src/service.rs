//! The finance console: validation of manual records, views with the settlement applied, and the
//! rule that a realized result needs both reconciled fees and a known cost basis. Nothing here
//! moves goods or ISK.

use std::collections::HashMap;
use std::sync::Arc;

use futures_util::future::BoxFuture;
use kernel::{
    Clock, EveCharacterId, FinanceConsole, FinanceError as ConsoleError, FinanceOverview,
    FinanceRecord, Isk, LotRequest, LotView, SaleRequest, SaleView, TransferRequest, TransferView,
    UnixMillis, WalletSourceView, WorkspaceId,
};

use crate::{
    rows, settle, Category, FinanceError, NewLot, NewSale, NewTransfer, PgFinanceStore, Reason,
    SaleStatus, TransferKind,
};

/// Largest quantity of one record.
pub const MAX_QUANTITY: u64 = 1_000_000_000_000;
const MAX_NOTE: usize = 80;
/// Records may be dated this far ahead to forgive clock skew, no further.
const FUTURE_SLACK_MS: i64 = 86_400_000;
/// Written on manual rows; the console has no finer actor than the signed-in workspace.
const AUTHOR: &str = "web";

pub struct FinanceService {
    store: PgFinanceStore,
    clock: Arc<dyn Clock>,
    imports_enabled: bool,
}

fn map(e: FinanceError) -> ConsoleError {
    match e {
        FinanceError::Invalid(text) => ConsoleError::Invalid(text),
        FinanceError::NotFound => ConsoleError::NotFound,
        FinanceError::Conflict => ConsoleError::Conflict,
        FinanceError::Storage(_) | FinanceError::Range(_) => ConsoleError::Unavailable,
    }
}

fn isk(text: &str, what: &'static str) -> Result<i64, ConsoleError> {
    Isk::parse(text.trim())
        .map(Isk::hundredths)
        .map_err(|_| ConsoleError::Invalid(what))
}

fn quantity(value: u64) -> Result<u64, ConsoleError> {
    if (1..=MAX_QUANTITY).contains(&value) {
        Ok(value)
    } else {
        Err(ConsoleError::Invalid("Enter a quantity of at least 1."))
    }
}

fn category(text: &str) -> Result<Category, ConsoleError> {
    Category::parse(text).ok_or(ConsoleError::Invalid(
        "Choose one of the listed activities.",
    ))
}

fn note(text: &str) -> Result<String, ConsoleError> {
    let text = text.trim();
    if text.chars().count() > MAX_NOTE {
        return Err(ConsoleError::Invalid("Keep the note under 80 characters."));
    }
    Ok(text.to_owned())
}

fn character(id: u64) -> Result<EveCharacterId, ConsoleError> {
    let c = EveCharacterId::new(id);
    c.to_db()
        .map(|_| c)
        .map_err(|_| ConsoleError::Invalid("That character id is not valid."))
}

fn optional_isk(text: Option<&String>, what: &'static str) -> Result<Option<i64>, ConsoleError> {
    match text.map(|t| t.trim()).filter(|t| !t.is_empty()) {
        Some(t) => isk(t, what).map(Some),
        None => Ok(None),
    }
}

fn reason(r: Reason) -> &'static str {
    match r {
        Reason::JournalMismatch => "journal_mismatch",
        Reason::BasisUnknown => "basis_unknown",
        Reason::FeesUnreconciled => "fees_unreconciled",
    }
}

fn origin(o: crate::Origin) -> &'static str {
    o.as_str()
}

impl FinanceService {
    #[must_use]
    pub fn new(store: PgFinanceStore, clock: Arc<dyn Clock>, imports_enabled: bool) -> Self {
        Self {
            store,
            clock,
            imports_enabled,
        }
    }

    fn at(&self, requested: Option<UnixMillis>) -> Result<UnixMillis, ConsoleError> {
        let now = self.clock.now();
        match requested {
            None => Ok(now),
            Some(at)
                if at.as_i64() <= now.as_i64().saturating_add(FUTURE_SLACK_MS)
                    && at.as_i64() >= 0 =>
            {
                Ok(at)
            }
            Some(_) => Err(ConsoleError::Invalid("The date cannot be in the future.")),
        }
    }

    async fn overview_inner(&self, w: &WorkspaceId) -> Result<FinanceOverview, ConsoleError> {
        let snap = self.store.snapshot(w).await.map_err(map)?;
        let (lot_rows, sale_rows) = rows(&snap);
        let settlement = settle(&lot_rows, &sale_rows);
        let by_id: HashMap<&str, &crate::Sale> =
            snap.sales.iter().map(|s| (s.id.as_str(), s)).collect();
        let remaining: HashMap<&str, u64> = settlement
            .unsold
            .iter()
            .map(|u| (u.lot_id.as_str(), u.remaining))
            .collect();
        let mut sales = Vec::with_capacity(settlement.sales.len());
        let mut unresolved_sales = 0_u32;
        for settled in &settlement.sales {
            let Some(raw) = by_id.get(settled.id.as_str()) else {
                continue;
            };
            let (status, why, profit) = match settled.status {
                SaleStatus::Realized { profit } => ("realized", None, Some(profit)),
                SaleStatus::Unresolved(r) => {
                    unresolved_sales = unresolved_sales.saturating_add(1);
                    ("unresolved", Some(reason(r)), None)
                }
            };
            sales.push(SaleView {
                id: settled.id.clone(),
                origin: origin(raw.origin),
                type_id: settled.type_id,
                quantity: settled.quantity,
                unit_price: raw.unit_price,
                gross: settled.gross,
                fees: settled.fees,
                basis: settled.basis,
                unknown_quantity: settled.unknown_quantity,
                status,
                reason: why,
                profit,
                category: raw.category.as_str(),
                character_id: raw.character.map(|c| c.get().to_string()),
                sold_at: raw.sold_at,
                version: raw.version,
            });
        }
        // The fees settlement used, so the lot row explains the totals above it.
        let effective_fees: HashMap<&str, i64> =
            lot_rows.iter().map(|l| (l.id.as_str(), l.fees)).collect();
        let lots = snap
            .lots
            .iter()
            .map(|l| LotView {
                id: l.id.clone(),
                origin: origin(l.origin),
                type_id: l.type_id,
                quantity: l.quantity,
                remaining: remaining.get(l.id.as_str()).copied().unwrap_or(0),
                unit_cost: l.unit_cost,
                fees: effective_fees.get(l.id.as_str()).copied().unwrap_or(l.fees),
                category: l.category.as_str(),
                character_id: l.character.map(|c| c.get().to_string()),
                acquired_at: l.acquired_at,
                version: l.version,
            })
            .collect();
        let transfers = snap
            .transfers
            .iter()
            .map(|t| TransferView {
                id: t.id.clone(),
                kind: t.kind.as_str(),
                from_character: t.from_character.get().to_string(),
                to_character: t.to_character.get().to_string(),
                type_id: t.type_id,
                quantity: t.quantity,
                amount: t.amount,
                moved_at: t.moved_at,
            })
            .collect();
        let sources = snap
            .sources
            .iter()
            .map(|s| WalletSourceView {
                character_id: s.character.get().to_string(),
                committed_at: s.committed_at,
                observed_at: s.observed_at,
                skipped_invalid: s.skipped_invalid,
                skipped_other: s.skipped_other,
            })
            .collect();
        Ok(FinanceOverview {
            sales,
            lots,
            transfers,
            sources,
            realized_total: settlement.realized_total,
            unresolved_gross: settlement.unresolved_gross,
            unresolved_sales,
            unsold_cost: settlement
                .unsold
                .iter()
                .filter(|u| u.cost_known)
                .fold(0_i64, |sum, u| sum.saturating_add(u.basis)),
            unsold_cost_unknown_quantity: settlement
                .unsold
                .iter()
                .filter(|u| !u.cost_known)
                .fold(0_u64, |sum, u| sum.saturating_add(u.remaining)),
            imports_enabled: self.imports_enabled,
        })
    }
}

impl FinanceConsole for FinanceService {
    fn overview<'a>(
        &'a self,
        w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<FinanceOverview, ConsoleError>> {
        Box::pin(self.overview_inner(w))
    }

    fn add_lot<'a>(
        &'a self,
        w: &'a WorkspaceId,
        r: LotRequest,
    ) -> BoxFuture<'a, Result<String, ConsoleError>> {
        Box::pin(async move {
            let new = NewLot {
                workspace: w.clone(),
                character: r.character_id.map(character).transpose()?,
                type_id: r.type_id,
                quantity: quantity(r.quantity)?,
                unit_cost: optional_isk(
                    r.unit_cost.as_ref(),
                    "Enter the price per unit, for example 5.25.",
                )?,
                fees: isk(&r.fees, "Enter the fees as an amount, for example 0.")?,
                location_id: r.location_id.filter(|id| *id > 0),
                acquired_at: self.at(r.acquired_at)?,
                category: category(&r.category)?,
                note: note(&r.note)?,
                author: AUTHOR.to_owned(),
                now: self.clock.now(),
            };
            if let Some(unit) = new.unit_cost {
                let total = i128::from(unit) * i128::from(new.quantity);
                if i64::try_from(total).is_err() {
                    return Err(ConsoleError::Invalid("The total is too large."));
                }
            }
            self.store.add_lot(&new).await.map_err(map)
        })
    }

    fn add_sale<'a>(
        &'a self,
        w: &'a WorkspaceId,
        r: SaleRequest,
    ) -> BoxFuture<'a, Result<String, ConsoleError>> {
        Box::pin(async move {
            let qty = quantity(r.quantity)?;
            let unit_price = isk(&r.unit_price, "Enter the price per unit, for example 5.25.")?;
            if i64::try_from(i128::from(unit_price) * i128::from(qty)).is_err() {
                return Err(ConsoleError::Invalid("The total is too large."));
            }
            let new = NewSale {
                workspace: w.clone(),
                character: r.character_id.map(character).transpose()?,
                type_id: r.type_id,
                quantity: qty,
                unit_price,
                fees: optional_isk(
                    r.fees.as_ref(),
                    "Enter the fees as an amount, for example 0.",
                )?,
                location_id: r.location_id.filter(|id| *id > 0),
                sold_at: self.at(r.sold_at)?,
                category: category(&r.category)?,
                note: note(&r.note)?,
                author: AUTHOR.to_owned(),
                now: self.clock.now(),
            };
            self.store.add_sale(&new).await.map_err(map)
        })
    }

    fn add_transfer<'a>(
        &'a self,
        w: &'a WorkspaceId,
        r: TransferRequest,
    ) -> BoxFuture<'a, Result<String, ConsoleError>> {
        Box::pin(async move {
            let kind = TransferKind::parse(&r.kind)
                .ok_or(ConsoleError::Invalid("A transfer moves ISK or goods."))?;
            if r.from_character == r.to_character {
                return Err(ConsoleError::Invalid(
                    "Choose two different characters for a transfer.",
                ));
            }
            let (type_id, qty, amount) = match kind {
                TransferKind::Isk => {
                    if r.type_id.is_some() || r.quantity.is_some() {
                        return Err(ConsoleError::Invalid("An ISK transfer has no item."));
                    }
                    let amount =
                        optional_isk(r.amount.as_ref(), "Enter the amount, for example 1000000.")?
                            .ok_or(ConsoleError::Invalid(
                                "Enter the amount, for example 1000000.",
                            ))?;
                    (None, None, Some(amount))
                }
                TransferKind::Goods => {
                    if r.amount.as_deref().is_some_and(|a| !a.trim().is_empty()) {
                        return Err(ConsoleError::Invalid("A goods transfer has no ISK amount."));
                    }
                    let type_id = r
                        .type_id
                        .ok_or(ConsoleError::Invalid("Choose the item that moved."))?;
                    (
                        Some(type_id),
                        Some(quantity(r.quantity.unwrap_or(0))?),
                        None,
                    )
                }
            };
            let new = NewTransfer {
                workspace: w.clone(),
                kind,
                from_character: character(r.from_character)?,
                to_character: character(r.to_character)?,
                type_id,
                quantity: qty,
                amount,
                moved_at: self.at(r.moved_at)?,
                note: note(&r.note)?,
                author: AUTHOR.to_owned(),
                now: self.clock.now(),
            };
            self.store.add_transfer(&new).await.map_err(map)
        })
    }

    fn classify<'a>(
        &'a self,
        w: &'a WorkspaceId,
        record: FinanceRecord,
        id: &'a str,
        wanted: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), ConsoleError>> {
        Box::pin(async move {
            let wanted = category(wanted)?;
            let now = self.clock.now();
            match record {
                FinanceRecord::Lot => self
                    .store
                    .classify_lot(w, id, wanted, expected_version, now)
                    .await
                    .map_err(map),
                FinanceRecord::Sale => self
                    .store
                    .classify_sale(w, id, wanted, expected_version, now)
                    .await
                    .map_err(map),
                FinanceRecord::Transfer => {
                    Err(ConsoleError::Invalid("A transfer has no activity."))
                }
            }
        })
    }

    fn set_sale_fees<'a>(
        &'a self,
        w: &'a WorkspaceId,
        id: &'a str,
        fees: &'a str,
        expected_version: u64,
    ) -> BoxFuture<'a, Result<(), ConsoleError>> {
        Box::pin(async move {
            let fees = isk(fees, "Enter the fees as an amount, for example 3.20.")?;
            self.store
                .set_sale_fees(w, id, fees, expected_version, AUTHOR, self.clock.now())
                .await
                .map_err(map)
        })
    }

    fn delete<'a>(
        &'a self,
        w: &'a WorkspaceId,
        record: FinanceRecord,
        id: &'a str,
    ) -> BoxFuture<'a, Result<(), ConsoleError>> {
        Box::pin(async move {
            match record {
                FinanceRecord::Lot => self.store.delete_lot(w, id).await,
                FinanceRecord::Sale => self.store.delete_sale(w, id).await,
                FinanceRecord::Transfer => self.store.delete_transfer(w, id).await,
            }
            .map_err(map)
        })
    }
}
