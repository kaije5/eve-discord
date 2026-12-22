//! Turns a stored snapshot into the rows `settle` works on, matching wallet journal rows to the
//! transactions they belong to. Proceeds always come from the sale itself; a journal
//! `market_transaction` row is only a witness, never added on top.

use std::collections::HashMap;

use kernel::EveCharacterId;

use crate::{JournalKind, JournalRow, LotRow, Origin, SaleRow, Snapshot};

/// The only context type that ties a journal row to a market transaction.
const TRANSACTION_CONTEXT: &str = "market_transaction_id";

type FeeKey = (EveCharacterId, u64);

#[derive(Default)]
struct Fees {
    tax: Option<i64>,
    /// `None` until a broker fee row is seen: a transaction row alone proves nothing about it.
    broker: Option<i64>,
}

fn fee_index(journal: &[JournalRow]) -> HashMap<FeeKey, Fees> {
    let mut index: HashMap<FeeKey, Fees> = HashMap::new();
    for row in journal {
        if row.context_id_type.as_deref() != Some(TRANSACTION_CONTEXT) {
            continue;
        }
        let Some(context) = row.context_id else {
            continue;
        };
        // Fees leave the wallet as negative amounts; a positive one is a refund-like oddity and
        // is not counted as a negative fee.
        let paid = row.amount.saturating_neg().max(0);
        let entry = index.entry((row.character, context)).or_default();
        match row.kind {
            JournalKind::TransactionTax => {
                entry.tax = Some(entry.tax.unwrap_or(0).saturating_add(paid));
            }
            JournalKind::BrokersFee => {
                entry.broker = Some(entry.broker.unwrap_or(0).saturating_add(paid));
            }
            JournalKind::MarketTransaction => {}
        }
    }
    index
}

/// Lot and sale rows for [`crate::settle`].
#[must_use]
pub fn rows(snap: &Snapshot) -> (Vec<LotRow>, Vec<SaleRow>) {
    let fees = fee_index(&snap.journal);
    let journal_amount: HashMap<FeeKey, i64> = snap
        .journal
        .iter()
        .filter(|r| r.kind == JournalKind::MarketTransaction)
        .map(|r| ((r.character, r.journal_id), r.amount))
        .collect();
    let lots = snap
        .lots
        .iter()
        .map(|lot| {
            let broker = match (lot.origin, lot.character, lot.source_ref) {
                (Origin::Wallet, Some(c), Some(t)) => fees.get(&(c, t)).and_then(|f| f.broker),
                _ => None,
            };
            LotRow {
                id: lot.id.clone(),
                type_id: lot.type_id,
                quantity: lot.quantity,
                unit_cost: lot.unit_cost,
                fees: broker.unwrap_or(lot.fees),
                acquired_at: lot.acquired_at.as_i64(),
            }
        })
        .collect();
    let sales = snap
        .sales
        .iter()
        .map(|sale| {
            let wallet = match (sale.origin, sale.character, sale.source_ref) {
                (Origin::Wallet, Some(c), Some(t)) => Some((c, t)),
                _ => None,
            };
            let gross = i128::from(sale.unit_price) * i128::from(sale.quantity);
            let journal_mismatch = wallet
                .zip(sale.journal_ref)
                .and_then(|((c, _), j)| journal_amount.get(&(c, j)))
                .is_some_and(|amount| i128::from(*amount) != gross);
            let journal_fees = wallet
                .and_then(|key| fees.get(&key))
                .and_then(|f| f.tax.map(|tax| tax.saturating_add(f.broker.unwrap_or(0))));
            SaleRow {
                id: sale.id.clone(),
                type_id: sale.type_id,
                quantity: sale.quantity,
                unit_price: sale.unit_price,
                // Telemetry first; the pilot's figure only fills a gap and never replaces it.
                fees: journal_fees.or(sale.fees_manual),
                journal_mismatch,
                sold_at: sale.sold_at.as_i64(),
            }
        })
        .collect();
    (lots, sales)
}

#[cfg(test)]
mod tests {
    use kernel::{EveCharacterId, UnixMillis};

    use super::*;
    use crate::{Category, JournalKind, JournalRow, Origin, Sale, Snapshot};

    const C: u64 = 1;

    fn wallet_sale(tx_id: u64, journal_ref: u64, character: u64) -> Sale {
        Sale {
            id: format!("s{tx_id}"),
            origin: Origin::Wallet,
            adopted: false,
            character: Some(EveCharacterId::new(character)),
            source_ref: Some(tx_id),
            journal_ref: Some(journal_ref),
            type_id: 34,
            quantity: 40,
            unit_price: 800,
            fees_manual: None,
            fees_author: None,
            fees_at: None,
            location_id: None,
            sold_at: UnixMillis(10),
            category: Category::Unclassified,
            note: String::new(),
            version: 1,
            author: "wallet".into(),
        }
    }

    fn row(
        character: u64,
        id: u64,
        kind: JournalKind,
        amount: i64,
        ctx: Option<u64>,
    ) -> JournalRow {
        JournalRow {
            character: EveCharacterId::new(character),
            journal_id: id,
            kind,
            amount,
            context_id: ctx,
            context_id_type: ctx.map(|_| "market_transaction_id".to_owned()),
            entry_at: UnixMillis(10),
        }
    }

    fn wallet_lot(tx_id: u64, fees: i64) -> crate::Lot {
        crate::Lot {
            id: format!("l{tx_id}"),
            origin: Origin::Wallet,
            adopted: true,
            character: Some(EveCharacterId::new(C)),
            source_ref: Some(tx_id),
            type_id: 34,
            quantity: 100,
            unit_cost: Some(500),
            fees,
            location_id: None,
            acquired_at: UnixMillis(10),
            category: Category::Unclassified,
            note: String::new(),
            version: 2,
            author: "pilot".into(),
        }
    }

    fn lot_fees(snap: &Snapshot) -> i64 {
        rows(snap).0[0].fees
    }

    #[test]
    fn an_adopted_purchase_keeps_the_pilots_fees_when_the_journal_has_no_broker_row() {
        let snap = Snapshot {
            lots: vec![wallet_lot(900, 250)],
            journal: vec![row(
                C,
                5,
                JournalKind::MarketTransaction,
                -50_000,
                Some(900),
            )],
            ..Snapshot::default()
        };
        assert_eq!(lot_fees(&snap), 250);
    }

    #[test]
    fn a_broker_row_replaces_the_pilots_purchase_fees() {
        let snap = Snapshot {
            lots: vec![wallet_lot(900, 250)],
            journal: vec![row(C, 6, JournalKind::BrokersFee, -300, Some(900))],
            ..Snapshot::default()
        };
        assert_eq!(lot_fees(&snap), 300);
    }

    fn fees_of(snap: &Snapshot) -> (Option<i64>, bool) {
        let (_, sales) = rows(snap);
        (sales[0].fees, sales[0].journal_mismatch)
    }

    #[test]
    fn tax_and_broker_rows_of_the_transaction_make_the_fees() {
        let snap = Snapshot {
            sales: vec![wallet_sale(777, 5, C)],
            journal: vec![
                row(C, 5, JournalKind::MarketTransaction, 32_000, Some(777)),
                row(C, 7, JournalKind::TransactionTax, -800, Some(777)),
                row(C, 8, JournalKind::BrokersFee, -200, Some(777)),
                row(C, 9, JournalKind::TransactionTax, -999, Some(778)),
            ],
            ..Snapshot::default()
        };
        assert_eq!(fees_of(&snap), (Some(1_000), false));
    }

    #[test]
    fn no_tax_row_means_unreconciled_not_zero() {
        let snap = Snapshot {
            sales: vec![wallet_sale(777, 5, C)],
            journal: vec![row(C, 5, JournalKind::MarketTransaction, 32_000, Some(777))],
            ..Snapshot::default()
        };
        assert_eq!(fees_of(&snap), (None, false));
    }

    #[test]
    fn the_pilots_figure_fills_in_only_when_the_journal_has_no_tax_row() {
        let mut sale = wallet_sale(777, 5, C);
        sale.fees_manual = Some(900);
        let mut snap = Snapshot {
            sales: vec![sale],
            ..Snapshot::default()
        };
        assert_eq!(fees_of(&snap).0, Some(900));
        snap.journal = vec![row(C, 7, JournalKind::TransactionTax, -800, Some(777))];
        assert_eq!(fees_of(&snap).0, Some(800));
    }

    #[test]
    fn a_journal_amount_that_disagrees_with_the_transaction_is_flagged() {
        let snap = Snapshot {
            sales: vec![wallet_sale(777, 5, C)],
            journal: vec![
                row(C, 5, JournalKind::MarketTransaction, 31_999, Some(777)),
                row(C, 7, JournalKind::TransactionTax, -800, Some(777)),
            ],
            ..Snapshot::default()
        };
        assert_eq!(fees_of(&snap), (Some(800), true));
    }

    #[test]
    fn another_characters_journal_row_with_the_same_id_is_ignored() {
        let snap = Snapshot {
            sales: vec![wallet_sale(777, 5, C)],
            journal: vec![row(2, 7, JournalKind::TransactionTax, -800, Some(777))],
            ..Snapshot::default()
        };
        assert_eq!(fees_of(&snap).0, None);
    }

    #[test]
    fn a_manual_sale_uses_only_its_own_fee_figure() {
        let mut sale = wallet_sale(777, 5, C);
        sale.origin = Origin::Manual;
        sale.character = None;
        sale.source_ref = None;
        sale.journal_ref = None;
        sale.fees_manual = Some(0);
        let snap = Snapshot {
            sales: vec![sale],
            journal: vec![row(C, 7, JournalKind::TransactionTax, -800, Some(777))],
            ..Snapshot::default()
        };
        // Zero entered by the pilot is a confirmed zero; a stray journal row is not theirs.
        assert_eq!(fees_of(&snap), (Some(0), false));
    }
}
