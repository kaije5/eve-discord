#![allow(clippy::unwrap_used, clippy::expect_used)]
use std::time::Duration;

use kernel::RetryClass;
use platform_jobs::{FixedJitter, Jitter, RetryDecision, RetryPolicy};
use proptest::prelude::*;

fn policy() -> RetryPolicy {
    RetryPolicy::new(Duration::from_secs(5), Duration::from_secs(60), 5)
}

#[test]
fn permanent_goes_straight_to_dead_letter() {
    assert_eq!(
        policy().decide(1, RetryClass::Permanent, &FixedJitter(0.5)),
        RetryDecision::DeadLetter
    );
}

#[test]
fn delay_doubles_per_attempt_until_cap() {
    let p = policy();
    let j = FixedJitter(1.0);
    let secs = |attempt| match p.decide(attempt, RetryClass::Transient, &j) {
        RetryDecision::RetryAfter(d) => d.as_secs(),
        RetryDecision::DeadLetter => panic!("unexpected dead letter"),
    };
    assert_eq!([secs(1), secs(2), secs(3), secs(4)], [5, 10, 20, 40]);
    let p = RetryPolicy::new(Duration::from_secs(5), Duration::from_secs(60), 10);
    assert_eq!(
        p.decide(6, RetryClass::Transient, &j),
        RetryDecision::RetryAfter(Duration::from_secs(60))
    );
}

#[test]
fn jitter_stays_within_half_to_full() {
    let p = policy();
    assert_eq!(
        p.decide(2, RetryClass::Transient, &FixedJitter(0.0)),
        RetryDecision::RetryAfter(Duration::from_secs(5))
    );
    assert_eq!(
        p.decide(2, RetryClass::Transient, &FixedJitter(0.999))
            .clone(),
        RetryDecision::RetryAfter(Duration::from_millis(9_995))
    );
}

#[test]
fn rate_limit_retry_after_is_respected_but_capped() {
    let p = policy();
    let j = FixedJitter(1.0);
    let class = |d| RetryClass::RateLimited {
        retry_after: Some(Duration::from_secs(d)),
    };
    assert_eq!(
        p.decide(1, class(30), &j),
        RetryDecision::RetryAfter(Duration::from_secs(30))
    );
    assert_eq!(
        p.decide(1, class(3_600), &j),
        RetryDecision::RetryAfter(Duration::from_secs(60))
    );
    assert_eq!(
        p.decide(1, RetryClass::RateLimited { retry_after: None }, &j),
        RetryDecision::RetryAfter(Duration::from_secs(5))
    );
}

#[test]
fn exhausted_attempts_dead_letter() {
    let p = policy();
    assert!(matches!(
        p.decide(4, RetryClass::Transient, &FixedJitter(0.5)),
        RetryDecision::RetryAfter(_)
    ));
    assert_eq!(
        p.decide(5, RetryClass::Transient, &FixedJitter(0.5)),
        RetryDecision::DeadLetter
    );
}

struct J(f64);
impl Jitter for J {
    fn fraction(&self) -> f64 {
        self.0
    }
}

proptest! {
    #[test]
    fn delay_never_exceeds_max_and_never_zero(attempt in 1u32..=200, jitter in 0.0f64..1.0, rl in proptest::option::of(0u64..100_000)) {
        let p = RetryPolicy::new(Duration::from_secs(5), Duration::from_secs(600), 1_000);
        let class = match rl {
            Some(s) => RetryClass::RateLimited { retry_after: Some(Duration::from_secs(s)) },
            None => RetryClass::Transient,
        };
        match p.decide(attempt, class, &J(jitter)) {
            RetryDecision::RetryAfter(d) => {
                prop_assert!(d <= Duration::from_secs(600));
                prop_assert!(d > Duration::ZERO);
            }
            RetryDecision::DeadLetter => prop_assert!(false, "unexpected dead letter"),
        }
    }
}
