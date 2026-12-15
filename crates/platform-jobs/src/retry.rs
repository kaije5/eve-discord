//! Retry decisions: exponential backoff with equal jitter, capped, honoring rate-limit hints.

use std::time::Duration;

use kernel::RetryClass;

/// Source of jitter in `[0, 1)`.
pub trait Jitter: Send + Sync {
    fn fraction(&self) -> f64;
}

/// Jitter from the OS-seeded thread RNG.
#[derive(Debug, Default, Clone, Copy)]
pub struct OsJitter;

impl Jitter for OsJitter {
    fn fraction(&self) -> f64 {
        rand::random::<f64>()
    }
}

/// A constant jitter for tests.
#[derive(Debug, Clone, Copy)]
pub struct FixedJitter(pub f64);

impl Jitter for FixedJitter {
    fn fraction(&self) -> f64 {
        self.0
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum RetryDecision {
    RetryAfter(Duration),
    DeadLetter,
}

#[derive(Debug, Clone, Copy)]
pub struct RetryPolicy {
    base: Duration,
    max: Duration,
    max_attempts: u32,
}

impl RetryPolicy {
    #[must_use]
    pub fn new(base: Duration, max: Duration, max_attempts: u32) -> Self {
        Self {
            base,
            max,
            max_attempts,
        }
    }

    #[must_use]
    pub fn max_attempts(&self) -> u32 {
        self.max_attempts
    }

    /// `attempts_made` counts attempts already run (at least 1).
    #[must_use]
    pub fn decide(
        &self,
        attempts_made: u32,
        class: RetryClass,
        jitter: &dyn Jitter,
    ) -> RetryDecision {
        if matches!(class, RetryClass::Permanent) || attempts_made >= self.max_attempts {
            return RetryDecision::DeadLetter;
        }
        let max_ms = self.max.as_millis() as f64;
        let exponent = i32::try_from(attempts_made.saturating_sub(1).min(60)).unwrap_or(60);
        let raw_ms = (self.base.as_millis() as f64 * 2f64.powi(exponent)).min(max_ms);
        let scale = 0.5 + 0.5 * jitter.fraction().clamp(0.0, 1.0);
        let mut delay_ms = (raw_ms * scale).round();
        if let RetryClass::RateLimited {
            retry_after: Some(hint),
        } = class
        {
            delay_ms = delay_ms.max(hint.as_millis() as f64);
        }
        let delay_ms = delay_ms.clamp(1.0, max_ms.max(1.0));
        // Bounded by `max`, so the conversion cannot truncate or go negative.
        RetryDecision::RetryAfter(Duration::from_millis(delay_ms as u64))
    }
}
