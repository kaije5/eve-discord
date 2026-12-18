//! Pure trip rules: what fits, what a hold accepts, how old an exit report is and where a trip
//! stands. No I/O, no clock: callers pass the time in.

use std::time::Duration;

use kernel::{ExitState, Leg, RouteNote, TripPhase, TypeId, UnixMillis};

/// The quantities of one line, as the phase and custody rules need them.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct LineState {
    pub leg: Leg,
    pub quantity: u64,
    pub allocated: bool,
    pub collected: u64,
    pub delivered: u64,
    pub returned: u64,
    pub lost: u64,
}

impl LineState {
    fn resolved(&self) -> u64 {
        self.delivered
            .saturating_add(self.returned)
            .saturating_add(self.lost)
    }
}

/// Whole units of `unit_volume` that fit the space left in a hold. `None` when the unit volume
/// is zero: a volume of zero is treated as unknown, never as "fits without limit".
#[must_use]
pub fn fit(capacity: u64, used: u64, unit_volume: u64) -> Option<u64> {
    if unit_volume == 0 {
        return None;
    }
    Some(capacity.saturating_sub(used) / unit_volume)
}

/// Whether a hold takes an item. `None` is a general hold; a specialised hold takes only the
/// types on its list, so a gas hold is never assumed to carry anything else.
#[must_use]
pub fn hold_accepts(accepted: Option<&[TypeId]>, type_id: TypeId) -> bool {
    accepted.is_none_or(|list| list.contains(&type_id))
}

/// Fresh while the report is no older than `limit`. A report dated after `now` (clock skew) is
/// fresh: it is not evidence of age.
#[must_use]
pub fn exit_state(reported_at: UnixMillis, now: UnixMillis, limit: Duration) -> ExitState {
    let age = u128::try_from(now.0.saturating_sub(reported_at.0)).unwrap_or(0);
    if age > limit.as_millis() {
        ExitState::Stale
    } else {
        ExitState::Fresh
    }
}

/// Only crossings the pilot recorded count; an unknown number never blocks.
#[must_use]
pub fn needs_fresh_exit(outbound: RouteNote, inbound: RouteNote) -> bool {
    [outbound, inbound]
        .iter()
        .any(|leg| leg.wormhole_crossings.is_some_and(|n| n > 0))
}

/// Collected units that are neither delivered, returned nor lost.
#[must_use]
pub fn custody_open(lines: &[LineState]) -> bool {
    lines.iter().any(|l| l.collected > l.resolved())
}

/// Where a trip stands. Derived so it cannot disagree with its lines.
#[must_use]
pub fn trip_phase(cancelled: bool, lines: &[LineState]) -> TripPhase {
    if cancelled {
        return TripPhase::Cancelled;
    }
    let outbound_ready = lines
        .iter()
        .filter(|l| l.leg == Leg::Outbound)
        .all(|l| l.allocated);
    let collected: u64 = lines.iter().map(|l| l.collected).sum();
    // Once goods have moved the trip never goes back to draft, even if a line is added later.
    if lines.is_empty() || (!outbound_ready && collected == 0) {
        return TripPhase::Draft;
    }
    let planned: u64 = lines.iter().map(|l| l.quantity).sum();
    let resolved: u64 = lines.iter().map(LineState::resolved).sum();
    if collected == 0 {
        TripPhase::Allocated
    } else if collected == planned && resolved == collected {
        TripPhase::Reconciled
    } else if resolved > 0 {
        TripPhase::PartiallyDelivered
    } else if collected == planned {
        TripPhase::InTransit
    } else {
        TripPhase::PartiallyPickedUp
    }
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use kernel::{ExitState, Leg, RouteNote, TripPhase, TypeId, UnixMillis};
    use proptest::prelude::*;

    use super::*;

    fn line(leg: Leg, quantity: u64, allocated: bool, collected: u64, resolved: u64) -> LineState {
        LineState {
            leg,
            quantity,
            allocated,
            collected,
            delivered: resolved,
            returned: 0,
            lost: 0,
        }
    }

    #[test]
    fn fit_counts_whole_units_in_the_remaining_space() {
        // 1_000 m³ hold, 400 m³ used, 3 m³ per unit: 200 units fit.
        assert_eq!(fit(1_000_000_000, 400_000_000, 3_000_000), Some(200));
        assert_eq!(
            fit(1_000, 2_000, 1),
            Some(0),
            "an overfull hold fits nothing"
        );
    }

    #[test]
    fn fit_is_unknown_for_a_zero_volume() {
        assert_eq!(fit(1_000, 0, 0), None);
    }

    #[test]
    fn a_general_hold_accepts_any_type_and_a_specialised_hold_only_its_list() {
        let gas = TypeId::new(25_268);
        let wrap = TypeId::new(81_143);
        assert!(hold_accepts(None, wrap));
        assert!(hold_accepts(Some(&[gas]), gas));
        assert!(
            !hold_accepts(Some(&[gas]), wrap),
            "a gas hold must not be assumed to accept anything else"
        );
        assert!(
            !hold_accepts(Some(&[]), gas),
            "an empty list accepts nothing"
        );
    }

    #[test]
    fn exit_is_fresh_up_to_the_limit_and_stale_after_it() {
        let limit = Duration::from_secs(4 * 3600);
        let at = UnixMillis(1_000_000);
        assert_eq!(exit_state(at, at.plus(limit), limit), ExitState::Fresh);
        assert_eq!(
            exit_state(at, UnixMillis(at.0 + 4 * 3600 * 1000 + 1), limit),
            ExitState::Stale
        );
        // A report from the future (clock skew) is not treated as stale.
        assert_eq!(
            exit_state(UnixMillis(2_000), UnixMillis(1_000), limit),
            ExitState::Fresh
        );
    }

    #[test]
    fn only_recorded_wormhole_crossings_need_a_fresh_exit() {
        let none = RouteNote::default();
        let gates = RouteNote {
            gate_jumps: Some(9),
            wormhole_crossings: Some(0),
        };
        let hole = RouteNote {
            gate_jumps: None,
            wormhole_crossings: Some(2),
        };
        assert!(!needs_fresh_exit(none, none));
        assert!(!needs_fresh_exit(gates, gates));
        assert!(needs_fresh_exit(gates, hole));
        assert!(needs_fresh_exit(hole, none));
    }

    #[test]
    fn trip_phase_walks_from_draft_to_reconciled() {
        let phase = |lines: &[LineState], cancelled| trip_phase(cancelled, lines);
        assert_eq!(phase(&[], false), TripPhase::Draft);
        assert_eq!(
            phase(&[line(Leg::Outbound, 10, false, 0, 0)], false),
            TripPhase::Draft
        );
        assert_eq!(
            phase(&[line(Leg::Outbound, 10, true, 0, 0)], false),
            TripPhase::Allocated
        );
        let two = |a: u64, b: u64| {
            [
                line(Leg::Outbound, 10, true, a, 0),
                line(Leg::Return, 5, false, b, 0),
            ]
        };
        assert_eq!(phase(&two(10, 0), false), TripPhase::PartiallyPickedUp);
        assert_eq!(phase(&two(10, 5), false), TripPhase::InTransit);
        let mut part = two(10, 5);
        part[1].delivered = 2;
        assert_eq!(phase(&part, false), TripPhase::PartiallyDelivered);
        part[0].delivered = 10;
        part[1].delivered = 5;
        assert_eq!(phase(&part, false), TripPhase::Reconciled);
        assert_eq!(phase(&part, true), TripPhase::Cancelled);
    }

    #[test]
    fn a_line_added_after_collection_does_not_send_the_trip_back_to_draft() {
        let lines = [
            line(Leg::Outbound, 10, true, 10, 0),
            line(Leg::Outbound, 5, false, 0, 0),
        ];
        assert_eq!(trip_phase(false, &lines), TripPhase::PartiallyPickedUp);
    }

    #[test]
    fn a_return_only_trip_has_nothing_to_allocate() {
        let lines = [line(Leg::Return, 5, false, 0, 0)];
        assert_eq!(trip_phase(false, &lines), TripPhase::Allocated);
    }

    #[test]
    fn custody_is_open_while_collected_units_are_unresolved() {
        let mut l = line(Leg::Outbound, 10, true, 10, 0);
        assert!(custody_open(&[l]));
        l.delivered = 6;
        l.returned = 2;
        assert!(custody_open(&[l]));
        l.lost = 2;
        assert!(!custody_open(&[l]));
    }

    proptest! {
        #[test]
        fn fit_never_exceeds_the_remaining_space(cap in 0u64..1_000_000, used in 0u64..2_000_000, unit in 1u64..10_000) {
            let n = fit(cap, used, unit).unwrap();
            prop_assert!(n * unit <= cap.saturating_sub(used));
            prop_assert!((n + 1) * unit > cap.saturating_sub(used));
        }
    }
}
