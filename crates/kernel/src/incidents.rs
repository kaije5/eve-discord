//! Which incidents an assessment asks for (Phase 9 job 9.4). Pure: the sampler stores them.
//!
//! One incident per component and reason. A component whose evidence could not be read
//! (`unknown`) is neither opened nor cleared: absence of evidence is not recovery.

use crate::{Assessment, Outcome, ReasonCode, Stage, Status};

/// One condition the current sample asks to be open.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct IncidentSignal {
    pub component: &'static str,
    pub reason: ReasonCode,
    /// `Degraded` or `Failing`.
    pub severity: Status,
    /// Units behind the signal (alerts, markets, notifications, dependencies); at least 1.
    pub affected: u64,
}

/// What a sample says about incidents.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct IncidentReport {
    pub signals: Vec<IncidentSignal>,
    /// Components with readable evidence. An open incident of a component not listed here stays
    /// open; one of a listed component whose reason is not in `signals` has recovered.
    pub readable: Vec<&'static str>,
}

/// The component name of the platform checks.
pub const PLATFORM: &str = "platform";

/// Evidence codes describe the sample, not the system; they never become incidents.
fn is_evidence(reason: ReasonCode) -> bool {
    matches!(
        reason,
        ReasonCode::EvidenceMissing | ReasonCode::EvidenceStale | ReasonCode::EvidenceInconsistent
    )
}

#[must_use]
pub fn incident_report(assessment: &Assessment) -> IncidentReport {
    let mut report = IncidentReport {
        signals: Vec::new(),
        readable: Vec::new(),
    };
    for stage in &assessment.stages {
        if stage.status == Status::Unknown {
            continue;
        }
        let component = stage_component(stage.stage);
        report.readable.push(component);
        if !matches!(stage.status, Status::Degraded | Status::Failing) {
            continue;
        }
        for reason in &stage.reasons {
            if reason.is_waiting() || is_evidence(*reason) {
                continue;
            }
            let (affected, severity) = match reason {
                ReasonCode::DeliveryFailed => (
                    count(stage.outcomes.get(&Outcome::Failed)),
                    Status::Degraded,
                ),
                ReasonCode::DeliveryUnconfirmed => (
                    count(stage.outcomes.get(&Outcome::Unconfirmed)),
                    Status::Degraded,
                ),
                other => (count(stage.outstanding.get(other)), stage.status),
            };
            report.signals.push(IncidentSignal {
                component,
                reason: *reason,
                severity,
                affected,
            });
        }
    }
    let platform = &assessment.platform;
    if platform.status != Status::Unknown {
        report.readable.push(PLATFORM);
        if matches!(platform.status, Status::Degraded | Status::Failing) {
            for reason in &platform.reasons {
                if is_evidence(*reason) {
                    continue;
                }
                let affected = match reason {
                    ReasonCode::DependencyUnavailable => platform
                        .dependencies
                        .iter()
                        .filter(|d| d.available == Some(false))
                        .count() as u64,
                    _ => 1,
                };
                report.signals.push(IncidentSignal {
                    component: PLATFORM,
                    reason: *reason,
                    severity: platform.status,
                    affected: affected.max(1),
                });
            }
        }
    }
    report
}

fn count(n: Option<&u64>) -> u64 {
    n.copied().unwrap_or(0).max(1)
}

#[must_use]
pub fn stage_component(stage: Stage) -> &'static str {
    stage.name()
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;

    use super::*;
    use crate::{
        assess, Dependency, DependencyCheck, Evidence, PlatformEvidence, StageEvidence, Thresholds,
        UnixMillis,
    };
    use std::time::Duration;

    const NOW: i64 = 1_800_000_000_000;

    fn at(secs: i64) -> UnixMillis {
        UnixMillis(NOW + secs * 1000)
    }
    fn th() -> Thresholds {
        Thresholds::new(Duration::from_secs(300), Duration::from_secs(900))
    }
    fn idle() -> StageEvidence {
        StageEvidence {
            crossings: None,
            due_units: BTreeMap::new(),
            observed_at: at(0),
            expected: 0,
            current: 0,
            outstanding: BTreeMap::new(),
            oldest_due_since: None,
            last_success: None,
            outcomes: BTreeMap::new(),
        }
    }
    fn current(n: u64) -> StageEvidence {
        StageEvidence {
            expected: n,
            current: n,
            ..idle()
        }
    }
    fn lagging(reason: ReasonCode, out: u64, age: i64) -> StageEvidence {
        StageEvidence {
            expected: out + 1,
            current: 1,
            outstanding: BTreeMap::from([(reason, out)]),
            oldest_due_since: Some(at(-age)),
            ..idle()
        }
    }
    fn platform(redis_up: bool) -> PlatformEvidence {
        let check = |dependency, available, required| DependencyCheck {
            dependency,
            available,
            required,
        };
        PlatformEvidence {
            observed_at: at(0),
            dependencies: vec![
                check(Dependency::Database, Some(true), true),
                check(Dependency::Redis, Some(redis_up), true),
                check(Dependency::Gateway, Some(true), false),
            ],
            oldest_due_since: None,
            last_esi_success: None,
        }
    }
    fn assessment(c: StageEvidence, e: StageEvidence, d: StageEvidence) -> Assessment {
        assess(
            at(0),
            &Evidence {
                collection: Some(c),
                evaluation: Some(e),
                delivery: Some(d),
                platform: Some(platform(true)),
            },
            &th(),
        )
    }

    #[test]
    fn healthy_system_asks_for_no_incident_and_reads_every_component() {
        let r = incident_report(&assessment(current(2), current(3), idle()));
        assert!(r.signals.is_empty());
        assert_eq!(
            r.readable,
            vec!["collection", "evaluation", "delivery", "platform"]
        );
    }

    #[test]
    fn a_stalled_stage_opens_one_signal_per_reason_with_its_count() {
        let r = incident_report(&assessment(
            current(1),
            lagging(ReasonCode::AlertPending, 4, 200),
            idle(),
        ));
        assert_eq!(
            r.signals,
            vec![IncidentSignal {
                component: "evaluation",
                reason: ReasonCode::AlertPending,
                severity: Status::Failing,
                affected: 4,
            }]
        );
    }

    #[test]
    fn waiting_reasons_never_become_incidents() {
        let mut e = lagging(ReasonCode::AlertPending, 1, 200);
        e.outstanding.insert(ReasonCode::AlertWaitingInputs, 5);
        e.expected += 5;
        let r = incident_report(&assessment(current(1), e, idle()));
        assert!(r
            .signals
            .iter()
            .all(|s| s.reason != ReasonCode::AlertWaitingInputs));
        assert_eq!(r.signals.len(), 1);
    }

    #[test]
    fn unknown_component_is_not_readable_so_it_cannot_clear_an_incident() {
        let mut ev = Evidence {
            collection: Some(current(1)),
            evaluation: None,
            delivery: Some(idle()),
            platform: Some(platform(true)),
        };
        let r = incident_report(&assess(at(0), &ev, &th()));
        assert!(!r.readable.contains(&"evaluation"));
        assert!(r.signals.is_empty());
        ev.platform = None;
        let r = incident_report(&assess(at(0), &ev, &th()));
        assert!(!r.readable.contains(&PLATFORM));
    }

    #[test]
    fn stale_evidence_is_unknown_not_recovery() {
        let mut old = current(1);
        old.observed_at = at(-121);
        let r = incident_report(&assessment(old, current(1), idle()));
        assert!(!r.readable.contains(&"collection"));
    }

    #[test]
    fn terminal_delivery_warnings_are_degraded_with_outcome_counts() {
        let mut d = current(3);
        d.outcomes.insert(Outcome::Failed, 2);
        d.outcomes.insert(Outcome::Unconfirmed, 1);
        let r = incident_report(&assessment(current(1), current(1), d));
        let find = |reason| {
            r.signals
                .iter()
                .find(|s| s.reason == reason)
                .copied()
                .unwrap()
        };
        assert_eq!(find(ReasonCode::DeliveryFailed).affected, 2);
        assert_eq!(find(ReasonCode::DeliveryUnconfirmed).affected, 1);
        assert_eq!(find(ReasonCode::DeliveryFailed).severity, Status::Degraded);
    }

    #[test]
    fn failed_warning_stays_degraded_while_the_stage_is_failing_for_another_reason() {
        let mut d = lagging(ReasonCode::DeliveryOverdue, 1, 400);
        d.outcomes.insert(Outcome::Failed, 1);
        let r = incident_report(&assessment(current(1), current(1), d));
        let sev = |reason| {
            r.signals
                .iter()
                .find(|s| s.reason == reason)
                .unwrap()
                .severity
        };
        assert_eq!(sev(ReasonCode::DeliveryOverdue), Status::Failing);
        assert_eq!(sev(ReasonCode::DeliveryFailed), Status::Degraded);
    }

    #[test]
    fn required_dependency_down_is_a_platform_incident_counting_dependencies() {
        let a = assess(
            at(0),
            &Evidence {
                collection: Some(idle()),
                evaluation: Some(idle()),
                delivery: Some(idle()),
                platform: Some(platform(false)),
            },
            &th(),
        );
        let r = incident_report(&a);
        assert_eq!(
            r.signals,
            vec![IncidentSignal {
                component: PLATFORM,
                reason: ReasonCode::DependencyUnavailable,
                severity: Status::Failing,
                affected: 1,
            }]
        );
    }

    #[test]
    fn assessment_round_trips_through_json() {
        let mut d = lagging(ReasonCode::DeliveryOverdue, 2, 400);
        d.outcomes.insert(Outcome::Sent, 7);
        let a = assessment(current(1), current(1), d);
        let json = serde_json::to_string(&a).unwrap();
        let back: Assessment = serde_json::from_str(&json).unwrap();
        assert_eq!(a, back);
    }
}
