use std::collections::HashMap;
use std::sync::Mutex;

use kernel::{DiscordUserId, UnixMillis};

const WINDOW_MS: i64 = 60_000;
/// When the map grows past this, entries from earlier windows are dropped.
const PRUNE_AT: usize = 10_000;

/// A fixed one-minute window per user, driven by the caller's clock.
pub struct RateLimiter {
    limit: u32,
    windows: Mutex<HashMap<u64, (i64, u32)>>,
}

impl RateLimiter {
    #[must_use]
    pub fn new(limit_per_minute: u32) -> Self {
        Self {
            limit: limit_per_minute,
            windows: Mutex::new(HashMap::new()),
        }
    }

    /// Records one request and returns whether it is allowed.
    pub fn allow(&self, user: DiscordUserId, now: UnixMillis) -> bool {
        let window = now.as_i64().div_euclid(WINDOW_MS);
        // A poisoned lock only means another thread panicked mid-update; the counts stay usable.
        let mut map = self
            .windows
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if map.len() >= PRUNE_AT {
            map.retain(|_, (w, _)| *w == window);
        }
        let entry = map.entry(user.get()).or_insert((window, 0));
        if entry.0 != window {
            *entry = (window, 0);
        }
        if entry.1 >= self.limit {
            return false;
        }
        entry.1 += 1;
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    fn u(n: u64) -> DiscordUserId {
        DiscordUserId::new(n)
    }

    #[test]
    fn allows_n_then_refuses_then_resets_next_minute() {
        let limiter = RateLimiter::new(3);
        let t = UnixMillis(120_000);
        assert!(limiter.allow(u(1), t) && limiter.allow(u(1), t) && limiter.allow(u(1), t));
        assert!(!limiter.allow(u(1), t));
        assert!(limiter.allow(u(2), t), "other users have their own budget");
        assert!(limiter.allow(u(1), UnixMillis(180_000)));
    }

    #[test]
    fn prunes_old_windows_when_the_map_is_large() {
        let limiter = RateLimiter::new(1);
        for n in 0..PRUNE_AT as u64 {
            limiter.allow(u(n), UnixMillis(0));
        }
        limiter.allow(u(u64::MAX), UnixMillis(WINDOW_MS * 5));
        assert!(limiter.windows.lock().unwrap().len() < PRUNE_AT);
    }

    proptest! {
        #[test]
        fn admits_exactly_the_limit_in_every_window(
            limit in 1u32..20,
            mut offsets in proptest::collection::vec(0i64..600_000, 1..200),
        ) {
            offsets.sort_unstable();
            let limiter = RateLimiter::new(limit);
            let mut asked: HashMap<i64, u32> = HashMap::new();
            let mut allowed: HashMap<i64, u32> = HashMap::new();
            for off in offsets {
                let window = off.div_euclid(WINDOW_MS);
                *asked.entry(window).or_default() += 1;
                if limiter.allow(u(1), UnixMillis(off)) {
                    *allowed.entry(window).or_default() += 1;
                }
            }
            for (window, asked) in asked {
                prop_assert_eq!(allowed.get(&window).copied().unwrap_or(0), asked.min(limit));
            }
        }
    }
}
