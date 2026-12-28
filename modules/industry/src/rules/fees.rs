//! Sales tax and broker fee at NPC stations (L01). The rates are the game's published formula as
//! last known and are **unverified** (ADR 0038): they carry the "not yet checked in game" label.
//! A player structure sets its own fees, so these never apply to one.

/// Base sales tax, basis points (8 %).
const BASE_SALES_TAX_BP: u32 = 800;
/// Each Accounting level removes this share of the tax, in percent of the base (11 %).
const ACCOUNTING_PER_LEVEL_PCT: u32 = 11;
/// Base broker fee, basis points (3 %).
const BASE_BROKER_BP: i32 = 300;
/// Each Broker Relations level removes 0.30 %.
const BROKER_RELATIONS_PER_LEVEL_BP: i32 = 30;
/// The broker fee never falls below 1 %.
const BROKER_FLOOR_BP: i32 = 100;

/// Sales tax in basis points for an Accounting level (0 to 5; a higher level counts as 5).
#[must_use]
pub fn sales_tax_bp(accounting: u8) -> u32 {
    let level = u32::from(accounting.min(5));
    BASE_SALES_TAX_BP * (100 - ACCOUNTING_PER_LEVEL_PCT * level) / 100
}

/// Broker fee in basis points: 3 % less 0.30 % per Broker Relations level, 0.03 % per point of
/// standing with the faction and 0.02 % per point with the corporation. Standings are effective
/// standings in thousandths (5.0 is 5000); a negative one gives no discount and no penalty.
#[must_use]
pub fn broker_fee_bp(broker_relations: u8, faction_milli: i32, corp_milli: i32) -> u32 {
    let skill = BROKER_RELATIONS_PER_LEVEL_BP * i32::from(broker_relations.min(5));
    let standings = (3 * faction_milli.clamp(0, 10_000) + 2 * corp_milli.clamp(0, 10_000)) / 1000;
    let fee = (BASE_BROKER_BP - skill - standings).max(BROKER_FLOOR_BP);
    u32::try_from(fee).unwrap_or(0)
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    #[test]
    fn sales_tax_falls_with_accounting() {
        assert_eq!(sales_tax_bp(0), 800);
        assert_eq!(sales_tax_bp(5), 360);
    }

    #[test]
    fn broker_fee_uses_skill_and_both_standings() {
        // 3.00% - 5 x 0.30% - (5.0 x 0.03% + 5.0 x 0.02%) = 1.25%
        assert_eq!(broker_fee_bp(5, 5_000, 5_000), 125);
    }

    #[test]
    fn broker_fee_has_a_floor() {
        assert_eq!(broker_fee_bp(5, 10_000, 10_000), 100);
    }

    #[test]
    fn negative_standings_do_not_raise_the_fee() {
        assert_eq!(broker_fee_bp(0, -10_000, -10_000), 300);
    }

    proptest! {
        #[test]
        fn broker_fee_stays_between_floor_and_base(br in 0u8..=5, f in -10_000i32..=10_000, c in -10_000i32..=10_000) {
            let fee = broker_fee_bp(br, f, c);
            prop_assert!((100..=300).contains(&fee));
        }
    }
}
