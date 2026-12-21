//! Keeps a backlog's age monotonic across samples (Phase 9 job 9.4, ADR 0026).
//!
//! A provider can only see the newest input: when a fresh snapshot arrives while alerts are still
//! unevaluated, it reports the new, younger due time for the same unfinished work. Carrying the
//! earlier due time forward from the previous sample keeps the age of that work growing, so a
//! newer snapshot cannot hide a stall.
//!
//! Only the same unit of work is carried. A stage with other work due is not proof: one unit can
//! finish between samples while another falls due, and the new one must not inherit the old
//! one's age. Providers name each unit (`StageEvidence::due_units`); a unit is carried only if the
//! previous sample listed it too. Stages whose provider already reports exact ages list nothing
//! and are left alone.

use crate::{Assessment, Evidence, Stage, StageEvidence, UnixMillis};

/// Two samples further apart than this are not treated as one continuous observation: the work
/// may have cleared and returned in between, and the earlier age cannot be vouched for.
pub const CONTINUITY_LIMIT_MS: i64 = 150_000;

/// For every unit that was due in `previous` and is still due now, sets its due time to the
/// earlier of the two, then refreshes the stage's oldest due time from its units. Units that
/// cleared, are new, or belong to a stage that was unknown or has no evidence are left alone.
pub fn carry_due_since(evidence: &mut Evidence, previous: &Assessment, now: UnixMillis) {
    let gap = now.as_i64().saturating_sub(previous.checked_at.as_i64());
    if !(0..=CONTINUITY_LIMIT_MS).contains(&gap) {
        return;
    }
    let slots: [(Stage, &mut Option<StageEvidence>); 3] = [
        (Stage::Collection, &mut evidence.collection),
        (Stage::Evaluation, &mut evidence.evaluation),
        (Stage::Delivery, &mut evidence.delivery),
    ];
    for (stage, slot) in slots {
        let Some(stage_evidence) = slot else { continue };
        if stage_evidence.due_units.is_empty() {
            continue;
        }
        let Some(before) = previous.stages.iter().find(|s| s.stage == stage) else {
            continue;
        };
        for (unit, since) in &mut stage_evidence.due_units {
            if let Some(earlier) = before.due_units.get(unit) {
                *since = (*since).min(*earlier);
            }
        }
        stage_evidence.oldest_due_since = stage_evidence.due_units.values().min().copied();
    }
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::time::Duration;

    use super::*;
    use crate::{
        assess, Assessment, Dependency, DependencyCheck, Evidence, PlatformEvidence, ReasonCode,
        StageEvidence, Thresholds, UnixMillis,
    };

    const NOW: i64 = 1_800_000_000_000;

    fn at(secs: i64) -> UnixMillis {
        UnixMillis(NOW + secs * 1000)
    }
    fn th() -> Thresholds {
        Thresholds::new(Duration::from_secs(300), Duration::from_secs(900))
    }
    fn current(now: i64) -> StageEvidence {
        StageEvidence {
            crossings: None,
            observed_at: at(now),
            expected: 1,
            current: 1,
            outstanding: BTreeMap::new(),
            oldest_due_since: None,
            last_success: None,
            outcomes: BTreeMap::new(),
            due_units: BTreeMap::new(),
        }
    }
    /// Unit `unit` pending, due `age` seconds before `now`.
    fn pending_unit(now: i64, unit: u64, age: i64) -> StageEvidence {
        StageEvidence {
            expected: 2,
            outstanding: BTreeMap::from([(ReasonCode::AlertPending, 1)]),
            oldest_due_since: Some(at(now - age)),
            due_units: BTreeMap::from([(unit, at(now - age))]),
            ..current(now)
        }
    }
    /// The one unit most tests follow.
    fn pending(now: i64, age: i64) -> StageEvidence {
        pending_unit(now, 1, age)
    }
    /// Several units pending at once: `(unit, age)` pairs.
    fn pending_units(now: i64, units: &[(u64, i64)]) -> StageEvidence {
        let due_units: BTreeMap<u64, UnixMillis> = units
            .iter()
            .map(|(unit, age)| (*unit, at(now - age)))
            .collect();
        StageEvidence {
            expected: 1 + units.len() as u64,
            outstanding: BTreeMap::from([(ReasonCode::AlertPending, units.len() as u64)]),
            oldest_due_since: due_units.values().min().copied(),
            due_units,
            ..current(now)
        }
    }
    fn platform(now: i64) -> PlatformEvidence {
        PlatformEvidence {
            observed_at: at(now),
            dependencies: vec![DependencyCheck {
                dependency: Dependency::Database,
                available: Some(true),
                required: true,
            }],
            oldest_due_since: None,
            last_esi_success: None,
        }
    }
    fn evidence(now: i64, evaluation: StageEvidence) -> Evidence {
        Evidence {
            collection: Some(current(now)),
            evaluation: Some(evaluation),
            delivery: Some(current(now)),
            platform: Some(platform(now)),
        }
    }
    fn previous(now: i64, evaluation: StageEvidence) -> Assessment {
        assess(at(now), &evidence(now, evaluation), &th())
    }
    fn due_of(e: &Evidence) -> Option<UnixMillis> {
        e.evaluation.as_ref().unwrap().oldest_due_since
    }

    #[test]
    fn a_newer_snapshot_cannot_reset_a_backlog() {
        // Backlog 200 s old at t=0. A minute later a new snapshot makes the provider say 10 s.
        let prev = previous(0, pending(0, 200));
        let mut ev = evidence(60, pending(60, 10));
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(due_of(&ev), Some(at(-200)));
    }

    #[test]
    fn carrying_survives_several_samples_in_a_row() {
        let mut prev = previous(0, pending(0, 200));
        for t in [60, 120, 180] {
            let mut ev = evidence(t, pending(t, 5));
            carry_due_since(&mut ev, &prev, at(t));
            assert_eq!(due_of(&ev), Some(at(-200)), "t={t}");
            prev = assess(at(t), &ev, &th());
        }
    }

    #[test]
    fn a_cleared_backlog_starts_over() {
        let prev = previous(0, pending(0, 200));
        let mut ev = evidence(60, current(60));
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(due_of(&ev), None);
        // The next backlog is measured from its own start, not from the old one.
        let healthy_prev = assess(at(60), &ev, &th());
        let mut next = evidence(120, pending(120, 3));
        carry_due_since(&mut next, &healthy_prev, at(120));
        assert_eq!(due_of(&next), Some(at(117)));
    }

    #[test]
    fn the_provider_age_wins_when_it_is_older() {
        let prev = previous(0, pending(0, 30));
        let mut ev = evidence(60, pending(60, 500));
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(due_of(&ev), Some(at(-440)));
    }

    #[test]
    fn continuity_is_not_assumed_across_a_gap_in_sampling() {
        let prev = previous(0, pending(0, 200));
        let mut ev = evidence(151, pending(151, 10));
        carry_due_since(&mut ev, &prev, at(151));
        assert_eq!(due_of(&ev), Some(at(141)));
        // Exactly at the limit still counts as continuous.
        let mut ev = evidence(150, pending(150, 10));
        carry_due_since(&mut ev, &prev, at(150));
        assert_eq!(due_of(&ev), Some(at(-200)));
    }

    #[test]
    fn only_the_stage_that_was_overdue_is_carried() {
        let prev = previous(0, pending(0, 200));
        let mut ev = evidence(60, current(60));
        ev.delivery = Some(pending(60, 5));
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(ev.delivery.as_ref().unwrap().oldest_due_since, Some(at(55)));
    }

    #[test]
    fn a_missing_stage_or_previous_unknown_stage_changes_nothing() {
        let mut prev = previous(0, pending(0, 200));
        prev.stages[1].due_units.clear();
        let mut ev = evidence(60, pending(60, 10));
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(due_of(&ev), Some(at(50)));
        let prev = previous(0, pending(0, 200));
        let mut ev = evidence(60, pending(60, 10));
        ev.evaluation = None;
        carry_due_since(&mut ev, &prev, at(60));
        assert!(ev.evaluation.is_none());
    }

    #[test]
    fn a_previous_sample_from_the_future_is_ignored() {
        let prev = previous(0, pending(0, 200));
        let mut ev = evidence(-60, pending(-60, 10));
        carry_due_since(&mut ev, &prev, at(-60));
        assert_eq!(due_of(&ev), Some(at(-70)));
    }

    #[test]
    fn a_new_unit_does_not_inherit_the_age_of_one_that_finished() {
        // Unit 1 was 200 s old and finished between samples. Unit 2 fell due 5 s ago. The stage
        // had due work both times, which is not proof that it is the same work.
        let prev = previous(0, pending_unit(0, 1, 200));
        let mut ev = evidence(60, pending_unit(60, 2, 5));
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(due_of(&ev), Some(at(55)));
        assert_eq!(
            assess(at(60), &ev, &th()).stages[1].oldest_due_age_secs,
            Some(5)
        );
    }

    #[test]
    fn steady_turnover_never_builds_an_age() {
        // Every minute one unit finishes and the next falls due: nothing waits more than 5 s.
        let mut prev = previous(0, pending_unit(0, 0, 5));
        for t in 1..=20_u64 {
            let now = i64::try_from(t).unwrap() * 60;
            let mut ev = evidence(now, pending_unit(now, t, 5));
            carry_due_since(&mut ev, &prev, at(now));
            assert_eq!(due_of(&ev), Some(at(now - 5)), "t={now}");
            prev = assess(at(now), &ev, &th());
            assert_eq!(prev.stages[1].oldest_due_age_secs, Some(5));
        }
    }

    #[test]
    fn the_oldest_unit_that_remains_sets_the_stage_age() {
        // Units 1 (200 s) and 2 (100 s). Unit 1 finishes; unit 2 is still due, and a newer
        // snapshot makes the provider call it 3 s old. Unit 3 is new at 10 s.
        let prev = previous(0, pending_units(0, &[(1, 200), (2, 100)]));
        let mut ev = evidence(60, pending_units(60, &[(2, 3), (3, 10)]));
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(due_of(&ev), Some(at(-100)));
        let units = &ev.evaluation.as_ref().unwrap().due_units;
        assert_eq!(units.get(&2), Some(&at(-100)));
        assert_eq!(units.get(&3), Some(&at(50)));
    }

    #[test]
    fn a_stage_that_names_no_units_keeps_its_own_ages() {
        let prev = previous(0, pending(0, 200));
        let mut ev = evidence(60, current(60));
        ev.delivery = Some(StageEvidence {
            due_units: BTreeMap::new(),
            ..pending(60, 5)
        });
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(ev.delivery.as_ref().unwrap().oldest_due_since, Some(at(55)));
    }

    #[test]
    fn unit_ids_are_stable_and_distinguish_their_parts() {
        assert_eq!(
            crate::due_unit_id(&[1, 2, 3]),
            crate::due_unit_id(&[1, 2, 3])
        );
        assert_ne!(
            crate::due_unit_id(&[1, 2, 3]),
            crate::due_unit_id(&[3, 2, 1])
        );
        assert_ne!(crate::due_unit_id(&[1, 2]), crate::due_unit_id(&[1, 2, 0]));
        // Pinned so a toolchain or refactor cannot silently change stored identities.
        assert_eq!(crate::due_unit_id(&[]), 0xcbf2_9ce4_8422_2325);
    }

    #[test]
    fn stored_units_survive_a_json_round_trip_with_large_ids() {
        // The previous sample is read back from storage as JSON; ids use the whole u64 range.
        let unit = u64::MAX - 7;
        let prev = previous(0, pending_unit(0, unit, 200));
        let json = serde_json::to_string(&prev).unwrap();
        let prev: Assessment = serde_json::from_str(&json).unwrap();
        let mut ev = evidence(60, pending_unit(60, unit, 5));
        carry_due_since(&mut ev, &prev, at(60));
        assert_eq!(due_of(&ev), Some(at(-200)));
    }

    #[test]
    fn the_partition_invariant_survives_carrying() {
        let prev = previous(0, pending(0, 200));
        let mut ev = evidence(60, pending(60, 10));
        carry_due_since(&mut ev, &prev, at(60));
        let a = assess(at(60), &ev, &th());
        let eval = a
            .stages
            .iter()
            .find(|s| s.stage == crate::Stage::Evaluation)
            .unwrap();
        assert_ne!(eval.status, crate::Status::Unknown);
        assert_eq!(eval.oldest_due_age_secs, Some(260));
    }
}
