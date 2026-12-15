use std::time::Duration;

use kernel::{Freshness, UnixMillis};

/// Compares an observation's age with the freshness limit. An age equal to the limit is still
/// fresh; no observation, or one stamped in the future, is `Unavailable` or fresh respectively.
#[must_use]
pub fn freshness(observed_at: Option<UnixMillis>, now: UnixMillis, limit: Duration) -> Freshness {
    let Some(observed_at) = observed_at else {
        return Freshness::Unavailable;
    };
    let age_ms = u64::try_from(now.as_i64().saturating_sub(observed_at.as_i64())).unwrap_or(0);
    let age = Duration::from_millis(age_ms);
    if age <= limit {
        Freshness::Fresh
    } else {
        Freshness::Stale { age }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn freshness_boundaries() {
        let limit = Duration::from_secs(900);
        let at = UnixMillis(1_000_000);
        assert_eq!(freshness(None, at, limit), Freshness::Unavailable);
        assert_eq!(freshness(Some(at), at, limit), Freshness::Fresh);
        assert_eq!(
            freshness(Some(at), UnixMillis(at.0 + 900_000), limit),
            Freshness::Fresh
        );
        assert_eq!(
            freshness(Some(at), UnixMillis(at.0 + 900_001), limit),
            Freshness::Stale {
                age: Duration::from_millis(900_001)
            }
        );
        // Clock skew: an observation from the future is not stale.
        assert_eq!(
            freshness(Some(UnixMillis(at.0 + 5_000)), at, limit),
            Freshness::Fresh
        );
    }
}
