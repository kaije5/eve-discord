//! Exact ISK amounts. ESI prices have at most two decimals, so an amount is a whole number of
//! hundredths. No `f64` ever touches a price (design section 6, Money).

use std::fmt;

use rust_decimal::Decimal;
use serde::{Deserialize, Serialize};
use thiserror::Error;

/// A non-negative ISK amount in integer hundredths.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(transparent)]
pub struct Isk(i64);

/// Why text is not a valid ISK amount.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Error)]
pub enum MoneyError {
    #[error("amount is empty")]
    Empty,
    #[error("amount is negative")]
    Negative,
    #[error("amount has more than two decimals")]
    TooPrecise,
    #[error("amount is too large")]
    Overflow,
    #[error("amount is not a plain decimal number")]
    Invalid,
}

impl Isk {
    #[must_use]
    pub fn from_hundredths(hundredths: i64) -> Isk {
        Isk(hundredths)
    }

    #[must_use]
    pub fn hundredths(self) -> i64 {
        self.0
    }

    /// Parses `"180000"`, `"180000.5"` or `"180000.50"`. No sign, exponent, spaces or separators.
    pub fn parse(text: &str) -> Result<Isk, MoneyError> {
        if text.is_empty() {
            return Err(MoneyError::Empty);
        }
        if text.starts_with('-') {
            return Err(MoneyError::Negative);
        }
        let (whole, frac) = match text.split_once('.') {
            Some((w, f)) => (w, f),
            None => (text, ""),
        };
        let digits = |s: &str| s.bytes().all(|b| b.is_ascii_digit());
        if whole.is_empty() || !digits(whole) || !digits(frac) || text.ends_with('.') {
            return Err(MoneyError::Invalid);
        }
        if frac.len() > 2 {
            return Err(MoneyError::TooPrecise);
        }
        let whole: i64 = whole.parse().map_err(|_| MoneyError::Overflow)?;
        let frac_value: i64 = match frac.len() {
            0 => 0,
            1 => frac.parse::<i64>().map_err(|_| MoneyError::Invalid)? * 10,
            _ => frac.parse::<i64>().map_err(|_| MoneyError::Invalid)?,
        };
        whole
            .checked_mul(100)
            .and_then(|w| w.checked_add(frac_value))
            .map(Isk)
            .ok_or(MoneyError::Overflow)
    }

    #[must_use]
    pub fn checked_add(self, other: Isk) -> Option<Isk> {
        self.0.checked_add(other.0).map(Isk)
    }

    #[must_use]
    pub fn to_decimal(self) -> Decimal {
        Decimal::new(self.0, 2)
    }
}

impl fmt::Display for Isk {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}.{:02}", self.0 / 100, self.0 % 100)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    #[test]
    fn parses_exact_values() {
        assert_eq!(Isk::parse("0.1").unwrap().hundredths(), 10);
        assert_eq!(Isk::parse("180000").unwrap().hundredths(), 18_000_000);
        assert_eq!(Isk::parse("0.10"), Isk::parse("0.1"));
        assert_eq!(Isk::parse("5.05").unwrap().hundredths(), 505);
    }

    #[test]
    fn rejects_bad_input() {
        assert_eq!(Isk::parse("-1"), Err(MoneyError::Negative));
        assert_eq!(Isk::parse("1.001"), Err(MoneyError::TooPrecise));
        assert_eq!(Isk::parse("1e3"), Err(MoneyError::Invalid));
        assert_eq!(Isk::parse(""), Err(MoneyError::Empty));
        assert_eq!(Isk::parse(" 5"), Err(MoneyError::Invalid));
        assert_eq!(Isk::parse("5."), Err(MoneyError::Invalid));
        assert_eq!(Isk::parse(".5"), Err(MoneyError::Invalid));
        assert_eq!(Isk::parse("+5"), Err(MoneyError::Invalid));
        assert_eq!(Isk::parse("9223372036854775807"), Err(MoneyError::Overflow));
    }

    #[test]
    fn checked_add_detects_overflow() {
        let max = Isk::from_hundredths(i64::MAX);
        assert_eq!(max.checked_add(Isk::from_hundredths(1)), None);
        assert_eq!(
            Isk::from_hundredths(1).checked_add(Isk::from_hundredths(2)),
            Some(Isk::from_hundredths(3))
        );
    }

    #[test]
    fn decimal_and_serde_forms() {
        let isk = Isk::parse("12.34").unwrap();
        assert_eq!(isk.to_decimal().to_string(), "12.34");
        assert_eq!(serde_json::to_string(&isk).unwrap(), "1234");
    }

    proptest! {
        #[test]
        fn display_round_trips(v in 0..=i64::MAX / 100) {
            let isk = Isk::from_hundredths(v);
            prop_assert_eq!(Isk::parse(&isk.to_string()), Ok(isk));
        }
    }
}
