//! Pure manufacturing rules: material rounding, run limits, preview comparison and job status.
//! No storage, no clock reads: callers pass the time in.

pub mod cost;
pub mod fees;
pub mod time;

use kernel::{BlueprintKind, JobStatus, PreviewDiff, PreviewLine, TypeId, UnixMillis};

/// Most runs one job can take (the game's own cap on an original's runs per job is higher, but a
/// plan above this is almost certainly a typo).
pub const MAX_JOB_RUNS: u64 = 1_000_000;
/// Most facility and rig reductions one plan can carry.
pub const MAX_MODIFIERS: usize = 4;
/// Largest base quantity per run accepted for a recipe line; keeps every product in `u128`.
pub const MAX_BASE_QUANTITY: u64 = 1_000_000_000;
/// The most one input may need. Inventory refuses a reservation above this (its `MAX_QUANTITY`,
/// the largest stack it stores); industry cannot import that module, so the value is repeated.
pub const MAX_INPUT_QUANTITY: u64 = 2_147_483_647;

#[derive(Debug, Clone, Copy, PartialEq, Eq, thiserror::Error)]
pub enum RuleError {
    #[error("runs must be at least 1")]
    ZeroRuns,
    #[error("a job takes at most {MAX_JOB_RUNS} runs")]
    TooManyRuns,
    #[error("only {available} runs left on this copy")]
    RunsExceeded { available: u64 },
    #[error("material efficiency is 0 to 10")]
    BadMaterialEfficiency,
    #[error("a facility reduction is 0 to 100 percent")]
    BadModifier,
    #[error("at most {MAX_MODIFIERS} facility reductions")]
    TooManyModifiers,
    #[error("quantity is out of range")]
    OutOfRange,
}

const BP: u128 = 10_000;

/// Materials one job needs for one recipe line:
/// `max(runs, ceil(round2(base × runs × (1 − ME) × Π(1 − modifier))))`.
///
/// Exact integer arithmetic: ME and every modifier are basis points of one percent, so no
/// floating-point error can move a result across an integer. `round2` rounds half up to two
/// decimals before the ceiling, as the in-game client does with its own float; that rounding is an
/// assumption the preview procedure checks (docs/integrations/industry.md).
pub fn material_need(
    base: u64,
    runs: u64,
    me_level: u8,
    modifiers_bp: &[u32],
) -> Result<u64, RuleError> {
    if runs == 0 {
        return Err(RuleError::ZeroRuns);
    }
    if runs > MAX_JOB_RUNS {
        return Err(RuleError::TooManyRuns);
    }
    if me_level > 10 {
        return Err(RuleError::BadMaterialEfficiency);
    }
    if modifiers_bp.len() > MAX_MODIFIERS {
        return Err(RuleError::TooManyModifiers);
    }
    if modifiers_bp.iter().any(|m| u128::from(*m) > BP) {
        return Err(RuleError::BadModifier);
    }
    if base > MAX_BASE_QUANTITY {
        return Err(RuleError::OutOfRange);
    }
    // Every factor is a whole number of basis points, so the product is an exact fraction over
    // `scale`. Largest case: 1e9 × 1e6 × 1e4^5 = 1e35, inside u128.
    let mut numerator = u128::from(base) * u128::from(runs) * (BP - u128::from(me_level) * 100);
    let mut scale = BP;
    for m in modifiers_bp {
        numerator *= BP - u128::from(*m);
        scale *= BP;
    }
    let hundredths = (numerator * 100 + scale / 2) / scale;
    let whole = hundredths.div_ceil(100);
    let need = whole.max(u128::from(runs));
    u64::try_from(need).map_err(|_| RuleError::OutOfRange)
}

/// Whether `requested` runs fit: an original takes up to [`MAX_JOB_RUNS`]; a copy takes what is
/// left after the runs other active plans already hold.
pub fn validate_runs(
    kind: BlueprintKind,
    runs_remaining: Option<u64>,
    committed_runs: u64,
    requested: u64,
) -> Result<(), RuleError> {
    if requested == 0 {
        return Err(RuleError::ZeroRuns);
    }
    if requested > MAX_JOB_RUNS {
        return Err(RuleError::TooManyRuns);
    }
    match kind {
        BlueprintKind::Original => Ok(()),
        BlueprintKind::Copy => {
            let remaining = runs_remaining.ok_or(RuleError::OutOfRange)?;
            let available = remaining.saturating_sub(committed_runs);
            if requested > available {
                Err(RuleError::RunsExceeded { available })
            } else {
                Ok(())
            }
        }
    }
}

/// Compares our quantities with what the pilot read from the in-game install dialog.
#[must_use]
pub fn compare_preview(ours: &[(TypeId, u64)], preview: &[PreviewLine]) -> Vec<PreviewDiff> {
    let mut out = Vec::new();
    for (type_id, quantity) in ours {
        let seen: Vec<u64> = preview
            .iter()
            .filter(|l| l.type_id == *type_id)
            .map(|l| l.in_game)
            .collect();
        out.push(match seen.as_slice() {
            [] => PreviewDiff::NotInPreview {
                type_id: *type_id,
                ours: *quantity,
            },
            [one] if one == quantity => PreviewDiff::Match {
                type_id: *type_id,
                quantity: *quantity,
            },
            // A type listed twice is ambiguous; report the first and let the pilot fix the entry.
            [first, ..] => PreviewDiff::Differs {
                type_id: *type_id,
                ours: *quantity,
                in_game: *first,
            },
        });
    }
    for line in preview {
        if !ours.iter().any(|(t, _)| *t == line.type_id) {
            out.push(PreviewDiff::NotInPlan {
                type_id: line.type_id,
                in_game: line.in_game,
            });
        }
    }
    out
}

/// A plan's stored lifecycle step, before the clock is applied.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Stored {
    Reserved,
    Installed,
    Delivered,
    Cancelled,
}

/// What the pilot sees. An installed job whose end time passed is `Finished`, not delivered.
#[must_use]
pub fn job_status(stored: Stored, ends_at: Option<UnixMillis>, now: UnixMillis) -> JobStatus {
    match stored {
        Stored::Reserved => JobStatus::Reserved,
        Stored::Delivered => JobStatus::Delivered,
        Stored::Cancelled => JobStatus::Cancelled,
        Stored::Installed => match ends_at {
            Some(end) if end <= now => JobStatus::Finished,
            _ => JobStatus::Running,
        },
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    // Fixtures below are derived by hand from the formula, not read from a game client. The
    // preview procedure in docs/integrations/industry.md is how they are checked against the game.

    #[test]
    fn me_zero_needs_base_times_runs() {
        assert_eq!(material_need(100, 1, 0, &[]), Ok(100));
        assert_eq!(material_need(100, 7, 0, &[]), Ok(700));
    }

    #[test]
    fn me_ten_reduces_ten_percent_and_rounds_up() {
        assert_eq!(material_need(100, 1, 10, &[]), Ok(90));
        assert_eq!(material_need(3, 1, 10, &[]), Ok(3)); // 2.7 rounds up
        assert_eq!(material_need(11, 7, 5, &[]), Ok(74)); // 73.15 rounds up
    }

    #[test]
    fn never_less_than_one_per_run() {
        assert_eq!(material_need(1, 1, 10, &[]), Ok(1)); // 0.9
        assert_eq!(material_need(1, 10, 10, &[]), Ok(10)); // 9, floor is runs
    }

    #[test]
    fn modifiers_multiply_not_add() {
        // 1000 × 10 × 0.90 × 0.99 = 8910; adding the reductions (11%) would give 8900.
        assert_eq!(material_need(1000, 10, 10, &[100]), Ok(8910));
        assert_eq!(material_need(1000, 10, 10, &[100, 100]), Ok(8821)); // 8820.9
    }

    #[test]
    fn rounds_to_two_decimals_before_the_ceiling() {
        // 19999 × 0.9999 = 19997.0001: the two-decimal rounding gives 19997, a bare ceiling 19998.
        assert_eq!(material_need(19_999, 1, 0, &[1]), Ok(19_997));
        // An exact result stays exact: 10000 × 0.9999 = 9999.
        assert_eq!(material_need(10_000, 1, 0, &[1]), Ok(9_999));
    }

    #[test]
    fn splitting_a_job_can_cost_more() {
        // 5 × 2 × 0.9 = 9 in one job; two one-run jobs need 5 each.
        let whole = material_need(5, 2, 10, &[]).unwrap();
        let part = material_need(5, 1, 10, &[]).unwrap();
        assert_eq!(whole, 9);
        assert_eq!(part * 2, 10);
    }

    #[test]
    fn rejects_bad_input() {
        assert_eq!(material_need(5, 0, 0, &[]), Err(RuleError::ZeroRuns));
        assert_eq!(
            material_need(5, MAX_JOB_RUNS + 1, 0, &[]),
            Err(RuleError::TooManyRuns)
        );
        assert_eq!(
            material_need(5, 1, 11, &[]),
            Err(RuleError::BadMaterialEfficiency)
        );
        assert_eq!(
            material_need(5, 1, 0, &[10_001]),
            Err(RuleError::BadModifier)
        );
        assert_eq!(
            material_need(5, 1, 0, &[1, 1, 1, 1, 1]),
            Err(RuleError::TooManyModifiers)
        );
        assert_eq!(
            material_need(MAX_BASE_QUANTITY + 1, 1, 0, &[]),
            Err(RuleError::OutOfRange)
        );
    }

    #[test]
    fn original_takes_any_positive_run_count_up_to_the_cap() {
        let o = BlueprintKind::Original;
        assert_eq!(validate_runs(o, None, 0, 1), Ok(()));
        assert_eq!(validate_runs(o, None, 0, MAX_JOB_RUNS), Ok(()));
        assert_eq!(validate_runs(o, None, 0, 0), Err(RuleError::ZeroRuns));
        assert_eq!(
            validate_runs(o, None, 0, MAX_JOB_RUNS + 1),
            Err(RuleError::TooManyRuns)
        );
    }

    #[test]
    fn copy_is_limited_by_remaining_runs_less_committed() {
        let c = BlueprintKind::Copy;
        assert_eq!(validate_runs(c, Some(5), 0, 5), Ok(()));
        assert_eq!(validate_runs(c, Some(5), 3, 2), Ok(()));
        assert_eq!(
            validate_runs(c, Some(5), 3, 3),
            Err(RuleError::RunsExceeded { available: 2 })
        );
        assert_eq!(
            validate_runs(c, Some(5), 5, 1),
            Err(RuleError::RunsExceeded { available: 0 })
        );
        // Inconsistent data never wraps.
        assert_eq!(
            validate_runs(c, Some(2), 9, 1),
            Err(RuleError::RunsExceeded { available: 0 })
        );
        // A copy without a run count is not usable.
        assert_eq!(validate_runs(c, None, 0, 1), Err(RuleError::OutOfRange));
    }

    #[test]
    fn preview_comparison_names_every_difference() {
        let t = TypeId::new;
        let ours = [(t(34), 90), (t(35), 10), (t(36), 4)];
        let preview = [
            PreviewLine {
                type_id: t(34),
                in_game: 90,
            },
            PreviewLine {
                type_id: t(35),
                in_game: 11,
            },
            PreviewLine {
                type_id: t(37),
                in_game: 2,
            },
        ];
        let diff = compare_preview(&ours, &preview);
        assert!(diff.contains(&PreviewDiff::Match {
            type_id: t(34),
            quantity: 90
        }));
        assert!(diff.contains(&PreviewDiff::Differs {
            type_id: t(35),
            ours: 10,
            in_game: 11
        }));
        assert!(diff.contains(&PreviewDiff::NotInPreview {
            type_id: t(36),
            ours: 4
        }));
        assert!(diff.contains(&PreviewDiff::NotInPlan {
            type_id: t(37),
            in_game: 2
        }));
        assert_eq!(diff.len(), 4);
    }

    #[test]
    fn finished_job_is_not_delivered() {
        let end = UnixMillis(1_000);
        let at = |ms| UnixMillis(ms);
        assert_eq!(
            job_status(Stored::Reserved, None, at(5_000)),
            JobStatus::Reserved
        );
        assert_eq!(
            job_status(Stored::Installed, Some(end), at(999)),
            JobStatus::Running
        );
        assert_eq!(
            job_status(Stored::Installed, Some(end), at(1_000)),
            JobStatus::Finished
        );
        assert_eq!(
            job_status(Stored::Delivered, Some(end), at(9_000)),
            JobStatus::Delivered
        );
        assert_eq!(
            job_status(Stored::Cancelled, None, at(0)),
            JobStatus::Cancelled
        );
        // An installed job with no end time cannot be called finished.
        assert_eq!(
            job_status(Stored::Installed, None, at(9_000)),
            JobStatus::Running
        );
    }

    proptest! {
        #[test]
        fn never_below_runs_and_never_above_unreduced(
            base in 1u64..100_000, runs in 1u64..5_000, me in 0u8..=10,
            m1 in 0u32..=10_000
        ) {
            let need = material_need(base, runs, me, &[m1]).unwrap();
            prop_assert!(need >= runs);
            prop_assert!(need <= base * runs || base * runs < runs);
        }

        #[test]
        fn more_efficiency_never_needs_more(
            base in 1u64..100_000, runs in 1u64..5_000, me in 0u8..10
        ) {
            let lo = material_need(base, runs, me, &[]).unwrap();
            let hi = material_need(base, runs, me + 1, &[]).unwrap();
            prop_assert!(hi <= lo);
        }

        #[test]
        fn splitting_never_needs_less(
            base in 1u64..10_000, a in 1u64..500, b in 1u64..500, me in 0u8..=10
        ) {
            let whole = material_need(base, a + b, me, &[]).unwrap();
            let split = material_need(base, a, me, &[]).unwrap()
                + material_need(base, b, me, &[]).unwrap();
            prop_assert!(split >= whole);
        }
    }
}
