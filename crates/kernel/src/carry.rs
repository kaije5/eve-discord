//! Keeps a backlog's age monotonic across samples (Phase 9 job 9.4, ADR 0026).
//!
//! A provider can only see the newest input: when a fresh snapshot arrives while alerts are still
//! unevaluated, it reports the new, younger due time. Carrying the earlier due time forward from
//! the previous sample keeps the age of continuously outstanding work growing, so a newer
//! snapshot cannot hide a stall.

use crate::{Assessment, Evidence, Stage, UnixMillis};

/// Two samples further apart than this are not treated as one continuous observation: the work
/// may have cleared and returned in between, and the earlier age cannot be vouched for.
pub const CONTINUITY_LIMIT_MS: i64 = 150_000;

/// For every stage that had due work in `previous` and still has it now, sets its due time to the
/// earlier of the two. Stages that cleared, were unknown, or have no evidence are left alone.
pub fn carry_due_since(evidence: &mut Evidence, previous: &Assessment, now: UnixMillis) {
    let gap = now.as_i64().saturating_sub(previous.checked_at.as_i64());
    if !(0..=CONTINUITY_LIMIT_MS).contains(&gap) {
        return;
    }
    let slots = [
        (Stage::Collection, &mut evidence.collection),
        (Stage::Evaluation, &mut evidence.evaluation),
        (Stage::Delivery, &mut evidence.delivery),
    ];
    for (stage, slot) in slots {
        let Some(stage_evidence) = slot else { continue };
        let Some(current_since) = stage_evidence.oldest_due_since else {
            continue;
        };
        let Some(age_secs) = previous
            .stages
            .iter()
            .find(|s| s.stage == stage)
            .and_then(|s| s.oldest_due_age_secs)
        else {
            continue;
        };
        let previous_since = previous.checked_at.as_i64().saturating_sub(
            i64::try_from(age_secs)
                .unwrap_or(i64::MAX)
                .saturating_mul(1000),
        );
        stage_evidence.oldest_due_since =
            Some(UnixMillis(current_since.as_i64().min(previous_since)));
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
            observed_at: at(now),
            expected: 1,
            current: 1,
            outstanding: BTreeMap::new(),
            oldest_due_since: None,
            last_success: None,
            outcomes: BTreeMap::new(),
        }
    }
    /// One unit pending, due `age` seconds before `now`.
    fn pending(now: i64, age: i64) -> StageEvidence {
        StageEvidence {
            expected: 2,
            outstanding: BTreeMap::from([(ReasonCode::AlertPending, 1)]),
            oldest_due_since: Some(at(now - age)),
            ..current(now)
        }
    }
    fn platform(now: i64) -> PlatformEvidence {
        PlatformEvidence {
            observed_at: at(now),
            dependencies: vec![DependencyCheck {
                dependency: Dependency::Sqlite,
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
        prev.stages[1].oldest_due_age_secs = None;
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
