//! Price ladders: the best levels of each location's order book (ADR 0031). Same eligibility as
//! [`super::aggregate`]: orders with units left, and buy orders only when a one-unit seller can
//! fill them, so bids are a lower bound.

use std::collections::BTreeMap;

use kernel::Isk;

use super::OrderInput;

/// Levels kept per side per location.
pub const MAX_LEVELS: usize = 10;

/// One price and the units offered or wanted at exactly that price.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Level {
    pub price: Isk,
    pub volume: u64,
}

/// The kept levels of one location. Asks run cheapest first, bids highest first.
#[derive(Debug, Clone, PartialEq, Eq, Default)]
pub struct LocationLadder {
    pub location_id: u64,
    pub asks: Vec<Level>,
    pub bids: Vec<Level>,
    /// More distinct prices existed than were kept.
    pub asks_truncated: bool,
    pub bids_truncated: bool,
}

fn eligible(order: &OrderInput) -> bool {
    order.volume_remain > 0 && (!order.is_buy || order.min_volume <= 1)
}

/// The kept levels of one side, best first, and whether more existed.
fn cut(prices: BTreeMap<Isk, u64>, best_is_highest: bool) -> (Vec<Level>, bool) {
    let mut levels: Vec<Level> = prices
        .into_iter()
        .map(|(price, volume)| Level { price, volume })
        .collect();
    if best_is_highest {
        levels.reverse();
    }
    let truncated = levels.len() > MAX_LEVELS;
    levels.truncate(MAX_LEVELS);
    (levels, truncated)
}

/// One ladder per location with at least one eligible order, sorted by `location_id`.
#[must_use]
pub fn ladders(orders: &[OrderInput]) -> Vec<LocationLadder> {
    type Side = BTreeMap<Isk, u64>;
    let mut books: BTreeMap<u64, (Side, Side)> = BTreeMap::new();
    for order in orders.iter().filter(|o| eligible(o)) {
        let (asks, bids) = books.entry(order.location_id).or_default();
        let side = if order.is_buy { bids } else { asks };
        *side.entry(order.price).or_insert(0) += u64::from(order.volume_remain);
    }
    books
        .into_iter()
        .map(|(location_id, (asks, bids))| {
            let (asks, asks_truncated) = cut(asks, false);
            let (bids, bids_truncated) = cut(bids, true);
            LocationLadder {
                location_id,
                asks,
                bids,
                asks_truncated,
                bids_truncated,
            }
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    const JITA: u64 = 60_003_760;
    const AMARR: u64 = 60_008_494;

    fn o(location: u64, buy: bool, price: i64, remain: u32, min_volume: u32) -> OrderInput {
        OrderInput {
            location_id: location,
            is_buy: buy,
            price: Isk::from_hundredths(price),
            volume_remain: remain,
            min_volume,
        }
    }

    fn lv(price: i64, volume: u64) -> Level {
        Level {
            price: Isk::from_hundredths(price),
            volume,
        }
    }

    #[test]
    fn equal_prices_merge_and_sides_are_ordered_best_first() {
        let got = ladders(&[
            o(JITA, false, 400, 10, 1),
            o(JITA, false, 380, 5, 1),
            o(JITA, false, 400, 7, 1),
            o(JITA, true, 350, 3, 1),
            o(JITA, true, 360, 4, 1),
        ]);
        assert_eq!(got.len(), 1);
        assert_eq!(got[0].asks, vec![lv(380, 5), lv(400, 17)]);
        assert_eq!(got[0].bids, vec![lv(360, 4), lv(350, 3)]);
        assert!(!got[0].asks_truncated && !got[0].bids_truncated);
    }

    #[test]
    fn locations_do_not_mix() {
        let got = ladders(&[o(AMARR, false, 380, 1, 1), o(JITA, false, 400, 1, 1)]);
        assert_eq!(
            got.iter().map(|l| l.location_id).collect::<Vec<_>>(),
            vec![JITA, AMARR]
        );
        assert_eq!(got[0].asks, vec![lv(400, 1)]);
    }

    #[test]
    fn buy_orders_with_a_minimum_volume_are_left_out() {
        let got = ladders(&[o(JITA, true, 360, 100, 5), o(JITA, true, 350, 10, 1)]);
        assert_eq!(got[0].bids, vec![lv(350, 10)]);
        let got = ladders(&[o(JITA, false, 400, 3, 9)]);
        assert_eq!(got[0].asks, vec![lv(400, 3)]);
    }

    #[test]
    fn empty_orders_are_ignored() {
        assert!(ladders(&[o(JITA, false, 400, 0, 1)]).is_empty());
    }

    #[test]
    fn only_the_best_ten_levels_are_kept_and_the_cut_is_flagged() {
        let orders: Vec<_> = (1..=12)
            .flat_map(|i| {
                [
                    o(JITA, false, 1000 + i, 1, 1),
                    o(JITA, true, 1000 - i, 1, 1),
                ]
            })
            .collect();
        let got = &ladders(&orders)[0];
        assert_eq!(got.asks.len(), MAX_LEVELS);
        assert_eq!(got.asks[0], lv(1001, 1));
        assert_eq!(got.asks[9], lv(1010, 1));
        assert_eq!(got.bids[0], lv(999, 1));
        assert!(got.asks_truncated && got.bids_truncated);
        let exact: Vec<_> = (1..=10).map(|i| o(JITA, false, 1000 + i, 1, 1)).collect();
        assert!(!ladders(&exact)[0].asks_truncated);
    }

    proptest! {
        #[test]
        fn ladders_agree_with_the_best_price_rows(
            specs in proptest::collection::vec(
                (0u64..3, any::<bool>(), 1i64..50, 0u32..20, 1u32..4), 0..60)
        ) {
            let orders: Vec<_> = specs
                .iter()
                .map(|&(l, buy, p, v, m)| o(JITA + l, buy, p, v, m))
                .collect();
            let best = super::super::aggregate(&orders);
            let ladders = ladders(&orders);
            prop_assert_eq!(best.len(), ladders.len());
            for (row, ladder) in best.iter().zip(&ladders) {
                prop_assert_eq!(row.location_id, ladder.location_id);
                prop_assert_eq!(row.best_sell, ladder.asks.first().map(|l| l.price));
                prop_assert_eq!(row.best_buy, ladder.bids.first().map(|l| l.price));
                let kept: u64 = ladder.asks.iter().map(|l| l.volume).sum();
                prop_assert!(kept <= row.sell_volume);
                prop_assert!(ladder.asks.windows(2).all(|w| w[0].price < w[1].price));
                prop_assert!(ladder.bids.windows(2).all(|w| w[0].price > w[1].price));
                if !ladder.asks_truncated {
                    prop_assert_eq!(kept, row.sell_volume);
                }
            }
        }
    }
}
