//! Local view of ESI's token buckets and error limit, fed by response headers.

use std::collections::HashMap;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use kernel::{Clock, UnixMillis};

/// ESI's floating rate-limit window.
const WINDOW: Duration = Duration::from_secs(15 * 60);
/// How soon a deferred caller should look again.
const RECHECK: Duration = Duration::from_secs(60);
/// Below this many remaining errors, every request waits (ESI bans at zero).
const ERROR_FLOOR: u32 = 10;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Permit {
    Go,
    /// Do not send before this time.
    WaitUntil(UnixMillis),
}

#[derive(Default)]
struct Group {
    /// `(remaining, observed_at)` from the last response.
    remaining: Option<(u32, UnixMillis)>,
    blocked_until: Option<UnixMillis>,
}

#[derive(Default)]
struct State {
    groups: HashMap<String, Group>,
    error_blocked_until: Option<UnixMillis>,
}

/// Shared between every ESI caller. Cheap to clone behind an `Arc`.
pub struct RateBudget {
    clock: Arc<dyn Clock>,
    reserve: u32,
    state: Mutex<State>,
}

impl RateBudget {
    #[must_use]
    pub fn new(clock: Arc<dyn Clock>, reserve: u32) -> Self {
        Self {
            clock,
            reserve,
            state: Mutex::new(State::default()),
        }
    }

    fn with<T>(&self, f: impl FnOnce(&mut State) -> T) -> T {
        // A poisoned lock only means another thread panicked mid-update; the data is plain.
        let mut guard = self
            .state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        f(&mut guard)
    }

    /// Records a response's `X-Ratelimit-Remaining` for `group`.
    pub fn record(&self, group: &str, remaining: u32) {
        let now = self.clock.now();
        self.with(|s| {
            s.groups.entry(group.to_owned()).or_default().remaining = Some((remaining, now));
        });
    }

    /// Records `X-ESI-Error-Limit-Remain` and `-Reset`; when few errors remain every group waits
    /// until the error window resets.
    pub fn record_error_limit(&self, remain: u32, reset: Duration) {
        let now = self.clock.now();
        self.with(|s| {
            s.error_blocked_until = (remain <= ERROR_FLOOR).then(|| now.plus(reset));
        });
    }

    /// Blocks `group` until `until` (after a 429).
    pub fn block_until(&self, group: &str, until: UnixMillis) {
        self.with(|s| {
            s.groups.entry(group.to_owned()).or_default().blocked_until = Some(until);
        });
    }

    /// Blocks every group until `until` (after a 420).
    pub fn block_all_until(&self, until: UnixMillis) {
        self.with(|s| s.error_blocked_until = Some(until));
    }

    /// May a request for `group` be sent now?
    #[must_use]
    pub fn permit(&self, group: &str) -> Permit {
        let now = self.clock.now();
        self.with(|s| {
            if let Some(until) = s.error_blocked_until.filter(|u| *u > now) {
                return Permit::WaitUntil(until);
            }
            let Some(g) = s.groups.get(group) else {
                return Permit::Go;
            };
            if let Some(until) = g.blocked_until.filter(|u| *u > now) {
                return Permit::WaitUntil(until);
            }
            if let Some((remaining, at)) = g.remaining {
                let reading_valid = now < at.plus(WINDOW);
                if remaining <= self.reserve && reading_valid {
                    let next = now.plus(RECHECK).min(at.plus(WINDOW));
                    return Permit::WaitUntil(next);
                }
            }
            Permit::Go
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use kernel::ManualClock;

    fn budget(reserve: u32) -> (Arc<ManualClock>, RateBudget) {
        let clock = Arc::new(ManualClock::new(UnixMillis(1_000_000)));
        let budget = RateBudget::new(clock.clone(), reserve);
        (clock, budget)
    }

    #[test]
    fn unknown_group_may_go() {
        let (_c, b) = budget(600);
        assert_eq!(b.permit("market-order"), Permit::Go);
    }

    #[test]
    fn at_or_below_reserve_waits_then_reading_expires() {
        let (clock, b) = budget(600);
        b.record("market-order", 600);
        assert_eq!(
            b.permit("market-order"),
            Permit::WaitUntil(UnixMillis(1_060_000))
        );
        b.record("market-order", 601);
        assert_eq!(b.permit("market-order"), Permit::Go);
        b.record("market-order", 10);
        clock.advance(WINDOW);
        assert_eq!(b.permit("market-order"), Permit::Go);
    }

    #[test]
    fn group_block_expires() {
        let (clock, b) = budget(0);
        b.block_until("history", UnixMillis(1_030_000));
        assert_eq!(
            b.permit("history"),
            Permit::WaitUntil(UnixMillis(1_030_000))
        );
        assert_eq!(b.permit("market-order"), Permit::Go);
        clock.advance(Duration::from_secs(31));
        assert_eq!(b.permit("history"), Permit::Go);
    }

    #[test]
    fn low_error_limit_blocks_every_group() {
        let (_c, b) = budget(0);
        b.record_error_limit(10, Duration::from_secs(20));
        assert_eq!(
            b.permit("market-order"),
            Permit::WaitUntil(UnixMillis(1_020_000))
        );
        assert_eq!(
            b.permit("history"),
            Permit::WaitUntil(UnixMillis(1_020_000))
        );
        b.record_error_limit(80, Duration::from_secs(20));
        assert_eq!(b.permit("history"), Permit::Go);
    }
}
