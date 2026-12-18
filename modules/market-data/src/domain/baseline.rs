//! Volume-weighted historical average over complete UTC days (ADR 0009).

use std::collections::BTreeMap;

use kernel::{BaselineView, Isk, UnixMillis};
use rust_decimal::Decimal;

const MS_PER_DAY: i64 = 86_400_000;

/// A UTC calendar day, as days since 1970-01-01.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub struct UnixDay(pub i32);

impl UnixDay {
    /// The UTC day containing `at`.
    #[must_use]
    pub fn containing(at: UnixMillis) -> UnixDay {
        UnixDay(i32::try_from(at.as_i64().div_euclid(MS_PER_DAY)).unwrap_or(i32::MAX))
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct HistoryDayInput {
    pub day: UnixDay,
    pub average: Isk,
    pub volume: u64,
}

/// `sum(average x volume) / sum(volume)` over the `window_days` complete days before `today`
/// (today itself is incomplete). Gaps are skipped, a day with `average <= 0` is dropped, and a
/// zero total volume or an empty window gives `None`, never zero. Rounded half up to hundredths.
#[must_use]
pub fn baseline(
    days: &[HistoryDayInput],
    today: UnixDay,
    window_days: u32,
) -> Option<BaselineView> {
    let first = i64::from(today.0) - i64::from(window_days);
    let mut by_day: BTreeMap<i32, &HistoryDayInput> = BTreeMap::new();
    for d in days {
        let day = i64::from(d.day.0);
        if day >= first && day < i64::from(today.0) && d.average.hundredths() > 0 {
            by_day.insert(d.day.0, d);
        }
    }
    let mut weighted: i128 = 0;
    let mut total: u64 = 0;
    let mut used: u32 = 0;
    for d in by_day.values().filter(|d| d.volume > 0) {
        let part = i128::from(d.average.hundredths()).checked_mul(i128::from(d.volume))?;
        weighted = weighted.checked_add(part)?;
        total = total.checked_add(d.volume)?;
        used += 1;
    }
    if total == 0 {
        return None;
    }
    let total_wide = i128::from(total);
    let average = weighted.checked_mul(2)?.checked_add(total_wide)? / (total_wide * 2);
    Some(BaselineView {
        average: Isk::from_hundredths(i64::try_from(average).ok()?),
        days_used: used,
        total_volume: total,
        window_days,
        // Filled from the stored revision by the reader.
        computed_at: kernel::UnixMillis(0),
    })
}

/// `(current - average) / average x 100`, exact; `None` when the average is zero.
#[must_use]
pub fn deviation_percent(current: Isk, average: Isk) -> Option<Decimal> {
    if average.hundredths() == 0 {
        return None;
    }
    let current = current.to_decimal();
    let average = average.to_decimal();
    current
        .checked_sub(average)?
        .checked_div(average)?
        .checked_mul(Decimal::ONE_HUNDRED)
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    fn d(day: i32, average: i64, volume: u64) -> HistoryDayInput {
        HistoryDayInput {
            day: UnixDay(day),
            average: Isk::from_hundredths(average),
            volume,
        }
    }

    const TODAY: UnixDay = UnixDay(1000);

    #[test]
    fn baseline_is_volume_weighted() {
        // 100.00 x 1 and 200.00 x 3 give 175.00.
        let b = baseline(&[d(999, 10_000, 1), d(998, 20_000, 3)], TODAY, 7).unwrap();
        assert_eq!(b.average, Isk::from_hundredths(17_500));
        assert_eq!(b.days_used, 2);
        assert_eq!(b.total_volume, 4);
        assert_eq!(b.window_days, 7);
    }

    #[test]
    fn baseline_skips_gaps_today_and_days_outside_the_window() {
        let days = [
            d(1000, 99_999, 100), // today: incomplete
            d(999, 10_000, 1),
            d(996, 30_000, 1), // gap days 997, 998 are simply absent
            d(993, 50_000, 1), // first day of a 7-day window is 993
            d(992, 90_000, 1), // outside
        ];
        let b = baseline(&days, TODAY, 7).unwrap();
        assert_eq!(b.days_used, 3);
        assert_eq!(b.average, Isk::from_hundredths(30_000));
    }

    #[test]
    fn baseline_none_for_zero_volume_or_no_days() {
        assert_eq!(baseline(&[d(999, 10_000, 0)], TODAY, 7), None);
        assert_eq!(baseline(&[], TODAY, 7), None);
        assert_eq!(baseline(&[d(900, 10_000, 5)], TODAY, 7), None);
    }

    #[test]
    fn baseline_ignores_zero_average_day() {
        let b = baseline(&[d(999, 0, 1_000), d(998, 10_000, 2)], TODAY, 7).unwrap();
        assert_eq!(b.average, Isk::from_hundredths(10_000));
        assert_eq!(b.days_used, 1);
    }

    #[test]
    fn baseline_rounds_half_up_to_hundredths() {
        // (1 x 1 + 2 x 1) / 2 = 1.5 hundredths -> 2
        let b = baseline(&[d(999, 1, 1), d(998, 2, 1)], TODAY, 7).unwrap();
        assert_eq!(b.average, Isk::from_hundredths(2));
    }

    #[test]
    fn baseline_overflow_is_none_not_a_panic() {
        let days = [d(999, i64::MAX, u64::MAX), d(998, i64::MAX, u64::MAX)];
        assert_eq!(baseline(&days, TODAY, 7), None);
    }

    #[test]
    fn deviation_percent_example() {
        // Average 150,000 ISK, current 180,000 ISK: +20 %.
        let dev = deviation_percent(
            Isk::from_hundredths(18_000_000),
            Isk::from_hundredths(15_000_000),
        )
        .unwrap();
        assert_eq!(dev, Decimal::from(20));
        let below = deviation_percent(
            Isk::from_hundredths(12_000_000),
            Isk::from_hundredths(15_000_000),
        )
        .unwrap();
        assert_eq!(below, Decimal::from(-20));
    }

    #[test]
    fn deviation_none_for_zero_average() {
        assert_eq!(
            deviation_percent(Isk::from_hundredths(100), Isk::from_hundredths(0)),
            None
        );
    }

    #[test]
    fn day_containing_uses_utc() {
        assert_eq!(UnixDay::containing(UnixMillis(0)), UnixDay(0));
        assert_eq!(UnixDay::containing(UnixMillis(86_399_999)), UnixDay(0));
        assert_eq!(UnixDay::containing(UnixMillis(86_400_000)), UnixDay(1));
        assert_eq!(UnixDay::containing(UnixMillis(-1)), UnixDay(-1));
    }

    proptest! {
        #[test]
        fn baseline_between_min_and_max_daily_average(
            rows in proptest::collection::vec((1i64..1_000_000_000, 1u64..1_000_000), 1..20),
        ) {
            let days: Vec<HistoryDayInput> = rows
                .iter()
                .enumerate()
                .map(|(i, (avg, vol))| d(999 - i32::try_from(i).unwrap(), *avg, *vol))
                .collect();
            let b = baseline(&days, TODAY, 30).unwrap();
            let min = rows.iter().map(|r| r.0).min().unwrap();
            let max = rows.iter().map(|r| r.0).max().unwrap();
            prop_assert!(b.average.hundredths() >= min && b.average.hundredths() <= max);
        }
    }
}
