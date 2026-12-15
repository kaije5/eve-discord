//! Reduces a market's orders to a best-price row per location, and answers scope questions from
//! those rows. Rules: docs/architecture/market-data.md.

use std::collections::BTreeMap;

use kernel::{Isk, PriceSide, Scope};

/// Locations at or above this id are player structures; below it, NPC stations.
pub const STRUCTURE_ID_START: u64 = 1_000_000_000_000;

/// One order, reduced to what pricing needs. Built by the job layer from ESI orders.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct OrderInput {
    pub location_id: u64,
    pub is_buy: bool,
    pub price: Isk,
    pub volume_remain: u32,
    pub min_volume: u32,
}

/// Best prices at one location, over eligible orders only.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct LocationBest {
    pub location_id: u64,
    pub best_sell: Option<Isk>,
    pub sell_volume: u64,
    pub best_buy: Option<Isk>,
    pub buy_volume: u64,
}

/// An order counts when units remain and, for a buy order, a one-unit seller can fill it.
fn eligible(order: &OrderInput) -> bool {
    order.volume_remain > 0 && (!order.is_buy || order.min_volume <= 1)
}

/// One row per location with at least one eligible order, sorted by `location_id`.
#[must_use]
pub fn aggregate(orders: &[OrderInput]) -> Vec<LocationBest> {
    let mut rows: BTreeMap<u64, LocationBest> = BTreeMap::new();
    for order in orders.iter().filter(|o| eligible(o)) {
        let row = rows.entry(order.location_id).or_insert(LocationBest {
            location_id: order.location_id,
            best_sell: None,
            sell_volume: 0,
            best_buy: None,
            buy_volume: 0,
        });
        let volume = u64::from(order.volume_remain);
        if order.is_buy {
            row.best_buy = Some(row.best_buy.map_or(order.price, |b| b.max(order.price)));
            row.buy_volume += volume;
        } else {
            row.best_sell = Some(row.best_sell.map_or(order.price, |b| b.min(order.price)));
            row.sell_volume += volume;
        }
    }
    rows.into_values().collect()
}

/// The best price for `side` among `rows` inside `scope`; `None` when no order matches (never
/// zero). Sell is the lowest price, buy the highest.
#[must_use]
pub fn price_in_scope(rows: &[LocationBest], scope: Scope, side: PriceSide) -> Option<Isk> {
    let in_scope = rows.iter().filter(|row| match scope {
        Scope::Region => true,
        Scope::NpcStations => row.location_id < STRUCTURE_ID_START,
        Scope::Location(id) => row.location_id == id,
    });
    match side {
        PriceSide::Sell => in_scope.filter_map(|r| r.best_sell).min(),
        PriceSide::Buy => in_scope.filter_map(|r| r.best_buy).max(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    fn o(location: u64, buy: bool, price: i64, remain: u32, min_volume: u32) -> OrderInput {
        OrderInput {
            location_id: location,
            is_buy: buy,
            price: Isk::from_hundredths(price),
            volume_remain: remain,
            min_volume,
        }
    }

    const JITA: u64 = 60_003_760;
    const AMARR: u64 = 60_008_494;
    const STRUCTURE: u64 = 1_030_000_000_000;

    #[test]
    fn sell_is_lowest_buy_is_highest_in_region() {
        let rows = aggregate(&[
            o(JITA, false, 400, 10, 1),
            o(AMARR, false, 380, 10, 1),
            o(JITA, false, 450, 10, 1),
            o(JITA, true, 350, 10, 1),
            o(AMARR, true, 360, 10, 1),
        ]);
        assert_eq!(
            price_in_scope(&rows, Scope::Region, PriceSide::Sell),
            Some(Isk::from_hundredths(380))
        );
        assert_eq!(
            price_in_scope(&rows, Scope::Region, PriceSide::Buy),
            Some(Isk::from_hundredths(360))
        );
    }

    #[test]
    fn empty_scope_is_unavailable_not_zero() {
        let rows = aggregate(&[o(JITA, false, 400, 10, 1)]);
        assert_eq!(price_in_scope(&rows, Scope::Region, PriceSide::Buy), None);
        assert_eq!(price_in_scope(&[], Scope::Region, PriceSide::Sell), None);
        assert_eq!(
            price_in_scope(&rows, Scope::Location(AMARR), PriceSide::Sell),
            None
        );
    }

    #[test]
    fn buy_with_min_volume_above_one_is_ignored() {
        let rows = aggregate(&[o(JITA, true, 500, 10, 100), o(JITA, true, 300, 10, 1)]);
        assert_eq!(
            price_in_scope(&rows, Scope::Region, PriceSide::Buy),
            Some(Isk::from_hundredths(300))
        );
        // The minimum applies to buy orders only.
        let sells = aggregate(&[o(JITA, false, 500, 10, 100)]);
        assert_eq!(
            price_in_scope(&sells, Scope::Region, PriceSide::Sell),
            Some(Isk::from_hundredths(500))
        );
    }

    #[test]
    fn zero_volume_remain_is_ignored() {
        let rows = aggregate(&[o(JITA, false, 100, 0, 1), o(JITA, false, 400, 3, 1)]);
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].best_sell, Some(Isk::from_hundredths(400)));
        assert_eq!(rows[0].sell_volume, 3);
    }

    #[test]
    fn npc_scope_excludes_structures() {
        let rows = aggregate(&[o(STRUCTURE, false, 100, 5, 1), o(JITA, false, 400, 5, 1)]);
        assert_eq!(
            price_in_scope(&rows, Scope::Region, PriceSide::Sell),
            Some(Isk::from_hundredths(100))
        );
        assert_eq!(
            price_in_scope(&rows, Scope::NpcStations, PriceSide::Sell),
            Some(Isk::from_hundredths(400))
        );
    }

    #[test]
    fn location_scope_uses_only_that_location() {
        let rows = aggregate(&[o(JITA, false, 400, 5, 1), o(AMARR, false, 380, 5, 1)]);
        assert_eq!(
            price_in_scope(&rows, Scope::Location(JITA), PriceSide::Sell),
            Some(Isk::from_hundredths(400))
        );
        assert_eq!(
            price_in_scope(&rows, Scope::Location(STRUCTURE), PriceSide::Sell),
            None
        );
    }

    #[test]
    fn volumes_sum_per_side() {
        let rows = aggregate(&[o(JITA, false, 400, 5, 1), o(JITA, false, 410, 7, 1)]);
        assert_eq!(rows[0].sell_volume, 12);
        assert_eq!(rows[0].buy_volume, 0);
    }

    fn arb_order() -> impl Strategy<Value = OrderInput> {
        (
            prop_oneof![Just(JITA), Just(AMARR), Just(STRUCTURE)],
            any::<bool>(),
            1i64..1_000_000,
            0u32..100,
            1u32..5,
        )
            .prop_map(|(l, b, p, r, m)| o(l, b, p, r, m))
    }

    proptest! {
        #[test]
        fn aggregate_is_order_independent(
            orders in proptest::collection::vec(arb_order(), 0..40),
            rotate in 0usize..40,
        ) {
            let mut shuffled = orders.clone();
            shuffled.reverse();
            if !shuffled.is_empty() {
                let by = rotate % shuffled.len();
                shuffled.rotate_left(by);
            }
            prop_assert_eq!(aggregate(&orders), aggregate(&shuffled));
        }
    }
}
