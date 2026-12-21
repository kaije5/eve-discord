use std::sync::atomic::{AtomicI64, Ordering};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use serde::{Deserialize, Serialize};

/// A UTC instant as milliseconds since the Unix epoch. Stored as `BIGINT` in PostgreSQL.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(transparent)]
pub struct UnixMillis(pub i64);

impl UnixMillis {
    /// Adds a duration, saturating at `i64::MAX`.
    #[must_use]
    pub fn plus(self, d: Duration) -> UnixMillis {
        let add = i64::try_from(d.as_millis()).unwrap_or(i64::MAX);
        UnixMillis(self.0.saturating_add(add))
    }

    #[must_use]
    pub fn as_i64(self) -> i64 {
        self.0
    }
}

/// Source of the current time. Domain and worker code take a `Clock`; they never read the wall clock.
pub trait Clock: Send + Sync {
    fn now(&self) -> UnixMillis;
}

/// The real wall clock.
#[derive(Debug, Default, Clone, Copy)]
pub struct SystemClock;

impl Clock for SystemClock {
    fn now(&self) -> UnixMillis {
        // A clock before the epoch is treated as the epoch; i64 millis cover ~292 million years.
        let ms = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map_or(0, |d| i64::try_from(d.as_millis()).unwrap_or(i64::MAX));
        UnixMillis(ms)
    }
}

/// A settable clock for tests.
#[derive(Debug)]
pub struct ManualClock(AtomicI64);

impl ManualClock {
    #[must_use]
    pub fn new(start: UnixMillis) -> Self {
        Self(AtomicI64::new(start.0))
    }

    pub fn advance(&self, d: Duration) {
        let add = i64::try_from(d.as_millis()).unwrap_or(i64::MAX);
        let mut current = self.0.load(Ordering::SeqCst);
        loop {
            match self.0.compare_exchange_weak(
                current,
                current.saturating_add(add),
                Ordering::SeqCst,
                Ordering::SeqCst,
            ) {
                Ok(_) => break,
                Err(actual) => current = actual,
            }
        }
    }

    pub fn set(&self, t: UnixMillis) {
        self.0.store(t.0, Ordering::SeqCst);
    }
}

impl Clock for ManualClock {
    fn now(&self) -> UnixMillis {
        UnixMillis(self.0.load(Ordering::SeqCst))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    #[test]
    fn unix_millis_plus_saturates_at_i64_max() {
        let t = UnixMillis(i64::MAX - 5);
        assert_eq!(t.plus(Duration::from_secs(10)).as_i64(), i64::MAX);
        assert_eq!(
            UnixMillis(1_000).plus(Duration::from_millis(250)).as_i64(),
            1_250
        );
    }

    #[test]
    fn manual_clock_advances_without_sleeping() {
        let clock = ManualClock::new(UnixMillis(10));
        assert_eq!(clock.now(), UnixMillis(10));
        clock.advance(Duration::from_secs(2));
        assert_eq!(clock.now(), UnixMillis(2_010));
        clock.set(UnixMillis(5));
        assert_eq!(clock.now(), UnixMillis(5));
    }
}
