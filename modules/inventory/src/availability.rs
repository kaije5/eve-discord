//! What is available: eligible confirmed stock less allocations still represented in it, less
//! protected floors, never below zero. Pure; the store loads the states.

use kernel::{Availability, GroupKey, UnixMillis};

/// What the store knows about one group at one moment.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GroupState {
    pub key: GroupKey,
    /// Confirmed on-hand units that can be used.
    pub eligible: u64,
    /// When `eligible` was observed (snapshot commit or manual entry update).
    pub observed_at: UnixMillis,
    pub active_reserved: u64,
    /// Units of consumed reservations that the latest observation predates: the goods may still
    /// be counted in `eligible`, so they stay deducted until the next observation.
    pub consumed_pending: u64,
}

/// The availability of every state of one type. `floor` is the workspace's protected quantity
/// for the type; it is taken from the groups with the most free units first.
#[must_use]
pub fn compute(states: Vec<GroupState>, floor: u64) -> Vec<(GroupKey, Availability)> {
    struct Row {
        key: GroupKey,
        eligible: u64,
        reserved: u64,
        free: u64,
        deficit: u64,
    }
    let rows: Vec<Row> = states
        .into_iter()
        .map(|s| {
            let reserved = s.active_reserved.saturating_add(s.consumed_pending);
            // Only the part of a reservation still represented in on-hand stock is deducted;
            // the rest is a deficit.
            let represented = reserved.min(s.eligible);
            Row {
                key: s.key,
                eligible: s.eligible,
                reserved,
                free: s.eligible - represented,
                deficit: reserved - represented,
            }
        })
        .collect();
    let mut order: Vec<usize> = (0..rows.len()).collect();
    order.sort_by(|a, b| {
        rows[*b]
            .free
            .cmp(&rows[*a].free)
            .then(rows[*a].key.cmp(&rows[*b].key))
    });
    let mut protected = vec![0u64; rows.len()];
    let mut remaining = floor;
    for i in order {
        let take = remaining.min(rows[i].free);
        protected[i] = take;
        remaining -= take;
    }
    rows.iter()
        .zip(protected)
        .map(|(row, floor_share)| {
            (
                row.key,
                Availability {
                    eligible: row.eligible,
                    reserved: row.reserved,
                    floor: floor_share,
                    available: row.free - floor_share,
                    deficit: row.deficit,
                },
            )
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use kernel::{EveCharacterId, GroupKey, StockSource, TypeId, UnixMillis};

    use super::*;

    fn character_a() -> StockSource {
        StockSource::Character(EveCharacterId::new(1))
    }

    fn key(source: StockSource, location: u64) -> GroupKey {
        GroupKey {
            source,
            location_id: location,
            type_id: TypeId::new(34),
        }
    }

    fn state(k: GroupKey, eligible: u64, active: u64, pending: u64) -> GroupState {
        GroupState {
            key: k,
            eligible,
            observed_at: UnixMillis(10),
            active_reserved: active,
            consumed_pending: pending,
        }
    }

    fn one(states: Vec<GroupState>, floor: u64, k: GroupKey) -> kernel::Availability {
        compute(states, floor)
            .into_iter()
            .find(|(key, _)| *key == k)
            .unwrap()
            .1
    }

    #[test]
    fn plain_stock_is_all_available() {
        let k = key(character_a(), 1);
        let a = one(vec![state(k, 100, 0, 0)], 0, k);
        assert_eq!(
            (a.eligible, a.available, a.reserved, a.deficit),
            (100, 100, 0, 0)
        );
    }

    #[test]
    fn available_subtracts_reservations_and_floor() {
        let k = key(character_a(), 1);
        let a = one(vec![state(k, 100, 30, 0)], 20, k);
        assert_eq!(
            (a.reserved, a.floor, a.available, a.deficit),
            (30, 20, 50, 0)
        );
    }

    #[test]
    fn consumed_but_not_yet_observed_still_counts() {
        let k = key(character_a(), 1);
        let a = one(vec![state(k, 100, 10, 15)], 0, k);
        assert_eq!((a.reserved, a.available), (25, 75));
    }

    #[test]
    fn never_below_zero() {
        let k = key(character_a(), 1);
        let a = one(vec![state(k, 10, 4, 0)], 50, k);
        assert_eq!(a.available, 0);
        assert_eq!(a.floor, 6);
    }

    #[test]
    fn deficit_is_reported_separately_and_not_deducted_twice() {
        let k = key(character_a(), 1);
        // 6 were reserved but only 4 are still on hand.
        let a = one(vec![state(k, 4, 6, 0)], 0, k);
        assert_eq!((a.available, a.deficit, a.reserved), (0, 2, 6));
    }

    #[test]
    fn floor_is_taken_from_the_largest_free_group_first() {
        let big = key(character_a(), 1);
        let small = key(StockSource::Manual, 2);
        let all = compute(vec![state(big, 100, 0, 0), state(small, 10, 0, 0)], 30);
        let get = |k| all.iter().find(|(key, _)| *key == k).unwrap().1;
        assert_eq!(get(big).available, 70);
        assert_eq!(get(small).available, 10);
        assert_eq!(get(big).floor, 30);
        assert_eq!(get(small).floor, 0);
    }

    #[test]
    fn floor_spills_over_to_the_next_group() {
        let big = key(character_a(), 1);
        let small = key(StockSource::Manual, 2);
        let all = compute(vec![state(big, 20, 0, 0), state(small, 10, 0, 0)], 25);
        let get = |k| all.iter().find(|(key, _)| *key == k).unwrap().1;
        assert_eq!((get(big).available, get(small).available), (0, 5));
    }

    #[test]
    fn groups_of_other_types_are_not_mixed() {
        // The caller passes one type at a time; compute trusts that.
        let k = key(character_a(), 1);
        assert_eq!(compute(vec![state(k, 5, 0, 0)], 0).len(), 1);
    }
}
