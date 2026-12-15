#![allow(clippy::unwrap_used)]

use kernel::Isk;
use market_alerts::{Alert, Direction, Evaluation, Threshold};
use rust_decimal::Decimal;

fn price(value: i64) -> Isk {
    Isk::from_hundredths(value)
}

#[test]
fn inclusive_crossings_and_repeat_rearming() {
    let mut alert = Alert::new(
        Threshold::absolute(price(100), Direction::Above).unwrap(),
        true,
        30,
        Decimal::ZERO,
    )
    .unwrap();
    assert_eq!(
        alert.evaluate(Some(price(100)), None, 0),
        Evaluation::Triggered
    );
    assert_eq!(
        alert.evaluate(Some(price(110)), None, 1),
        Evaluation::Unchanged
    );
    assert_eq!(
        alert.evaluate(Some(price(99)), None, 2),
        Evaluation::Unchanged
    );
    assert_eq!(
        alert.evaluate(Some(price(100)), None, 3),
        Evaluation::Suppressed
    );
    assert_eq!(
        alert.evaluate(Some(price(110)), None, 31),
        Evaluation::Unchanged
    );
    assert_eq!(
        alert.evaluate(Some(price(99)), None, 32),
        Evaluation::Unchanged
    );
    assert_eq!(
        alert.evaluate(Some(price(100)), None, 33),
        Evaluation::Triggered
    );
}

#[test]
fn percentage_and_hysteresis_use_exact_values() {
    let threshold = Threshold::percentage(Decimal::from(15), Direction::Above, 7).unwrap();
    let mut alert = Alert::new(threshold, true, 0, Decimal::from(5)).unwrap();
    assert_eq!(
        alert.evaluate(Some(price(115)), Some(price(100)), 0),
        Evaluation::Triggered
    );
    assert_eq!(
        alert.evaluate(Some(price(112)), Some(price(100)), 1),
        Evaluation::Unchanged
    );
    assert_eq!(
        alert.evaluate(Some(price(115)), Some(price(100)), 2),
        Evaluation::Unchanged
    );
    assert_eq!(
        alert.evaluate(Some(price(109)), Some(price(100)), 3),
        Evaluation::Unchanged
    );
    assert_eq!(
        alert.evaluate(Some(price(115)), Some(price(100)), 4),
        Evaluation::Triggered
    );
}

#[test]
fn missing_input_preserves_state_and_one_time_completes() {
    let mut alert = Alert::new(
        Threshold::percentage(Decimal::from(10), Direction::Below, 14).unwrap(),
        false,
        0,
        Decimal::ZERO,
    )
    .unwrap();
    assert_eq!(
        alert.evaluate(Some(price(90)), None, 0),
        Evaluation::Unavailable
    );
    assert_eq!(
        alert.evaluate(None, Some(price(100)), 1),
        Evaluation::Unavailable
    );
    assert_eq!(
        alert.evaluate(Some(price(90)), Some(price(100)), 2),
        Evaluation::Triggered
    );
    assert_eq!(
        alert.evaluate(Some(price(1)), Some(price(100)), 3),
        Evaluation::Unchanged
    );
    assert!(alert.completed());
}

#[test]
fn invalid_configuration_is_rejected() {
    assert!(Threshold::absolute(price(-1), Direction::Above).is_err());
    assert!(Threshold::percentage(Decimal::from(-1), Direction::Above, 7).is_err());
    assert!(Threshold::percentage(Decimal::from(1), Direction::Below, 0).is_err());
    assert!(Alert::new(
        Threshold::absolute(price(1), Direction::Above).unwrap(),
        true,
        0,
        Decimal::from(-1)
    )
    .is_err());
}
