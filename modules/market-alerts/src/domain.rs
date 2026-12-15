//! Threshold semantics and the evaluation state machine (ADR 0010, `docs/architecture/alert-engine.md`).
//! Pure: no clock, storage or Discord. The caller passes the time and only fresh, complete data.

use kernel::Isk;
use rust_decimal::Decimal;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Direction {
    Above,
    Below,
}

/// Longest historical window accepted by the domain; the service narrows it to the configured set.
pub const MAX_WINDOW_DAYS: u32 = 365;

/// Largest deviation threshold, in percent. Larger values could never be reached below the
/// average (a price cannot fall more than 100 %) and are almost certainly typing mistakes above it.
const MAX_PERCENT: u32 = 10_000;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Threshold {
    /// The price itself crosses `amount`.
    Absolute { amount: Isk, direction: Direction },
    /// The deviation from the `days`-day regional average crosses `amount` percent.
    Percentage {
        amount: Decimal,
        direction: Direction,
        days: u32,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
#[error("invalid alert configuration")]
pub struct InvalidAlert;

impl Threshold {
    pub fn absolute(amount: Isk, direction: Direction) -> Result<Self, InvalidAlert> {
        if amount.hundredths() <= 0 {
            return Err(InvalidAlert);
        }
        Ok(Self::Absolute { amount, direction })
    }

    pub fn percentage(
        amount: Decimal,
        direction: Direction,
        days: u32,
    ) -> Result<Self, InvalidAlert> {
        let below_limit = direction == Direction::Below && amount > Decimal::from(100);
        if amount <= Decimal::ZERO
            || amount > Decimal::from(MAX_PERCENT)
            || below_limit
            || amount.scale() > 2
            || days == 0
            || days > MAX_WINDOW_DAYS
        {
            return Err(InvalidAlert);
        }
        Ok(Self::Percentage {
            amount,
            direction,
            days,
        })
    }

    #[must_use]
    pub fn direction(&self) -> Direction {
        match self {
            Self::Absolute { direction, .. } | Self::Percentage { direction, .. } => *direction,
        }
    }

    /// The averaging window, for percentage alerts.
    #[must_use]
    pub fn window_days(&self) -> Option<u32> {
        match self {
            Self::Absolute { .. } => None,
            Self::Percentage { days, .. } => Some(*days),
        }
    }
}

/// `(price - average) / average x 100`, exact. `None` when the average is not positive or the
/// arithmetic would overflow.
#[must_use]
pub fn deviation_percent(price: Isk, average: Isk) -> Option<Decimal> {
    if average.hundredths() <= 0 {
        return None;
    }
    let base = average.to_decimal();
    price
        .to_decimal()
        .checked_sub(base)?
        .checked_mul(Decimal::from(100))?
        .checked_div(base)
}

/// Where an alert stands relative to its condition (master prompt 10.1).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum Phase {
    /// No valid evaluation yet.
    #[default]
    Unknown,
    /// The condition is not met; the next crossing triggers.
    Armed,
    /// The condition is met and this crossing was handled (triggered or suppressed).
    Met,
    /// The condition no longer holds but has not moved past the hysteresis margin yet.
    WaitingToRearm,
}

/// The persisted evaluation state of one alert.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct EvalState {
    pub phase: Phase,
    pub last_trigger_ms: Option<i64>,
    pub completed: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Evaluation {
    /// A crossing that produces a durable alert event and a notification.
    Triggered,
    /// A crossing inside the cooldown: recorded, never notified. Must clear before the next one.
    Suppressed,
    Unchanged,
    /// Price or baseline missing: the state is untouched.
    Unavailable,
}

/// Hysteresis is measured in percentage points for deviation alerts and as a percentage of the
/// threshold for absolute alerts.
#[derive(Debug, Clone)]
pub struct Alert {
    threshold: Threshold,
    repeat: bool,
    cooldown_ms: u64,
    hysteresis: Decimal,
    state: EvalState,
}

impl Alert {
    pub fn new(
        threshold: Threshold,
        repeat: bool,
        cooldown_ms: u64,
        hysteresis: Decimal,
    ) -> Result<Self, InvalidAlert> {
        Self::restore(
            threshold,
            repeat,
            cooldown_ms,
            hysteresis,
            EvalState::default(),
        )
    }

    /// Rebuilds an alert from its stored rule and state.
    pub fn restore(
        threshold: Threshold,
        repeat: bool,
        cooldown_ms: u64,
        hysteresis: Decimal,
        state: EvalState,
    ) -> Result<Self, InvalidAlert> {
        if hysteresis < Decimal::ZERO || hysteresis > Decimal::from(100) {
            return Err(InvalidAlert);
        }
        Ok(Self {
            threshold,
            repeat,
            cooldown_ms,
            hysteresis,
            state,
        })
    }

    #[must_use]
    pub fn completed(&self) -> bool {
        self.state.completed
    }

    #[must_use]
    pub fn state(&self) -> EvalState {
        self.state
    }

    #[must_use]
    pub fn threshold(&self) -> Threshold {
        self.threshold
    }

    /// The value compared with the threshold, the threshold and the hysteresis margin.
    fn measure(&self, price: Isk, baseline: Option<Isk>) -> Option<(Decimal, Decimal, Decimal)> {
        match self.threshold {
            Threshold::Absolute { amount, .. } => {
                let target = amount.to_decimal();
                let margin = target
                    .checked_mul(self.hysteresis)?
                    .checked_div(Decimal::from(100))?;
                Some((price.to_decimal(), target, margin))
            }
            Threshold::Percentage {
                amount, direction, ..
            } => {
                let value = deviation_percent(price, baseline?)?;
                let target = match direction {
                    Direction::Above => amount,
                    Direction::Below => -amount,
                };
                Some((value, target, self.hysteresis))
            }
        }
    }

    pub fn evaluate(
        &mut self,
        price: Option<Isk>,
        baseline: Option<Isk>,
        now_ms: i64,
    ) -> Evaluation {
        if self.state.completed {
            return Evaluation::Unchanged;
        }
        let Some(price) = price.filter(|p| p.hundredths() >= 0) else {
            return Evaluation::Unavailable;
        };
        let Some((value, threshold, margin)) = self.measure(price, baseline) else {
            return Evaluation::Unavailable;
        };
        let direction = self.threshold.direction();
        let met = match direction {
            Direction::Above => value >= threshold,
            Direction::Below => value <= threshold,
        };
        if matches!(self.state.phase, Phase::Met | Phase::WaitingToRearm) {
            let boundary = match direction {
                Direction::Above => threshold.checked_sub(margin),
                Direction::Below => threshold.checked_add(margin),
            };
            let Some(boundary) = boundary else {
                return Evaluation::Unavailable;
            };
            let cleared = match direction {
                Direction::Above => value < boundary,
                Direction::Below => value > boundary,
            };
            self.state.phase = if met {
                Phase::Met
            } else if cleared {
                Phase::Armed
            } else {
                Phase::WaitingToRearm
            };
            return Evaluation::Unchanged;
        }
        if !met {
            self.state.phase = Phase::Armed;
            return Evaluation::Unchanged;
        }
        self.state.phase = Phase::Met;
        let cooldown = i64::try_from(self.cooldown_ms).unwrap_or(i64::MAX);
        if self
            .state
            .last_trigger_ms
            .is_some_and(|last| now_ms.saturating_sub(last) < cooldown)
        {
            return Evaluation::Suppressed;
        }
        self.state.last_trigger_ms = Some(now_ms);
        if !self.repeat {
            self.state.completed = true;
        }
        Evaluation::Triggered
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    fn isk(v: i64) -> Isk {
        Isk::from_hundredths(v)
    }

    #[test]
    fn deviation_is_exact_and_undefined_without_a_positive_average() {
        assert_eq!(
            deviation_percent(isk(115), isk(100)),
            Some(Decimal::from(15))
        );
        assert_eq!(
            deviation_percent(isk(90), isk(100)),
            Some(Decimal::from(-10))
        );
        assert_eq!(deviation_percent(isk(90), isk(0)), None);
    }

    #[test]
    fn phases_follow_the_condition() {
        let mut a = Alert::new(
            Threshold::absolute(isk(100), Direction::Above).unwrap(),
            true,
            0,
            Decimal::from(10),
        )
        .unwrap();
        assert_eq!(a.state().phase, Phase::Unknown);
        a.evaluate(Some(isk(50)), None, 0);
        assert_eq!(a.state().phase, Phase::Armed);
        assert_eq!(a.evaluate(Some(isk(100)), None, 1), Evaluation::Triggered);
        assert_eq!(a.state().phase, Phase::Met);
        a.evaluate(Some(isk(95)), None, 2);
        assert_eq!(a.state().phase, Phase::WaitingToRearm);
        a.evaluate(Some(isk(89)), None, 3);
        assert_eq!(a.state().phase, Phase::Armed);
    }

    #[test]
    fn restored_state_continues_where_it_stopped() {
        let rule = Threshold::absolute(isk(100), Direction::Below).unwrap();
        let mut a = Alert::restore(
            rule,
            true,
            1_000,
            Decimal::ZERO,
            EvalState {
                phase: Phase::Armed,
                last_trigger_ms: Some(0),
                completed: false,
            },
        )
        .unwrap();
        assert_eq!(
            a.evaluate(Some(isk(100)), None, 500),
            Evaluation::Suppressed
        );
        let mut b = Alert::restore(rule, true, 1_000, Decimal::ZERO, a.state()).unwrap();
        assert_eq!(
            b.evaluate(Some(isk(90)), None, 5_000),
            Evaluation::Unchanged
        );
    }

    #[test]
    fn percentage_limits() {
        let d = |v: i64| Decimal::from(v);
        assert!(Threshold::percentage(d(100), Direction::Below, 7).is_ok());
        assert!(Threshold::percentage(d(101), Direction::Below, 7).is_err());
        assert!(Threshold::percentage(d(500), Direction::Above, 7).is_ok());
        assert!(Threshold::percentage(Decimal::new(1, 3), Direction::Above, 7).is_err());
        assert!(Threshold::percentage(d(0), Direction::Above, 7).is_err());
        assert!(Threshold::absolute(isk(0), Direction::Above).is_err());
    }

    proptest! {
        /// Repeating the same observation never produces a second event.
        #[test]
        fn repeated_observation_triggers_at_most_once(
            threshold in 1i64..1_000_000,
            price in 0i64..2_000_000,
            repeats in 1usize..20,
            above in any::<bool>(),
        ) {
            let direction = if above { Direction::Above } else { Direction::Below };
            let mut a = Alert::new(
                Threshold::absolute(isk(threshold), direction).unwrap(), true, 0, Decimal::ZERO,
            ).unwrap();
            let mut triggers = 0;
            for n in 0..repeats {
                let at = i64::try_from(n).unwrap();
                if a.evaluate(Some(isk(price)), None, at) == Evaluation::Triggered {
                    triggers += 1;
                }
            }
            let met = if above { price >= threshold } else { price <= threshold };
            prop_assert_eq!(triggers, usize::from(met));
        }

        /// Between two triggers the condition always cleared, and never within the cooldown.
        #[test]
        fn triggers_respect_cooldown_and_rearming(
            prices in proptest::collection::vec(0i64..200, 1..60),
            cooldown in 0u64..10,
        ) {
            let mut a = Alert::new(
                Threshold::absolute(isk(100), Direction::Above).unwrap(), true, cooldown, Decimal::ZERO,
            ).unwrap();
            let mut last: Option<i64> = None;
            let mut cleared_since = true;
            for (n, p) in prices.iter().enumerate() {
                let at = i64::try_from(n).unwrap();
                let result = a.evaluate(Some(isk(*p)), None, at);
                if result == Evaluation::Triggered {
                    prop_assert!(cleared_since);
                    if let Some(prev) = last {
                        prop_assert!(at - prev >= i64::try_from(cooldown).unwrap());
                    }
                    last = Some(at);
                }
                cleared_since = *p < 100;
            }
        }
    }
}
