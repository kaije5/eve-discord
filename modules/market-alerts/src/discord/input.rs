//! Parses command arguments into domain values. Pure, so every rule is unit tested.

use std::str::FromStr;

use kernel::{Isk, MoneyError, RegionId, TypeId};
use rust_decimal::Decimal;

use crate::AlertError;

fn invalid(text: &str) -> AlertError {
    AlertError::Validation(text.to_owned())
}

/// An item argument: the id that autocomplete put in the value.
pub fn item(raw: &str) -> Result<TypeId, AlertError> {
    raw.trim()
        .parse::<u32>()
        .ok()
        .filter(|id| *id > 0)
        .map(TypeId::new)
        .ok_or_else(|| invalid("Pick the item from the suggestions while typing."))
}

/// A region argument; `None` means the default region.
pub fn region(raw: Option<&str>, default: RegionId) -> Result<RegionId, AlertError> {
    match raw.map(str::trim) {
        None | Some("") => Ok(default),
        Some(text) => text
            .parse::<u32>()
            .ok()
            .filter(|id| *id > 0)
            .map(RegionId::new)
            .ok_or_else(|| invalid("Pick the region from the suggestions while typing.")),
    }
}

/// A station or structure id.
pub fn location(raw: &str) -> Result<u64, AlertError> {
    raw.trim()
        .parse::<u64>()
        .ok()
        .filter(|id| *id > 0 && i64::try_from(*id).is_ok())
        .ok_or_else(|| invalid("Pick the station from the suggestions, or enter a structure id."))
}

/// An ISK amount such as `180000`, `180,000` or `4.50`. Exact; at most two decimals.
pub fn price(raw: &str) -> Result<Isk, AlertError> {
    let text: String = raw.trim().chars().filter(|c| *c != ',').collect();
    match Isk::parse(&text) {
        Ok(isk) if isk.hundredths() > 0 => Ok(isk),
        Ok(_) => Err(invalid("The price must be above zero.")),
        Err(MoneyError::TooPrecise) => Err(invalid("Use at most two decimals for ISK.")),
        Err(MoneyError::Overflow) => Err(invalid("That price is too large.")),
        Err(MoneyError::Negative) => Err(invalid("The price cannot be negative.")),
        Err(_) => Err(invalid(
            "Enter the price as a number, such as 180000 or 4.50.",
        )),
    }
}

/// A percentage such as `15` or `2.5`. Exact; at most two decimals.
pub fn percent(raw: &str) -> Result<Decimal, AlertError> {
    let text = raw.trim().trim_end_matches('%').trim();
    let well_formed = !text.is_empty()
        && text.chars().all(|c| c.is_ascii_digit() || c == '.')
        && text.matches('.').count() <= 1
        && !text.starts_with('.')
        && !text.ends_with('.');
    let value = well_formed
        .then(|| Decimal::from_str(text).ok())
        .flatten()
        .ok_or_else(|| invalid("Enter the percentage as a number, such as 15 or 2.5."))?;
    if value.scale() > 2 {
        return Err(invalid("Use at most two decimals for the percentage."));
    }
    if value <= Decimal::ZERO {
        return Err(invalid("The percentage must be above zero."));
    }
    Ok(value)
}

/// An alert number as typed or picked from autocomplete (`12` or `#12`).
pub fn alert_id(raw: &str) -> Result<crate::AlertId, AlertError> {
    raw.trim()
        .trim_start_matches('#')
        .parse::<i64>()
        .ok()
        .filter(|id| *id > 0)
        .map(crate::AlertId)
        .ok_or_else(|| invalid("Pick the alert from the suggestions, or enter its number."))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn ids_must_be_positive_numbers() {
        assert_eq!(item("34").unwrap(), TypeId::new(34));
        assert!(item("Tritanium").is_err());
        assert!(item("0").is_err());
        let forge = RegionId::new(10_000_002);
        assert_eq!(region(None, forge).unwrap(), forge);
        assert_eq!(
            region(Some("10000043"), forge).unwrap(),
            RegionId::new(10_000_043)
        );
        assert!(region(Some("The Forge"), forge).is_err());
        assert_eq!(location("60003760").unwrap(), 60_003_760);
        assert!(location("18446744073709551615").is_err());
        assert_eq!(alert_id("#12").unwrap(), crate::AlertId(12));
        assert!(alert_id("-1").is_err());
    }

    #[test]
    fn prices_are_exact_and_validated() {
        assert_eq!(price("180000").unwrap().hundredths(), 18_000_000);
        assert_eq!(price("180,000.5").unwrap().hundredths(), 18_000_050);
        for bad in ["", "-1", "0", "1.001", "1e3", "abc", "99999999999999999999"] {
            assert!(price(bad).is_err(), "{bad}");
        }
        assert!(!price("1.001")
            .unwrap_err()
            .user_message()
            .contains("invalid"));
    }

    #[test]
    fn percentages_are_exact_and_validated() {
        assert_eq!(percent("15").unwrap(), Decimal::from(15));
        assert_eq!(percent("2.5%").unwrap(), Decimal::new(25, 1));
        for bad in ["", "0", "-5", "1.234", "1e2", ".5", "5.", "1.2.3", "NaN"] {
            assert!(percent(bad).is_err(), "{bad}");
        }
    }
}
