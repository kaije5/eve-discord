//! Job time and manufacturing slots (L01). TE, facility time modifiers and the Industry and
//! Advanced Industry skills multiply. The per-level rates are unverified (ADR 0038).

use super::RuleError;

const BP: u128 = 10_000;
/// Time efficiency removes this much per level (2 %), in basis points.
const TE_PER_LEVEL_BP: u128 = 200;
/// The Industry skill removes this much per level (4 %).
const INDUSTRY_PER_LEVEL_BP: u128 = 400;
/// The Advanced Industry skill removes this much per level (3 %).
const ADVANCED_PER_LEVEL_BP: u128 = 300;
/// Longest base time accepted: 100,000,000 s keeps the product inside `u128`.
/// A job's base time before reductions (all runs together). With the largest factors
/// (10^4 each, at most seven of them) the product stays below `u128::MAX`.
const MAX_BASE_SECONDS: u64 = 10_000_000_000;

/// Seconds one job takes: the base time times TE, every facility modifier and both skills, each
/// as its own factor, rounded half up, never below one second. `facility_bp` are reductions in
/// basis points (0 to 10,000), at most four.
pub fn job_seconds(
    base: u64,
    te_level: u8,
    facility_bp: &[u32],
    industry: u8,
    advanced_industry: u8,
) -> Result<u64, RuleError> {
    if te_level > 20 || industry > 5 || advanced_industry > 5 || base > MAX_BASE_SECONDS {
        return Err(RuleError::OutOfRange);
    }
    if facility_bp.len() > super::MAX_MODIFIERS {
        return Err(RuleError::TooManyModifiers);
    }
    if facility_bp.iter().any(|m| u128::from(*m) > BP) {
        return Err(RuleError::BadModifier);
    }
    let mut numerator = u128::from(base)
        * (BP - u128::from(te_level) * TE_PER_LEVEL_BP)
        * (BP - u128::from(industry) * INDUSTRY_PER_LEVEL_BP)
        * (BP - u128::from(advanced_industry) * ADVANCED_PER_LEVEL_BP);
    let mut scale = BP * BP * BP;
    for m in facility_bp {
        numerator *= BP - u128::from(*m);
        scale *= BP;
    }
    let seconds = (numerator + scale / 2) / scale;
    u64::try_from(seconds.max(1)).map_err(|_| RuleError::OutOfRange)
}

/// Manufacturing jobs one character can run at once: one, plus a slot per level of Mass
/// Production and of Advanced Mass Production.
#[must_use]
pub fn slots(mass_production: u8, advanced_mass_production: u8) -> u32 {
    1 + u32::from(mass_production) + u32::from(advanced_mass_production)
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    #[test]
    fn factors_multiply() {
        // 1000 s x (1 - 20%) TE x (1 - 4*5%)... computed exactly:
        // TE 10 = 20% -> 800; Industry 5 = 20% -> 800; Advanced 5 = 15% -> 850; facility 10%
        // 1000 x .8 x .9 x .8 x .85 = 489.6 s -> 490
        assert_eq!(job_seconds(1000, 10, &[1000], 5, 5), Ok(490));
    }

    #[test]
    fn no_reductions_keep_the_base_time() {
        assert_eq!(job_seconds(3600, 0, &[], 0, 0), Ok(3600));
    }

    #[test]
    fn a_job_never_takes_less_than_a_second() {
        assert_eq!(job_seconds(1, 20, &[10_000], 5, 5), Ok(1));
    }

    #[test]
    fn out_of_range_levels_are_refused() {
        assert_eq!(job_seconds(60, 21, &[], 0, 0), Err(RuleError::OutOfRange));
        assert_eq!(job_seconds(60, 0, &[], 6, 0), Err(RuleError::OutOfRange));
        assert_eq!(
            job_seconds(60, 0, &[10_001], 0, 0),
            Err(RuleError::BadModifier)
        );
    }

    #[test]
    fn slots_are_one_plus_both_skills() {
        assert_eq!(slots(0, 0), 1);
        assert_eq!(slots(5, 4), 10);
    }

    proptest! {
        #[test]
        fn time_is_between_one_and_base(base in 1u64..100_000_000, te in 0u8..=20, ind in 0u8..=5, adv in 0u8..=5, m in 0u32..=10_000) {
            let t = job_seconds(base, te, &[m], ind, adv).unwrap();
            prop_assert!(t >= 1 && t <= base);
        }
    }
}
