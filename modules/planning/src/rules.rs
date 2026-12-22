//! Pure planning rules. No PostgreSQL, clock or port types.

use std::collections::{HashMap, HashSet};

use kernel::{GroupKey, LinePolicy, StockSource, TypeId, UnixMillis};

/// One input of a goal as the rules see it.
#[derive(Debug, Clone)]
pub struct LineInput {
    pub line_no: u32,
    pub type_id: TypeId,
    pub quantity: u64,
    pub policy: LinePolicy,
    /// Units received through confirmed pickups and delivered trip lines.
    pub received: u64,
    /// Units the linked industry plan holds reserved for this input.
    pub reserved_by_plan: u64,
    /// A committed pickup was missed; no forecast is used until the pilot replans.
    pub blocked: bool,
}

#[derive(Debug, Clone)]
pub struct GoalInput {
    pub id: String,
    pub source: StockSource,
    pub location_id: u64,
    /// The linked job took its inputs: nothing is needed and nothing is claimed.
    pub consumed: bool,
    pub lines: Vec<LineInput>,
}

/// A forecast pool for one type: the amount and the earliest end of the forecasts in it.
#[derive(Debug, Clone, Copy)]
pub struct Forecast {
    pub amount: u64,
    pub until: Option<UnixMillis>,
}

/// What the goals of one workspace compete for. Goals claim from it in creation order.
#[derive(Debug, Clone, Default)]
pub struct Pools {
    /// Free stock per group (inventory's `available`).
    pub stock: HashMap<GroupKey, u64>,
    pub forecast: HashMap<TypeId, Forecast>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Position {
    pub line_no: u32,
    pub needed_now: u64,
    pub expected_locally: u64,
    pub still_to_buy: u64,
    /// The pickup is due when the forecast used ends.
    pub due_at: Option<UnixMillis>,
}

/// Splits each line of the goal into stock, forecast and purchase and takes what it uses from
/// the pools. `needed_now + expected_locally + still_to_buy == quantity` for every line of an
/// unconsumed goal.
///
/// Goods received but not yet in stock, and the same goods once stock shows them, would be
/// counted twice by a sum; the larger of the two counts instead, which can only under-promise.
/// The covered units are taken from the stock pool in both cases.
pub fn partition(pools: &mut Pools, goal: &GoalInput) -> Vec<Position> {
    goal.lines
        .iter()
        .map(|line| {
            if goal.consumed {
                return Position {
                    line_no: line.line_no,
                    needed_now: 0,
                    expected_locally: 0,
                    still_to_buy: 0,
                    due_at: None,
                };
            }
            let key = GroupKey {
                source: goal.source,
                location_id: goal.location_id,
                type_id: line.type_id,
            };
            let free = pools.stock.get(&key).copied().unwrap_or(0);
            let in_stock = free.saturating_add(line.reserved_by_plan);
            let covered = line.quantity.min(line.received.max(in_stock));
            // Received goods that already show in stock are the same units: claim them from the
            // pool either way, so a later goal cannot count them again.
            let claim = covered.saturating_sub(line.reserved_by_plan).min(free);
            if let Some(entry) = pools.stock.get_mut(&key) {
                *entry = entry.saturating_sub(claim);
            }
            let remaining = line.quantity - covered;
            let (expected, due_at) = match pools.forecast.get_mut(&line.type_id) {
                Some(f) if line.policy == LinePolicy::Wait && !line.blocked && remaining > 0 => {
                    let take = remaining.min(f.amount);
                    f.amount -= take;
                    (take, if take > 0 { f.until } else { None })
                }
                _ => (0, None),
            };
            Position {
                line_no: line.line_no,
                needed_now: covered,
                expected_locally: expected,
                still_to_buy: remaining - expected,
                due_at,
            }
        })
        .collect()
}

/// True when `start` can be reached again from its own inputs: a recipe cycle across goals.
/// `edges` maps a product to the types its goal needs.
#[must_use]
pub fn creates_cycle(edges: &HashMap<TypeId, Vec<TypeId>>, start: TypeId) -> bool {
    let mut seen: HashSet<TypeId> = HashSet::new();
    let mut stack: Vec<TypeId> = edges.get(&start).cloned().unwrap_or_default();
    while let Some(t) = stack.pop() {
        if t == start {
            return true;
        }
        if seen.insert(t) {
            if let Some(next) = edges.get(&t) {
                stack.extend(next.iter().copied());
            }
        }
    }
    false
}

/// Units of delivered surplus not yet exported. Output that is finished but not delivered is
/// `None` and counts as nothing.
#[must_use]
pub fn export_limit(delivered: Option<u64>, units: u64, exported: u64) -> u64 {
    delivered
        .unwrap_or(0)
        .saturating_sub(units)
        .saturating_sub(exported)
}
#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use kernel::{EveCharacterId, GroupKey, LinePolicy, StockSource, TypeId, UnixMillis};

    use super::*;

    const LOC: u64 = 60_000_004;

    fn group(t: u32) -> GroupKey {
        GroupKey {
            source: StockSource::Character(EveCharacterId::new(1)),
            location_id: LOC,
            type_id: TypeId::new(t),
        }
    }

    fn line(no: u32, t: u32, quantity: u64, policy: LinePolicy) -> LineInput {
        LineInput {
            line_no: no,
            type_id: TypeId::new(t),
            quantity,
            policy,
            received: 0,
            reserved_by_plan: 0,
            blocked: false,
        }
    }

    fn goal(id: &str, lines: Vec<LineInput>) -> GoalInput {
        GoalInput {
            id: id.into(),
            source: StockSource::Character(EveCharacterId::new(1)),
            location_id: LOC,
            consumed: false,
            lines,
        }
    }

    fn pools(stock: &[(u32, u64)], forecast: &[(u32, u64, Option<i64>)]) -> Pools {
        Pools {
            stock: stock.iter().map(|(t, a)| (group(*t), *a)).collect(),
            forecast: forecast
                .iter()
                .map(|(t, a, u)| {
                    (
                        TypeId::new(*t),
                        Forecast {
                            amount: *a,
                            until: u.map(UnixMillis),
                        },
                    )
                })
                .collect(),
        }
    }

    #[test]
    fn need_splits_into_stock_forecast_and_purchase() {
        let mut p = pools(&[(10, 30)], &[(10, 50, Some(900))]);
        let out = partition(&mut p, &goal("g", vec![line(1, 10, 100, LinePolicy::Wait)]));
        assert_eq!(
            (
                out[0].needed_now,
                out[0].expected_locally,
                out[0].still_to_buy
            ),
            (30, 50, 20)
        );
        assert_eq!(out[0].due_at, Some(UnixMillis(900)));
    }

    #[test]
    fn received_goods_that_show_in_stock_are_not_counted_by_the_next_goal() {
        let mut p = pools(&[(10, 50)], &[]);
        let mut first = line(1, 10, 50, LinePolicy::Buy);
        first.received = 50;
        let one = partition(&mut p, &goal("a", vec![first]));
        assert_eq!(one[0].needed_now, 50);
        let two = partition(&mut p, &goal("b", vec![line(1, 10, 50, LinePolicy::Buy)]));
        assert_eq!((two[0].needed_now, two[0].still_to_buy), (0, 50));
    }

    #[test]
    fn buy_policy_ignores_the_forecast() {
        let mut p = pools(&[], &[(10, 50, None)]);
        let out = partition(&mut p, &goal("g", vec![line(1, 10, 40, LinePolicy::Buy)]));
        assert_eq!(
            (
                out[0].needed_now,
                out[0].expected_locally,
                out[0].still_to_buy
            ),
            (0, 0, 40)
        );
    }

    #[test]
    fn a_blocked_line_gets_no_forecast() {
        let mut p = pools(&[], &[(10, 50, None)]);
        let mut l = line(1, 10, 40, LinePolicy::Wait);
        l.blocked = true;
        let out = partition(&mut p, &goal("g", vec![l]));
        assert_eq!(out[0].expected_locally, 0);
        assert_eq!(out[0].still_to_buy, 40);
    }

    #[test]
    fn goods_in_hand_and_stock_are_never_added_together() {
        // 50 received, not yet in stock: counts once.
        let mut p = pools(&[(10, 0)], &[]);
        let mut l = line(1, 10, 100, LinePolicy::Buy);
        l.received = 50;
        let out = partition(&mut p, &goal("g", vec![l.clone()]));
        assert_eq!((out[0].needed_now, out[0].still_to_buy), (50, 50));
        // The same 50 now also show in stock (80 = 30 old + 50 received): the larger one counts.
        let mut p = pools(&[(10, 80)], &[]);
        let out = partition(&mut p, &goal("g", vec![l]));
        assert_eq!((out[0].needed_now, out[0].still_to_buy), (80, 20));
    }

    #[test]
    fn units_a_plan_reserved_count_as_in_hand() {
        let mut p = pools(&[(10, 0)], &[]);
        let mut l = line(1, 10, 40, LinePolicy::Buy);
        l.reserved_by_plan = 40;
        let out = partition(&mut p, &goal("g", vec![l]));
        assert_eq!((out[0].needed_now, out[0].still_to_buy), (40, 0));
    }

    #[test]
    fn goals_compete_for_one_pool_in_order() {
        let mut p = pools(&[(10, 60)], &[(10, 25, None)]);
        let a = partition(&mut p, &goal("a", vec![line(1, 10, 50, LinePolicy::Wait)]));
        let b = partition(&mut p, &goal("b", vec![line(1, 10, 50, LinePolicy::Wait)]));
        assert_eq!(
            (a[0].needed_now, a[0].expected_locally, a[0].still_to_buy),
            (50, 0, 0)
        );
        assert_eq!(
            (b[0].needed_now, b[0].expected_locally, b[0].still_to_buy),
            (10, 25, 15)
        );
    }

    #[test]
    fn a_consumed_goal_needs_nothing_and_claims_nothing() {
        let mut p = pools(&[(10, 60)], &[(10, 25, None)]);
        let mut g = goal("a", vec![line(1, 10, 50, LinePolicy::Wait)]);
        g.consumed = true;
        let out = partition(&mut p, &g);
        assert_eq!(
            (
                out[0].needed_now,
                out[0].expected_locally,
                out[0].still_to_buy
            ),
            (0, 0, 0)
        );
        assert_eq!(p.stock[&group(10)], 60);
        assert_eq!(p.forecast[&TypeId::new(10)].amount, 25);
    }

    #[test]
    fn a_product_that_needs_itself_through_another_goal_is_a_cycle() {
        let mut edges: HashMap<TypeId, Vec<TypeId>> = HashMap::new();
        edges.insert(TypeId::new(1), vec![TypeId::new(2)]);
        edges.insert(TypeId::new(2), vec![TypeId::new(3)]);
        assert!(!creates_cycle(&edges, TypeId::new(1)));
        edges.insert(TypeId::new(3), vec![TypeId::new(1)]);
        assert!(creates_cycle(&edges, TypeId::new(1)));
        edges.clear();
        edges.insert(TypeId::new(5), vec![TypeId::new(5)]);
        assert!(creates_cycle(&edges, TypeId::new(5)));
    }

    #[test]
    fn only_delivered_surplus_can_be_exported() {
        assert_eq!(export_limit(None, 10, 0), 0, "finished but undelivered");
        assert_eq!(export_limit(Some(10), 10, 0), 0);
        assert_eq!(export_limit(Some(14), 10, 0), 4);
        assert_eq!(export_limit(Some(14), 10, 3), 1);
        assert_eq!(export_limit(Some(14), 10, 9), 0);
    }

    proptest::proptest! {
        #[test]
        fn the_three_amounts_always_add_up_to_the_need(
            need in 1u64..10_000, stock in 0u64..10_000, forecast in 0u64..10_000,
            received in 0u64..10_000, reserved in 0u64..10_000, wait in proptest::bool::ANY,
        ) {
            let mut p = pools(&[(10, stock)], &[(10, forecast, None)]);
            let mut l = line(1, 10, need, if wait { LinePolicy::Wait } else { LinePolicy::Buy });
            l.received = received;
            l.reserved_by_plan = reserved;
            let out = partition(&mut p, &goal("g", vec![l]));
            proptest::prop_assert_eq!(out[0].needed_now + out[0].expected_locally + out[0].still_to_buy, need);
            proptest::prop_assert!(p.stock[&group(10)] <= stock);
            proptest::prop_assert!(p.forecast[&TypeId::new(10)].amount <= forecast);
        }
    }
}
