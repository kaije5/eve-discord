//! Appraisal of item exchanges against collected order depth (ADR 0031). Items received are
//! valued at the best bids (what they would fetch if sold), items given at the best asks (what
//! replacing them would cost). Every figure is an estimate and says what it is built from.

use kernel::{DepthQuote, DepthState, Freshness, TypeId, UnixMillis};

/// Which way an item moves for the character.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Side {
    Give,
    Receive,
}

/// What kind of stack an item is. Only plain stacks have a market price.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ItemKind {
    Stack,
    /// Assembled, or an original blueprint: not priced from market orders.
    Singleton,
    BlueprintCopy,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Basis {
    Bid,
    Ask,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct LineInput {
    pub type_id: TypeId,
    pub quantity: u64,
    pub side: Side,
    pub kind: ItemKind,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LineStatus {
    /// Every unit is covered by fresh order levels.
    Priced,
    /// Fewer units than the quantity are covered; the rest is unpriced, never guessed.
    Partial,
    /// A quote exists but is older than the freshness limit: not used.
    Stale,
    /// The market is collected and has no order on this side at the location.
    NoOrders,
    /// No complete snapshot of this market exists yet.
    NotCollected,
    /// The location is not an NPC station of the static data.
    UnknownLocation,
    /// Blueprint copy, original blueprint or assembled item.
    Unpriced,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct AppraisedLine {
    pub type_id: TypeId,
    pub quantity: u64,
    pub side: Side,
    pub basis: Basis,
    pub status: LineStatus,
    pub priced_quantity: u64,
    /// ISK hundredths for `priced_quantity` units.
    pub value: i64,
    /// More units exist beyond the stored levels at worse prices.
    pub ladder_cut: bool,
    pub observed_at: Option<UnixMillis>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Appraisal {
    pub lines: Vec<AppraisedLine>,
    /// Bids for the priced units of items received.
    pub receive_liquidation: i64,
    /// Asks for the priced units of items given.
    pub give_replacement: i64,
    /// The stated ISK terms, not estimates.
    pub isk_in: i64,
    pub isk_out: i64,
    /// Every line is fully priced from fresh data.
    pub complete: bool,
    /// `receive_liquidation + isk_in - give_replacement - isk_out`; only when `complete`.
    pub net_estimate: Option<i64>,
}

/// Walks `levels` for `quantity` units. Returns the units covered and their value, or `None`
/// when the value does not fit.
fn walk(levels: &[kernel::DepthLevel], quantity: u64) -> Option<(u64, i64)> {
    let mut left = quantity;
    let mut value: i128 = 0;
    for level in levels {
        if left == 0 {
            break;
        }
        let take = left.min(level.volume);
        value = value.checked_add(i128::from(level.price.hundredths()) * i128::from(take))?;
        left -= take;
    }
    Some((quantity - left, i64::try_from(value).ok()?))
}

fn unpriced(input: &LineInput, basis: Basis, status: LineStatus) -> AppraisedLine {
    AppraisedLine {
        type_id: input.type_id,
        quantity: input.quantity,
        side: input.side,
        basis,
        status,
        priced_quantity: 0,
        value: 0,
        ladder_cut: false,
        observed_at: None,
    }
}

/// Prices one line from the quote of its location: bids for items received, asks for items
/// given. Anything that cannot be priced honestly is named, never turned into zero.
#[must_use]
pub fn appraise_line(input: &LineInput, quote: &DepthQuote) -> AppraisedLine {
    let basis = match input.side {
        Side::Receive => Basis::Bid,
        Side::Give => Basis::Ask,
    };
    if input.kind != ItemKind::Stack {
        return unpriced(input, basis, LineStatus::Unpriced);
    }
    match quote.state {
        DepthState::UnknownLocation => {
            return unpriced(input, basis, LineStatus::UnknownLocation);
        }
        DepthState::NotCollected => return unpriced(input, basis, LineStatus::NotCollected),
        DepthState::Quoted => {}
    }
    let observed_at = quote.observed_at;
    let mut line = AppraisedLine {
        observed_at,
        ..unpriced(input, basis, LineStatus::Stale)
    };
    if quote.freshness != Freshness::Fresh {
        return line;
    }
    let (levels, truncated) = match basis {
        Basis::Bid => (&quote.bids, quote.bids_truncated),
        Basis::Ask => (&quote.asks, quote.asks_truncated),
    };
    if levels.is_empty() || input.quantity == 0 {
        line.status = LineStatus::NoOrders;
        return line;
    }
    let Some((priced_quantity, value)) = walk(levels, input.quantity) else {
        line.status = LineStatus::Unpriced;
        return line;
    };
    line.priced_quantity = priced_quantity;
    line.value = value;
    if priced_quantity == input.quantity {
        line.status = LineStatus::Priced;
    } else {
        line.status = LineStatus::Partial;
        line.ladder_cut = truncated;
    }
    line
}

/// Combines lines into one appraisal. The net estimate needs every line fully priced.
#[must_use]
pub fn appraise(lines: &[(LineInput, DepthQuote)], isk_in: i64, isk_out: i64) -> Appraisal {
    let lines: Vec<AppraisedLine> = lines
        .iter()
        .map(|(input, quote)| appraise_line(input, quote))
        .collect();
    let sum = |side: Side| {
        lines
            .iter()
            .filter(|l| l.side == side)
            .try_fold(0_i64, |acc, l| acc.checked_add(l.value))
    };
    let receive = sum(Side::Receive);
    let give = sum(Side::Give);
    let all_priced = !lines.is_empty() && lines.iter().all(|l| l.status == LineStatus::Priced);
    let net_estimate = match (all_priced, receive, give) {
        (true, Some(receive), Some(give)) => receive
            .checked_add(isk_in)
            .and_then(|v| v.checked_sub(give))
            .and_then(|v| v.checked_sub(isk_out)),
        _ => None,
    };
    Appraisal {
        receive_liquidation: receive.unwrap_or(0),
        give_replacement: give.unwrap_or(0),
        isk_in,
        isk_out,
        complete: net_estimate.is_some(),
        net_estimate,
        lines,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::{DepthLevel, DepthState, Freshness, Isk};
    use std::time::Duration;

    fn trit() -> TypeId {
        TypeId::new(34)
    }

    fn lvl(price: i64, volume: u64) -> DepthLevel {
        DepthLevel {
            price: Isk::from_hundredths(price),
            volume,
        }
    }

    fn quote(asks: Vec<DepthLevel>, bids: Vec<DepthLevel>) -> DepthQuote {
        DepthQuote {
            state: DepthState::Quoted,
            observed_at: Some(UnixMillis(77)),
            freshness: Freshness::Fresh,
            asks,
            bids,
            asks_truncated: false,
            bids_truncated: false,
        }
    }

    fn input(quantity: u64, side: Side) -> LineInput {
        LineInput {
            type_id: trit(),
            quantity,
            side,
            kind: ItemKind::Stack,
        }
    }

    #[test]
    fn received_items_use_bids_and_given_items_use_asks() {
        let q = quote(vec![lvl(500, 100)], vec![lvl(400, 100)]);
        let received = appraise_line(&input(10, Side::Receive), &q);
        assert_eq!((received.basis, received.value), (Basis::Bid, 4_000));
        let given = appraise_line(&input(10, Side::Give), &q);
        assert_eq!((given.basis, given.value), (Basis::Ask, 5_000));
        assert_eq!(received.status, LineStatus::Priced);
        assert_eq!(given.observed_at, Some(UnixMillis(77)));
    }

    #[test]
    fn a_quantity_walks_down_the_ladder_at_each_levels_own_price() {
        // Selling 15 into bids 10 @ 400 then 20 @ 390.
        let q = quote(vec![], vec![lvl(400, 10), lvl(390, 20)]);
        let line = appraise_line(&input(15, Side::Receive), &q);
        assert_eq!(line.value, 10 * 400 + 5 * 390);
        assert_eq!(
            (line.priced_quantity, line.status),
            (15, LineStatus::Priced)
        );
    }

    #[test]
    fn partial_depth_prices_only_what_the_book_covers() {
        let q = quote(vec![lvl(500, 4), lvl(510, 3)], vec![]);
        let line = appraise_line(&input(10, Side::Give), &q);
        assert_eq!(line.status, LineStatus::Partial);
        assert_eq!(line.priced_quantity, 7);
        assert_eq!(line.value, 4 * 500 + 3 * 510);
        assert!(!line.ladder_cut);
    }

    #[test]
    fn a_cut_ladder_is_reported_when_it_runs_out() {
        let mut q = quote(vec![lvl(500, 4)], vec![]);
        q.asks_truncated = true;
        let line = appraise_line(&input(10, Side::Give), &q);
        assert_eq!(line.status, LineStatus::Partial);
        assert!(line.ladder_cut);
        // A cut ladder that still covers the quantity is a full price.
        let covered = appraise_line(&input(3, Side::Give), &q);
        assert_eq!(covered.status, LineStatus::Priced);
        assert!(!covered.ladder_cut);
    }

    #[test]
    fn an_empty_side_is_no_price_never_zero() {
        let q = quote(vec![lvl(500, 4)], vec![]);
        let line = appraise_line(&input(2, Side::Receive), &q);
        assert_eq!(line.status, LineStatus::NoOrders);
        assert_eq!((line.priced_quantity, line.value), (0, 0));
    }

    #[test]
    fn a_stale_quote_is_shown_as_stale_and_not_used() {
        let mut q = quote(vec![lvl(500, 100)], vec![]);
        q.freshness = Freshness::Stale {
            age: Duration::from_secs(7_200),
        };
        let line = appraise_line(&input(2, Side::Give), &q);
        assert_eq!(line.status, LineStatus::Stale);
        assert_eq!((line.priced_quantity, line.value), (0, 0));
        assert_eq!(line.observed_at, Some(UnixMillis(77)));
    }

    #[test]
    fn missing_markets_are_named_not_priced() {
        let line = appraise_line(
            &input(1, Side::Give),
            &DepthQuote::without_prices(DepthState::UnknownLocation),
        );
        assert_eq!(line.status, LineStatus::UnknownLocation);
        let line = appraise_line(
            &input(1, Side::Give),
            &DepthQuote::without_prices(DepthState::NotCollected),
        );
        assert_eq!(line.status, LineStatus::NotCollected);
    }

    #[test]
    fn blueprint_copies_and_singletons_are_never_priced_from_orders() {
        let q = quote(vec![lvl(500, 100)], vec![lvl(400, 100)]);
        for kind in [ItemKind::BlueprintCopy, ItemKind::Singleton] {
            let line = appraise_line(
                &LineInput {
                    kind,
                    ..input(1, Side::Receive)
                },
                &q,
            );
            assert_eq!(line.status, LineStatus::Unpriced, "{kind:?}");
            assert_eq!(line.value, 0);
        }
    }

    #[test]
    fn a_price_that_overflows_is_unpriced() {
        let q = quote(vec![lvl(i64::MAX / 2, u64::MAX)], vec![]);
        let line = appraise_line(&input(u64::MAX, Side::Give), &q);
        assert_eq!(line.status, LineStatus::Unpriced);
    }

    #[test]
    fn the_net_estimate_exists_only_when_every_line_is_fully_priced() {
        let q = quote(vec![lvl(500, 100)], vec![lvl(400, 100)]);
        // Receive 10 (bid 400 -> 4_000) and give 4 (ask 500 -> 2_000); I pay 1_000, receive 300.
        let full = appraise(
            &[
                (input(10, Side::Receive), q.clone()),
                (input(4, Side::Give), q.clone()),
            ],
            300,
            1_000,
        );
        assert!(full.complete);
        assert_eq!(
            (full.receive_liquidation, full.give_replacement),
            (4_000, 2_000)
        );
        assert_eq!(full.net_estimate, Some(4_000 + 300 - 2_000 - 1_000));
        let partial = appraise(
            &[
                (input(10, Side::Receive), q.clone()),
                (input(400, Side::Give), q),
            ],
            300,
            1_000,
        );
        assert!(!partial.complete);
        assert_eq!(partial.net_estimate, None);
        // The subtotals still show what was priced.
        assert_eq!(partial.receive_liquidation, 4_000);
        assert_eq!(partial.give_replacement, 100 * 500);
    }

    #[test]
    fn no_lines_is_not_a_complete_appraisal() {
        let none = appraise(&[], 0, 0);
        assert!(!none.complete);
        assert_eq!(none.net_estimate, None);
    }

    #[test]
    fn swapping_the_role_swaps_bids_and_asks_for_the_same_goods() {
        // The same 10 units: received they are worth the bid, given the ask.
        let q = quote(vec![lvl(500, 100)], vec![lvl(400, 100)]);
        let issuer_gives = appraise(&[(input(10, Side::Give), q.clone())], 0, 0);
        let acceptor_gets = appraise(&[(input(10, Side::Receive), q)], 0, 0);
        assert_eq!(issuer_gives.give_replacement, 5_000);
        assert_eq!(acceptor_gets.receive_liquidation, 4_000);
    }
}
