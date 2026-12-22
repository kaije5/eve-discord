//! Pure settlement logic: no database, no ESI types. Amounts are ISK hundredths.
//!
//! Cost basis is first-in first-out per item type over the whole workspace, recomputed from the
//! stored rows on every read. Nothing about the allocation is stored, so a replayed import or a
//! deleted record can never leave a stale allocation behind.

use std::collections::BTreeMap;

/// One acquisition. `unit_cost` is `None` when the pilot does not know what was paid.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LotRow {
    pub id: String,
    pub type_id: u32,
    pub quantity: u64,
    pub unit_cost: Option<i64>,
    /// Fees paid on the whole lot.
    pub fees: i64,
    pub acquired_at: i64,
}

/// One sale. `fees` is the reconciled total (journal rows, or a manual figure); `None` means
/// nobody has confirmed the fees.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SaleRow {
    pub id: String,
    pub type_id: u32,
    pub quantity: u64,
    pub unit_price: i64,
    pub fees: Option<i64>,
    /// The wallet journal row of this transaction disagrees with the transaction itself.
    pub journal_mismatch: bool,
    pub sold_at: i64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Reason {
    JournalMismatch,
    BasisUnknown,
    FeesUnreconciled,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SaleStatus {
    Realized { profit: i64 },
    Unresolved(Reason),
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SettledSale {
    pub id: String,
    pub type_id: u32,
    pub quantity: u64,
    pub gross: i64,
    pub fees: Option<i64>,
    /// Cost of the units whose cost is known.
    pub basis: i64,
    /// Units no known acquisition covers.
    pub unknown_quantity: u64,
    pub status: SaleStatus,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct UnsoldLot {
    pub lot_id: String,
    pub type_id: u32,
    pub remaining: u64,
    /// Cost still carried by the remaining units; meaningful only when `cost_known`.
    pub basis: i64,
    pub cost_known: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct Settlement {
    pub sales: Vec<SettledSale>,
    pub unsold: Vec<UnsoldLot>,
    /// Sum of the profit of realized sales.
    pub realized_total: i64,
    /// Proceeds of sales that are not realized.
    pub unresolved_gross: i64,
}

fn clamp(v: i128) -> i64 {
    i64::try_from(v).unwrap_or(if v < 0 { i64::MIN } else { i64::MAX })
}

struct Open<'a> {
    row: &'a LotRow,
    consumed: u64,
}

impl Open<'_> {
    /// Cost of the first `units` units: exact, with the lot fees spread by cumulative floor so
    /// that the parts always add up to the whole.
    fn cost_of(&self, units: u64) -> i128 {
        let unit = i128::from(self.row.unit_cost.unwrap_or(0));
        let fees = i128::from(self.row.fees) * i128::from(units) / i128::from(self.row.quantity);
        unit * i128::from(units) + fees
    }
}

/// Matches sales against acquisitions and decides which sales have a realized result.
#[must_use]
pub fn settle(lots: &[LotRow], sales: &[SaleRow]) -> Settlement {
    let mut by_type: BTreeMap<u32, Vec<Open<'_>>> = BTreeMap::new();
    for lot in lots.iter().filter(|l| l.quantity > 0) {
        by_type.entry(lot.type_id).or_default().push(Open {
            row: lot,
            consumed: 0,
        });
    }
    for list in by_type.values_mut() {
        list.sort_by(|a, b| (a.row.acquired_at, &a.row.id).cmp(&(b.row.acquired_at, &b.row.id)));
    }
    let mut ordered: Vec<&SaleRow> = sales.iter().collect();
    ordered.sort_by(|a, b| (a.sold_at, &a.id).cmp(&(b.sold_at, &b.id)));

    let mut out = Settlement::default();
    for sale in ordered {
        let mut need = sale.quantity;
        let mut basis: i128 = 0;
        let mut unknown: u64 = 0;
        if let Some(list) = by_type.get_mut(&sale.type_id) {
            for open in list
                .iter_mut()
                .filter(|o| o.row.acquired_at <= sale.sold_at)
            {
                if need == 0 {
                    break;
                }
                let take = need.min(open.row.quantity - open.consumed);
                if take == 0 {
                    continue;
                }
                if open.row.unit_cost.is_some() {
                    basis += open.cost_of(open.consumed + take) - open.cost_of(open.consumed);
                } else {
                    unknown += take;
                }
                open.consumed += take;
                need -= take;
            }
        }
        unknown += need;
        let gross = clamp(i128::from(sale.unit_price) * i128::from(sale.quantity));
        let status = if sale.journal_mismatch {
            SaleStatus::Unresolved(Reason::JournalMismatch)
        } else if unknown > 0 {
            SaleStatus::Unresolved(Reason::BasisUnknown)
        } else if let Some(fees) = sale.fees {
            SaleStatus::Realized {
                profit: clamp(i128::from(gross) - i128::from(fees) - basis),
            }
        } else {
            SaleStatus::Unresolved(Reason::FeesUnreconciled)
        };
        match status {
            SaleStatus::Realized { profit } => {
                out.realized_total = out.realized_total.saturating_add(profit);
            }
            SaleStatus::Unresolved(_) => {
                out.unresolved_gross = out.unresolved_gross.saturating_add(gross);
            }
        }
        out.sales.push(SettledSale {
            id: sale.id.clone(),
            type_id: sale.type_id,
            quantity: sale.quantity,
            gross,
            fees: sale.fees,
            basis: clamp(basis),
            unknown_quantity: unknown,
            status,
        });
    }
    for list in by_type.values() {
        for open in list {
            let remaining = open.row.quantity - open.consumed;
            if remaining > 0 {
                out.unsold.push(UnsoldLot {
                    lot_id: open.row.id.clone(),
                    type_id: open.row.type_id,
                    remaining,
                    basis: clamp(open.cost_of(open.row.quantity) - open.cost_of(open.consumed)),
                    cost_known: open.row.unit_cost.is_some(),
                });
            }
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    fn lot(id: &str, type_id: u32, qty: u64, unit: Option<i64>, fees: i64, at: i64) -> LotRow {
        LotRow {
            id: id.into(),
            type_id,
            quantity: qty,
            unit_cost: unit,
            fees,
            acquired_at: at,
        }
    }

    fn sale(id: &str, type_id: u32, qty: u64, price: i64, fees: Option<i64>, at: i64) -> SaleRow {
        SaleRow {
            id: id.into(),
            type_id,
            quantity: qty,
            unit_price: price,
            fees,
            journal_mismatch: false,
            sold_at: at,
        }
    }

    #[test]
    fn full_sale_with_fees_and_basis_is_realized() {
        let s = settle(
            &[lot("l1", 34, 100, Some(500), 0, 1)],
            &[sale("s1", 34, 100, 800, Some(2_400), 2)],
        );
        // gross 80_000, fees 2_400, basis 50_000.
        assert_eq!(s.sales[0].status, SaleStatus::Realized { profit: 27_600 });
        assert_eq!(s.realized_total, 27_600);
        assert!(s.unsold.is_empty());
    }

    #[test]
    fn partial_sale_consumes_part_of_a_lot_and_leaves_the_rest_unsold() {
        let s = settle(
            &[lot("l1", 34, 100, Some(500), 1_000, 1)],
            &[sale("s1", 34, 40, 800, Some(0), 2)],
        );
        // basis: 40 * 500 + 40% of fees = 20_000 + 400
        assert_eq!(s.sales[0].basis, 20_400);
        assert_eq!(
            s.sales[0].status,
            SaleStatus::Realized {
                profit: 32_000 - 20_400
            }
        );
        assert_eq!(s.unsold.len(), 1);
        assert_eq!(s.unsold[0].remaining, 60);
        assert_eq!(s.unsold[0].basis, 30_600);
    }

    #[test]
    fn two_partial_sales_allocate_the_lot_fees_exactly() {
        let s = settle(
            &[lot("l1", 34, 3, Some(100), 100, 1)],
            &[
                sale("s1", 34, 1, 500, Some(0), 2),
                sale("s2", 34, 2, 500, Some(0), 3),
            ],
        );
        assert_eq!(s.sales[0].basis + s.sales[1].basis, 300 + 100);
    }

    #[test]
    fn sale_beyond_known_lots_is_unresolved_never_profit() {
        let s = settle(
            &[lot("l1", 34, 10, Some(500), 0, 1)],
            &[sale("s1", 34, 25, 800, Some(0), 2)],
        );
        assert_eq!(s.sales[0].unknown_quantity, 15);
        assert_eq!(
            s.sales[0].status,
            SaleStatus::Unresolved(Reason::BasisUnknown)
        );
        assert_eq!(s.realized_total, 0);
        assert_eq!(s.unresolved_gross, 25 * 800);
    }

    #[test]
    fn a_sale_before_any_acquisition_has_unknown_basis() {
        let s = settle(
            &[lot("l1", 34, 10, Some(500), 0, 10)],
            &[sale("s1", 34, 5, 800, Some(0), 2)],
        );
        assert_eq!(
            s.sales[0].status,
            SaleStatus::Unresolved(Reason::BasisUnknown)
        );
        assert_eq!(s.unsold[0].remaining, 10);
    }

    #[test]
    fn a_lot_without_a_known_cost_gives_unknown_basis() {
        let s = settle(
            &[lot("l1", 34, 10, None, 0, 1)],
            &[sale("s1", 34, 10, 800, Some(0), 2)],
        );
        assert_eq!(
            s.sales[0].status,
            SaleStatus::Unresolved(Reason::BasisUnknown)
        );
    }

    #[test]
    fn missing_fees_are_unreconciled_not_zero() {
        let s = settle(
            &[lot("l1", 34, 10, Some(500), 0, 1)],
            &[sale("s1", 34, 10, 800, None, 2)],
        );
        assert_eq!(
            s.sales[0].status,
            SaleStatus::Unresolved(Reason::FeesUnreconciled)
        );
        assert_eq!(s.realized_total, 0);
    }

    #[test]
    fn a_journal_that_disagrees_with_the_transaction_is_unresolved() {
        let mut sold = sale("s1", 34, 10, 800, Some(0), 2);
        sold.journal_mismatch = true;
        let s = settle(&[lot("l1", 34, 10, Some(500), 0, 1)], &[sold]);
        assert_eq!(
            s.sales[0].status,
            SaleStatus::Unresolved(Reason::JournalMismatch)
        );
    }

    #[test]
    fn items_of_another_type_are_never_used_as_basis() {
        let s = settle(
            &[lot("l1", 35, 10, Some(500), 0, 1)],
            &[sale("s1", 34, 10, 800, Some(0), 2)],
        );
        assert_eq!(
            s.sales[0].status,
            SaleStatus::Unresolved(Reason::BasisUnknown)
        );
    }

    proptest::proptest! {
        #[test]
        fn consumed_never_exceeds_lots_and_gross_is_conserved(
            lots in proptest::collection::vec((1u64..50, 0i64..10_000, 0i64..5_000), 0..5),
            sales in proptest::collection::vec((1u64..80, 1i64..10_000), 0..6),
        ) {
            let lot_rows: Vec<_> = lots.iter().enumerate()
                .map(|(i, (q, c, f))| lot(&format!("l{i}"), 34, *q, Some(*c), *f, i as i64))
                .collect();
            let sale_rows: Vec<_> = sales.iter().enumerate()
                .map(|(i, (q, p))| sale(&format!("s{i}"), 34, *q, *p, Some(0), 100 + i as i64))
                .collect();
            let s = settle(&lot_rows, &sale_rows);
            let consumed: u64 = s.sales.iter().map(|r| r.quantity - r.unknown_quantity).sum();
            let held: u64 = lots.iter().map(|l| l.0).sum();
            proptest::prop_assert!(consumed <= held);
            let remaining: u64 = s.unsold.iter().map(|u| u.remaining).sum();
            proptest::prop_assert_eq!(consumed + remaining, held);
            let gross: i64 = sale_rows.iter().map(|r| r.unit_price * r.quantity as i64).sum();
            let realized_gross: i64 = s.sales.iter()
                .filter(|r| matches!(r.status, SaleStatus::Realized { .. })).map(|r| r.gross).sum();
            proptest::prop_assert_eq!(realized_gross + s.unresolved_gross, gross);
        }
    }
}
