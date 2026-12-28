//! Install cost (L01, ADR 0038). Exact integer arithmetic; every game-dependent number is an
//! input. The surcharge being a plain addition on the estimated item value, and the half-up
//! rounding to the ISK hundredth, are assumptions the owner's in-game comparison checks.

/// The game-dependent inputs of the install-cost formula.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct CostInputs {
    /// The system's manufacturing cost index in parts per billion (3.57 % is 35,700,000).
    pub cost_index_ppb: u64,
    /// The facility's job-cost reduction, basis points of one percent (0 to 10,000).
    pub job_cost_bonus_bp: u32,
    /// The facility tax on the estimated item value, basis points.
    pub facility_tax_bp: u32,
    /// Any surcharge on the estimated item value, basis points.
    pub surcharge_bp: u32,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum CostError {
    #[error("a percentage or index is out of range")]
    BadInput,
    #[error("the cost is too large to compute")]
    TooLarge,
}

/// Largest percentage accepted for the tax and surcharge: 1,000 %, far above any real value.
const MAX_BP: u32 = 100_000;

/// Estimated item value in ISK hundredths: `Σ adjusted_price × base quantity × runs`, with the
/// base quantity per run from the recipe (ME is not applied). `lines` is `(base, adjusted price
/// in hundredths)`; a material without a price makes the value unknown, so `Err` lists the
/// indexes of every such line instead of summing the rest.
pub fn eiv(lines: &[(u64, Option<u64>)], runs: u64) -> Result<u128, Vec<usize>> {
    let missing: Vec<usize> = lines
        .iter()
        .enumerate()
        .filter(|(_, (_, price))| price.is_none())
        .map(|(i, _)| i)
        .collect();
    if !missing.is_empty() {
        return Err(missing);
    }
    // A u64 price times a u64 base times a u64 run count is below 2^192; the sum of the lines
    // can overflow u128 only for absurd input, which saturates instead of wrapping.
    Ok(lines
        .iter()
        .filter_map(|(base, price)| price.map(|p| (*base, p)))
        .map(|(base, price)| {
            u128::from(price)
                .saturating_mul(u128::from(base))
                .saturating_mul(u128::from(runs))
        })
        .fold(0_u128, u128::saturating_add))
}

/// `EIV × (cost_index × (1 − job_cost_bonus) + facility_tax + surcharge)` in ISK hundredths,
/// rounded half up. Index in parts per billion, the rest in basis points, so the rate is an exact
/// integer over 10^13.
pub fn install_cost(eiv_hundredths: u128, i: &CostInputs) -> Result<u64, CostError> {
    const DENOMINATOR: u128 = 10_000_000_000_000;
    if i.job_cost_bonus_bp > 10_000
        || i.facility_tax_bp > MAX_BP
        || i.surcharge_bp > MAX_BP
        || i.cost_index_ppb > 1_000_000_000
    {
        return Err(CostError::BadInput);
    }
    let index_term = u128::from(i.cost_index_ppb) * u128::from(10_000 - i.job_cost_bonus_bp);
    let flat_term = (u128::from(i.facility_tax_bp) + u128::from(i.surcharge_bp)) * 1_000_000_000;
    let rate = index_term + flat_term;
    let scaled = eiv_hundredths
        .checked_mul(rate)
        .and_then(|v| v.checked_add(DENOMINATOR / 2))
        .ok_or(CostError::TooLarge)?;
    u64::try_from(scaled / DENOMINATOR).map_err(|_| CostError::TooLarge)
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    fn inputs() -> CostInputs {
        CostInputs {
            cost_index_ppb: 40_000_000,
            job_cost_bonus_bp: 300,
            facility_tax_bp: 250,
            surcharge_bp: 400,
        }
    }

    #[test]
    fn eiv_sums_adjusted_price_times_base_times_runs() {
        // 5.25 ISK x 100 x 3 runs + 0.50 ISK x 7 x 3 runs = 1,575.00 + 10.50 ISK
        let lines = [(100, Some(525)), (7, Some(50))];
        assert_eq!(eiv(&lines, 3), Ok(158_550));
    }

    #[test]
    fn eiv_names_every_material_without_a_price() {
        let lines = [(1, Some(100)), (1, None), (1, Some(1)), (1, None)];
        assert_eq!(eiv(&lines, 1), Err(vec![1, 3]));
    }

    #[test]
    fn install_cost_matches_the_hand_value() {
        // EIV 1,000,000.00 ISK. Rate: 4% x (1 - 3%) = 3.88%, plus 2.5% tax, plus 4% surcharge
        // = 10.38%, so 103,800.00 ISK.
        assert_eq!(install_cost(100_000_000, &inputs()), Ok(10_380_000));
    }

    #[test]
    fn install_cost_rounds_half_up_to_the_hundredth() {
        let ten_percent = CostInputs {
            cost_index_ppb: 100_000_000,
            job_cost_bonus_bp: 0,
            facility_tax_bp: 0,
            surcharge_bp: 0,
        };
        assert_eq!(install_cost(5, &ten_percent), Ok(1)); // 0.5 hundredth rounds up
        assert_eq!(install_cost(4, &ten_percent), Ok(0));
    }

    #[test]
    fn a_full_job_cost_bonus_leaves_tax_and_surcharge() {
        let i = CostInputs {
            job_cost_bonus_bp: 10_000,
            ..inputs()
        };
        // (2.5% + 4%) of 1,000,000.00 ISK
        assert_eq!(install_cost(100_000_000, &i), Ok(6_500_000));
    }

    #[test]
    fn out_of_range_inputs_are_errors() {
        let bad = CostInputs {
            job_cost_bonus_bp: 10_001,
            ..inputs()
        };
        assert_eq!(install_cost(1, &bad), Err(CostError::BadInput));
        assert_eq!(install_cost(u128::MAX, &inputs()), Err(CostError::TooLarge));
    }

    proptest! {
        #[test]
        fn cost_never_decreases_with_eiv(a in 0u128..1u128 << 58, b in 0u128..1u128 << 58) {
            let (lo, hi) = if a <= b { (a, b) } else { (b, a) };
            prop_assert!(install_cost(lo, &inputs()).unwrap() <= install_cost(hi, &inputs()).unwrap());
        }

        #[test]
        fn a_bigger_bonus_never_costs_more(eiv in 0u128..1u128 << 58, a in 0u32..=10_000, b in 0u32..=10_000) {
            let (lo, hi) = if a <= b { (a, b) } else { (b, a) };
            let cost = |bonus| install_cost(eiv, &CostInputs { job_cost_bonus_bp: bonus, ..inputs() }).unwrap();
            prop_assert!(cost(hi) <= cost(lo));
        }
    }
}
