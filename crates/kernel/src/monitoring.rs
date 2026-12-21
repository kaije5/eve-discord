//! Work-verification evidence and pure assessment rules (Phase 9, ADR 0026).
//!
//! Modules report bounded aggregate evidence through [`StageEvidenceProvider`]. [`assess`] turns
//! the evidence into a status with fixed reason codes. Nothing here reads a clock, a database or
//! the network: the caller passes `now`, so every rule is testable at exact boundaries.
//!
//! Boundary rule: a limit is exceeded only when the age is strictly greater than it. An age equal
//! to a limit keeps the lower status.

use std::collections::BTreeMap;
use std::time::Duration;

use futures_util::future::BoxFuture;
use serde::{Deserialize, Serialize};

use crate::{PortError, UnixMillis};

/// A sample or evidence older than this is `unknown`, never healthy.
pub const MAX_SAMPLE_AGE: Duration = Duration::from_secs(120);

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Status {
    Healthy,
    Idle,
    Degraded,
    Failing,
    Unknown,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Stage {
    Collection,
    Evaluation,
    Delivery,
}

impl Stage {
    /// Fixed label, equal to the serialized form.
    #[must_use]
    pub fn name(self) -> &'static str {
        match self {
            Self::Collection => "collection",
            Self::Evaluation => "evaluation",
            Self::Delivery => "delivery",
        }
    }
}

/// Fixed, low-cardinality reasons. The string form is part of the read API and metric labels.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ReasonCode {
    MarketStale,
    MarketMissing,
    AlertPending,
    AlertWaitingInputs,
    AlertBaselineOutdated,
    AlertDemandMissing,
    DeliveryFailed,
    DeliveryUnconfirmed,
    DeliveryRetryScheduled,
    DeliveryInFlight,
    DeliveryRowMissing,
    DeliveryOverdue,
    DeliveryStuckSending,
    DeliveryBlockedAccount,
    DependencyUnavailable,
    PlatformWorkOverdue,
    EvidenceMissing,
    EvidenceStale,
    EvidenceInconsistent,
}

impl ReasonCode {
    #[must_use]
    pub fn as_str(self) -> &'static str {
        match self {
            Self::MarketStale => "market_stale",
            Self::MarketMissing => "market_missing",
            Self::AlertPending => "alert_pending",
            Self::AlertWaitingInputs => "alert_waiting_inputs",
            Self::AlertBaselineOutdated => "alert_baseline_outdated",
            Self::AlertDemandMissing => "alert_demand_missing",
            Self::DeliveryFailed => "delivery_failed",
            Self::DeliveryUnconfirmed => "delivery_unconfirmed",
            Self::DeliveryRetryScheduled => "delivery_retry_scheduled",
            Self::DeliveryInFlight => "delivery_in_flight",
            Self::DeliveryRowMissing => "delivery_row_missing",
            Self::DeliveryOverdue => "delivery_overdue",
            Self::DeliveryStuckSending => "delivery_stuck_sending",
            Self::DeliveryBlockedAccount => "delivery_blocked_account",
            Self::DependencyUnavailable => "dependency_unavailable",
            Self::PlatformWorkOverdue => "platform_work_overdue",
            Self::EvidenceMissing => "evidence_missing",
            Self::EvidenceStale => "evidence_stale",
            Self::EvidenceInconsistent => "evidence_inconsistent",
        }
    }

    /// Waiting for valid inputs is reported but never overdue by itself: the broken prerequisite
    /// shows up in the stage that owns it (for example a stale market in collection).
    #[must_use]
    pub fn is_waiting(self) -> bool {
        matches!(
            self,
            Self::AlertWaitingInputs | Self::DeliveryRetryScheduled | Self::DeliveryInFlight
        )
    }
}

/// How a delivery ended, counted once per event over a trailing window. A recipient rejection
/// (`Rejected`) is the user's setting, not a Discord outage, and never changes the stage status.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Outcome {
    Sent,
    Cancelled,
    Suppressed,
    Failed,
    Rejected,
    Unconfirmed,
}

/// Aggregate evidence for one stage. Identifiers never leave the owning adapter.
///
/// Partition invariant: `expected == current + sum(outstanding)`. Each unit is counted once.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct StageEvidence {
    /// Shared cutoff used to read this evidence; also the "assessment time" of the measure.
    pub observed_at: UnixMillis,
    pub expected: u64,
    /// Units whose current inputs are accounted for (fresh, evaluated, delivered).
    pub current: u64,
    pub outstanding: BTreeMap<ReasonCode, u64>,
    /// When the oldest non-waiting outstanding unit fell due. Measured from the start of the
    /// obligation (demand start, input change, due time), never reset by newer input.
    /// `Some` exactly when a non-waiting outstanding unit exists.
    pub oldest_due_since: Option<UnixMillis>,
    pub last_success: Option<UnixMillis>,
    /// Outcomes recorded in the trailing window; empty for stages without terminal outcomes.
    /// Independent of the partition: one event is counted once however many attempts it took.
    pub outcomes: BTreeMap<Outcome, u64>,
    /// Opaque identity (see [`due_unit_id`]) of each unit of due work and when it fell due, for
    /// stages whose provider cannot see how long a unit has really been waiting (a new snapshot
    /// restarts its own age). Empty when the provider's `oldest_due_since` is already exact. The
    /// sampler carries a unit's earlier due time forward only while the same unit stays due.
    #[serde(default)]
    pub due_units: BTreeMap<u64, UnixMillis>,
    /// Crossings recorded in the trailing window, counted by when each was created and whatever
    /// became of it (pending, sent, suppressed). Only the delivery stage sets it; `None`
    /// elsewhere. Independent of the partition and of `outcomes`, which count by when a delivery
    /// finished.
    #[serde(default)]
    pub crossings: Option<u64>,
}

impl StageEvidence {
    fn outstanding_total(&self) -> Option<u64> {
        self.outstanding
            .values()
            .try_fold(0u64, |a, v| a.checked_add(*v))
    }

    fn has_due_work(&self) -> bool {
        self.outstanding
            .iter()
            .any(|(r, n)| *n > 0 && !r.is_waiting())
    }

    fn is_consistent(&self) -> bool {
        let Some(out) = self.outstanding_total() else {
            return false;
        };
        self.current.checked_add(out) == Some(self.expected)
            && self.has_due_work() == self.oldest_due_since.is_some()
            && (self.due_units.is_empty()
                || self.due_units.values().min().copied() == self.oldest_due_since)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Dependency {
    /// The PostgreSQL database. Keeps the wire name `sqlite` so stored history, the API and the
    /// `dependency` label stay continuous across the storage change.
    #[serde(rename = "sqlite")]
    Database,
    Redis,
    Gateway,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DependencyCheck {
    pub dependency: Dependency,
    /// `None` when the check timed out or could not run.
    pub available: Option<bool>,
    pub required: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PlatformEvidence {
    pub observed_at: UnixMillis,
    pub dependencies: Vec<DependencyCheck>,
    /// When the oldest due outbox row or job fell due; future schedules and retries are excluded.
    pub oldest_due_since: Option<UnixMillis>,
    pub last_esi_success: Option<UnixMillis>,
}

/// Supplies one stage's evidence. `cutoff` is the shared sampling instant.
pub trait StageEvidenceProvider: Send + Sync {
    fn stage(&self) -> Stage;
    fn collect(&self, cutoff: UnixMillis) -> BoxFuture<'_, Result<StageEvidence, PortError>>;
}

pub trait PlatformEvidenceProvider: Send + Sync {
    fn collect(&self, cutoff: UnixMillis) -> BoxFuture<'_, Result<PlatformEvidence, PortError>>;
}

/// Age limits for one stage. Warn maps to `degraded`, fail to `failing`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Limits {
    pub warn_after: Option<Duration>,
    pub fail_after: Option<Duration>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Thresholds {
    pub collection: Limits,
    pub evaluation: Limits,
    pub delivery: Limits,
    pub platform: Limits,
}

impl Thresholds {
    /// Defaults from the specification. Collection derives from the market configuration:
    /// warn after two refresh intervals, fail past the freshness limit.
    #[must_use]
    pub fn new(orders_refresh: Duration, freshness_limit: Duration) -> Self {
        Self {
            collection: Limits {
                warn_after: Some(orders_refresh.saturating_mul(2)),
                fail_after: Some(freshness_limit),
            },
            evaluation: Limits {
                warn_after: None,
                fail_after: Some(Duration::from_secs(120)),
            },
            delivery: Limits {
                warn_after: None,
                fail_after: Some(Duration::from_secs(300)),
            },
            platform: Limits {
                warn_after: Some(Duration::from_secs(600)),
                fail_after: None,
            },
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct StageAssessment {
    pub stage: Stage,
    pub status: Status,
    pub reasons: Vec<ReasonCode>,
    pub expected: Option<u64>,
    pub current: Option<u64>,
    pub outstanding: BTreeMap<ReasonCode, u64>,
    pub oldest_due_age_secs: Option<u64>,
    pub last_success: Option<UnixMillis>,
    pub outcomes: BTreeMap<Outcome, u64>,
    pub observed_at: Option<UnixMillis>,
    /// The evidence's due units, kept so the next sample can tell which work is still the same.
    /// Never shown by the read API.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub due_units: BTreeMap<u64, UnixMillis>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub crossings: Option<u64>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PlatformAssessment {
    pub status: Status,
    pub reasons: Vec<ReasonCode>,
    pub dependencies: Vec<DependencyCheck>,
    pub oldest_due_age_secs: Option<u64>,
    pub last_esi_success: Option<UnixMillis>,
    pub observed_at: Option<UnixMillis>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Assessment {
    pub checked_at: UnixMillis,
    pub status: Status,
    pub reasons: Vec<ReasonCode>,
    pub stages: Vec<StageAssessment>,
    pub platform: PlatformAssessment,
}

/// Evidence collected for one sample. `None` means the provider failed or timed out.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Evidence {
    pub collection: Option<StageEvidence>,
    pub evaluation: Option<StageEvidence>,
    pub delivery: Option<StageEvidence>,
    pub platform: Option<PlatformEvidence>,
}

/// Assesses one sample. Pure: `now` is the injected UTC clock reading shared by every stage.
#[must_use]
pub fn assess(now: UnixMillis, evidence: &Evidence, limits: &Thresholds) -> Assessment {
    let stages = vec![
        assess_stage(
            Stage::Collection,
            evidence.collection.as_ref(),
            now,
            limits.collection,
        ),
        assess_stage(
            Stage::Evaluation,
            evidence.evaluation.as_ref(),
            now,
            limits.evaluation,
        ),
        assess_stage(
            Stage::Delivery,
            evidence.delivery.as_ref(),
            now,
            limits.delivery,
        ),
    ];
    let platform = assess_platform(evidence.platform.as_ref(), now, limits.platform);

    let all = stages
        .iter()
        .map(|s| s.status)
        .chain(std::iter::once(platform.status));
    let status = overall(all, stages.iter().any(|s| s.status == Status::Healthy));

    let mut reasons: Vec<ReasonCode> = stages
        .iter()
        .filter(|s| is_unhealthy(s.status))
        .flat_map(|s| s.reasons.iter().copied())
        .chain(
            is_unhealthy(platform.status)
                .then(|| platform.reasons.iter().copied())
                .into_iter()
                .flatten(),
        )
        .collect();
    reasons.sort();
    reasons.dedup();

    Assessment {
        checked_at: now,
        status,
        reasons,
        stages,
        platform,
    }
}

fn is_unhealthy(s: Status) -> bool {
    matches!(s, Status::Degraded | Status::Failing | Status::Unknown)
}

/// Priority: failing, unknown, degraded, healthy for active work, then idle.
fn overall(statuses: impl Iterator<Item = Status>, active_work_healthy: bool) -> Status {
    let (mut failing, mut unknown, mut degraded) = (false, false, false);
    for s in statuses {
        match s {
            Status::Failing => failing = true,
            Status::Unknown => unknown = true,
            Status::Degraded => degraded = true,
            Status::Healthy | Status::Idle => {}
        }
    }
    if failing {
        Status::Failing
    } else if unknown {
        Status::Unknown
    } else if degraded {
        Status::Degraded
    } else if active_work_healthy {
        Status::Healthy
    } else {
        Status::Idle
    }
}

fn age_ms(now: UnixMillis, since: UnixMillis) -> u64 {
    u64::try_from(now.0.saturating_sub(since.0)).unwrap_or(0)
}

fn exceeds(age_ms: u64, limit: Option<Duration>) -> bool {
    limit.is_some_and(|l| u128::from(age_ms) > l.as_millis())
}

fn is_stale(now: UnixMillis, observed_at: UnixMillis) -> bool {
    exceeds(age_ms(now, observed_at), Some(MAX_SAMPLE_AGE))
}

fn age_status(age_ms: u64, limits: Limits) -> Status {
    if exceeds(age_ms, limits.fail_after) {
        Status::Failing
    } else if exceeds(age_ms, limits.warn_after) {
        Status::Degraded
    } else {
        Status::Healthy
    }
}

fn assess_stage(
    stage: Stage,
    evidence: Option<&StageEvidence>,
    now: UnixMillis,
    limits: Limits,
) -> StageAssessment {
    let unknown = |reason, e: Option<&StageEvidence>| StageAssessment {
        stage,
        status: Status::Unknown,
        reasons: vec![reason],
        expected: e.map(|e| e.expected),
        current: e.map(|e| e.current),
        outstanding: e.map(|e| e.outstanding.clone()).unwrap_or_default(),
        oldest_due_age_secs: None,
        last_success: e.and_then(|e| e.last_success),
        outcomes: e.map(|e| e.outcomes.clone()).unwrap_or_default(),
        observed_at: e.map(|e| e.observed_at),
        due_units: BTreeMap::new(),
        crossings: e.and_then(|e| e.crossings),
    };
    let Some(e) = evidence else {
        return unknown(ReasonCode::EvidenceMissing, None);
    };
    if is_stale(now, e.observed_at) {
        return unknown(ReasonCode::EvidenceStale, Some(e));
    }
    if !e.is_consistent() {
        return unknown(ReasonCode::EvidenceInconsistent, Some(e));
    }
    let age = e.oldest_due_since.map(|since| age_ms(now, since));
    let status = match age {
        _ if e.expected == 0 => Status::Idle,
        Some(a) => age_status(a, limits),
        None => Status::Healthy,
    };
    // Terminal failures in the window are warnings; they never mask a worse status.
    let failed = e.outcomes.get(&Outcome::Failed).is_some_and(|n| *n > 0);
    let unconfirmed = e
        .outcomes
        .get(&Outcome::Unconfirmed)
        .is_some_and(|n| *n > 0);
    let mut reasons: Vec<ReasonCode> = e
        .outstanding
        .iter()
        .filter(|(_, n)| **n > 0)
        .map(|(r, _)| *r)
        .collect();
    if failed {
        reasons.push(ReasonCode::DeliveryFailed);
    }
    if unconfirmed {
        reasons.push(ReasonCode::DeliveryUnconfirmed);
    }
    let status = if (failed || unconfirmed) && matches!(status, Status::Idle | Status::Healthy) {
        Status::Degraded
    } else {
        status
    };
    StageAssessment {
        stage,
        status,
        reasons,
        expected: Some(e.expected),
        current: Some(e.current),
        outstanding: e.outstanding.clone(),
        oldest_due_age_secs: age.map(|a| a / 1000),
        last_success: e.last_success,
        outcomes: e.outcomes.clone(),
        observed_at: Some(e.observed_at),
        due_units: e.due_units.clone(),
        crossings: e.crossings,
    }
}

/// A stable identity for one unit of due work, from the parts that make it the same work on the
/// next sample. FNV-1a, so it does not change between runs or toolchains.
#[must_use]
pub fn due_unit_id(parts: &[i64]) -> u64 {
    let mut hash: u64 = 0xcbf2_9ce4_8422_2325;
    for part in parts {
        for byte in part.to_le_bytes() {
            hash ^= u64::from(byte);
            hash = hash.wrapping_mul(0x0100_0000_01b3);
        }
    }
    hash
}

fn assess_platform(
    evidence: Option<&PlatformEvidence>,
    now: UnixMillis,
    limits: Limits,
) -> PlatformAssessment {
    let unknown = |reason, e: Option<&PlatformEvidence>| PlatformAssessment {
        status: Status::Unknown,
        reasons: vec![reason],
        dependencies: e.map(|e| e.dependencies.clone()).unwrap_or_default(),
        oldest_due_age_secs: None,
        last_esi_success: e.and_then(|e| e.last_esi_success),
        observed_at: e.map(|e| e.observed_at),
    };
    let Some(e) = evidence else {
        return unknown(ReasonCode::EvidenceMissing, None);
    };
    if is_stale(now, e.observed_at) {
        return unknown(ReasonCode::EvidenceStale, Some(e));
    }
    let age = e.oldest_due_since.map(|since| age_ms(now, since));
    let required_down = e
        .dependencies
        .iter()
        .any(|d| d.required && d.available == Some(false));
    let optional_down = e
        .dependencies
        .iter()
        .any(|d| !d.required && d.available == Some(false));
    let unreadable = e.dependencies.iter().any(|d| d.available.is_none());
    let overdue = age.is_some_and(|a| exceeds(a, limits.warn_after));

    let status = if required_down || age.is_some_and(|a| exceeds(a, limits.fail_after)) {
        Status::Failing
    } else if unreadable {
        Status::Unknown
    } else if optional_down || overdue {
        Status::Degraded
    } else {
        Status::Healthy
    };
    let mut reasons = Vec::new();
    if required_down || optional_down {
        reasons.push(ReasonCode::DependencyUnavailable);
    }
    if unreadable {
        reasons.push(ReasonCode::EvidenceMissing);
    }
    if overdue {
        reasons.push(ReasonCode::PlatformWorkOverdue);
    }
    PlatformAssessment {
        status,
        reasons,
        dependencies: e.dependencies.clone(),
        oldest_due_age_secs: age.map(|a| a / 1000),
        last_esi_success: e.last_esi_success,
        observed_at: Some(e.observed_at),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use proptest::prelude::*;

    const NOW: i64 = 1_800_000_000_000;

    fn ms(secs: u64) -> i64 {
        i64::try_from(secs).unwrap() * 1000
    }
    fn at(offset_secs: i64) -> UnixMillis {
        UnixMillis(NOW + offset_secs * 1000)
    }
    fn th() -> Thresholds {
        Thresholds::new(Duration::from_secs(300), Duration::from_secs(900))
    }
    fn idle_stage() -> StageEvidence {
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
    fn current_stage(n: u64) -> StageEvidence {
        StageEvidence {
            expected: n,
            current: n,
            last_success: Some(at(-30)),
            ..idle_stage()
        }
    }
    /// `n` units current and `out` outstanding for `reason`, oldest due `age` seconds ago.
    fn lagging(n: u64, out: u64, reason: ReasonCode, age: u64) -> StageEvidence {
        StageEvidence {
            expected: n + out,
            current: n,
            outstanding: BTreeMap::from([(reason, out)]),
            oldest_due_since: Some(UnixMillis(NOW - ms(age))),
            last_success: Some(at(-300)),
            ..idle_stage()
        }
    }
    fn platform_ok() -> PlatformEvidence {
        PlatformEvidence {
            observed_at: at(0),
            dependencies: vec![
                DependencyCheck {
                    dependency: Dependency::Database,
                    available: Some(true),
                    required: true,
                },
                DependencyCheck {
                    dependency: Dependency::Redis,
                    available: Some(true),
                    required: true,
                },
                DependencyCheck {
                    dependency: Dependency::Gateway,
                    available: Some(true),
                    required: false,
                },
            ],
            oldest_due_since: None,
            last_esi_success: Some(at(-60)),
        }
    }
    fn evidence(c: StageEvidence, e: StageEvidence, d: StageEvidence) -> Evidence {
        Evidence {
            collection: Some(c),
            evaluation: Some(e),
            delivery: Some(d),
            platform: Some(platform_ok()),
        }
    }
    fn run(ev: &Evidence) -> Assessment {
        assess(at(0), ev, &th())
    }
    fn stage_of(a: &Assessment, s: Stage) -> &StageAssessment {
        a.stages.iter().find(|x| x.stage == s).unwrap()
    }

    #[test]
    fn no_demand_is_idle_not_unknown() {
        let a = run(&evidence(idle_stage(), idle_stage(), idle_stage()));
        assert_eq!(a.status, Status::Idle);
        assert_eq!(stage_of(&a, Stage::Collection).status, Status::Idle);
        assert!(a.reasons.is_empty());
    }

    #[test]
    fn missing_evidence_is_unknown_never_idle() {
        let mut ev = evidence(idle_stage(), idle_stage(), idle_stage());
        ev.evaluation = None;
        let a = run(&ev);
        let s = stage_of(&a, Stage::Evaluation);
        assert_eq!(s.status, Status::Unknown);
        assert_eq!(s.reasons, vec![ReasonCode::EvidenceMissing]);
        assert_eq!(s.expected, None);
        assert_eq!(a.status, Status::Unknown);
    }

    #[test]
    fn missing_platform_evidence_is_unknown() {
        let mut ev = evidence(current_stage(1), current_stage(1), current_stage(1));
        ev.platform = None;
        let a = run(&ev);
        assert_eq!(a.platform.status, Status::Unknown);
        assert_eq!(a.status, Status::Unknown);
    }

    #[test]
    fn quiet_but_current_market_is_healthy() {
        // Zero crossings, zero deliveries expected: nothing in the evidence says "triggers".
        let a = run(&evidence(current_stage(3), current_stage(2), idle_stage()));
        assert_eq!(a.status, Status::Healthy);
        assert_eq!(stage_of(&a, Stage::Delivery).status, Status::Idle);
    }

    #[test]
    fn collection_age_boundaries_are_exclusive() {
        let r = ReasonCode::MarketStale;
        let status = |age| {
            let a = run(&evidence(lagging(1, 1, r, age), idle_stage(), idle_stage()));
            stage_of(&a, Stage::Collection).status
        };
        assert_eq!(status(600), Status::Healthy, "exactly two intervals");
        assert_eq!(status(601), Status::Degraded);
        assert_eq!(status(900), Status::Degraded, "exactly the freshness limit");
        assert_eq!(status(901), Status::Failing);
    }

    #[test]
    fn evaluation_fails_only_after_two_minutes() {
        let r = ReasonCode::AlertPending;
        let status = |age| {
            let a = run(&evidence(
                current_stage(1),
                lagging(0, 1, r, age),
                idle_stage(),
            ));
            stage_of(&a, Stage::Evaluation).status
        };
        assert_eq!(status(120), Status::Healthy);
        assert_eq!(status(121), Status::Failing);
    }

    #[test]
    fn delivery_fails_only_after_five_minutes() {
        let r = ReasonCode::DeliveryOverdue;
        let status = |age| {
            let a = run(&evidence(
                current_stage(1),
                current_stage(1),
                lagging(0, 1, r, age),
            ));
            stage_of(&a, Stage::Delivery).status
        };
        assert_eq!(status(300), Status::Healthy);
        assert_eq!(status(301), Status::Failing);
    }

    #[test]
    fn platform_overdue_work_warns_after_ten_minutes() {
        let status = |age: i64| {
            let mut ev = evidence(idle_stage(), idle_stage(), idle_stage());
            let mut p = platform_ok();
            p.oldest_due_since = Some(at(-age));
            ev.platform = Some(p);
            run(&ev).platform
        };
        assert_eq!(status(600).status, Status::Healthy);
        let late = status(601);
        assert_eq!(late.status, Status::Degraded);
        assert_eq!(late.reasons, vec![ReasonCode::PlatformWorkOverdue]);
    }

    #[test]
    fn required_dependency_down_fails_even_when_idle() {
        let mut ev = evidence(idle_stage(), idle_stage(), idle_stage());
        let mut p = platform_ok();
        p.dependencies[1].available = Some(false);
        ev.platform = Some(p);
        let a = run(&ev);
        assert_eq!(a.platform.status, Status::Failing);
        assert_eq!(a.platform.reasons, vec![ReasonCode::DependencyUnavailable]);
        assert_eq!(a.status, Status::Failing);
    }

    #[test]
    fn optional_dependency_down_degrades_and_timeout_is_unknown() {
        let mut p = platform_ok();
        p.dependencies[2].available = Some(false);
        let mut ev = evidence(idle_stage(), idle_stage(), idle_stage());
        ev.platform = Some(p);
        assert_eq!(run(&ev).platform.status, Status::Degraded);

        let mut p = platform_ok();
        p.dependencies[0].available = None;
        ev.platform = Some(p);
        assert_eq!(run(&ev).platform.status, Status::Unknown);
    }

    #[test]
    fn failing_outranks_unknown_outranks_degraded() {
        let degraded = lagging(1, 1, ReasonCode::MarketStale, 700);
        let failing = lagging(0, 1, ReasonCode::AlertPending, 500);
        let mut ev = evidence(degraded.clone(), current_stage(1), idle_stage());
        assert_eq!(run(&ev).status, Status::Degraded);
        ev.delivery = None;
        assert_eq!(run(&ev).status, Status::Unknown);
        ev.evaluation = Some(failing);
        let a = run(&ev);
        assert_eq!(a.status, Status::Failing);
        // One bad stage never hides the others' detail.
        assert_eq!(stage_of(&a, Stage::Collection).status, Status::Degraded);
        assert_eq!(stage_of(&a, Stage::Delivery).status, Status::Unknown);
    }

    #[test]
    fn stale_evidence_is_unknown_with_original_timestamps() {
        let mut old = current_stage(2);
        old.observed_at = at(-121);
        let a = run(&evidence(old.clone(), current_stage(1), current_stage(1)));
        let s = stage_of(&a, Stage::Collection);
        assert_eq!(s.status, Status::Unknown);
        assert_eq!(s.reasons, vec![ReasonCode::EvidenceStale]);
        assert_eq!(s.observed_at, Some(old.observed_at));
        assert_eq!(s.last_success, old.last_success);

        old.observed_at = at(-120);
        let a = run(&evidence(old, current_stage(1), current_stage(1)));
        assert_eq!(stage_of(&a, Stage::Collection).status, Status::Healthy);
    }

    #[test]
    fn broken_partition_is_unknown() {
        let mut bad = current_stage(2);
        bad.expected = 5;
        let a = run(&evidence(bad, idle_stage(), idle_stage()));
        let s = stage_of(&a, Stage::Collection);
        assert_eq!(s.status, Status::Unknown);
        assert_eq!(s.reasons, vec![ReasonCode::EvidenceInconsistent]);

        // Outstanding due work with no due time cannot be aged, so it must not look healthy.
        let mut no_age = lagging(0, 1, ReasonCode::AlertPending, 10);
        no_age.oldest_due_since = None;
        let a = run(&evidence(idle_stage(), no_age, idle_stage()));
        assert_eq!(stage_of(&a, Stage::Evaluation).status, Status::Unknown);
    }

    #[test]
    fn waiting_for_inputs_is_reported_but_not_overdue() {
        let waiting = StageEvidence {
            expected: 2,
            current: 1,
            outstanding: BTreeMap::from([(ReasonCode::AlertWaitingInputs, 1)]),
            oldest_due_since: None,
            last_success: Some(at(-10)),
            ..idle_stage()
        };
        let a = run(&evidence(current_stage(1), waiting, idle_stage()));
        let s = stage_of(&a, Stage::Evaluation);
        assert_eq!(s.status, Status::Healthy);
        assert_eq!(s.reasons, vec![ReasonCode::AlertWaitingInputs]);
    }

    #[test]
    fn lagging_stage_lists_outstanding_reasons_and_age() {
        let a = run(&evidence(
            current_stage(1),
            lagging(4, 2, ReasonCode::AlertBaselineOutdated, 200),
            idle_stage(),
        ));
        let s = stage_of(&a, Stage::Evaluation);
        assert_eq!(s.status, Status::Failing);
        assert_eq!(s.reasons, vec![ReasonCode::AlertBaselineOutdated]);
        assert_eq!(s.oldest_due_age_secs, Some(200));
        assert_eq!((s.expected, s.current), (Some(6), Some(4)));
    }

    #[test]
    fn stage_names_match_serde() {
        for s in [Stage::Collection, Stage::Evaluation, Stage::Delivery] {
            assert_eq!(
                serde_json::to_string(&s).unwrap(),
                format!("\"{}\"", s.name())
            );
        }
    }

    #[test]
    fn reason_codes_are_fixed_strings_matching_serde() {
        for r in [
            ReasonCode::MarketStale,
            ReasonCode::DeliveryBlockedAccount,
            ReasonCode::EvidenceInconsistent,
        ] {
            assert_eq!(
                serde_json::to_string(&r).unwrap(),
                format!("\"{}\"", r.as_str())
            );
        }
    }

    fn with_outcomes(mut e: StageEvidence, o: &[(Outcome, u64)]) -> StageEvidence {
        e.outcomes = o.iter().copied().collect();
        e
    }

    #[test]
    fn terminal_failures_in_the_window_warn_even_when_nothing_is_due() {
        let e = with_outcomes(idle_stage(), &[(Outcome::Sent, 4), (Outcome::Failed, 1)]);
        let a = run(&evidence(idle_stage(), idle_stage(), e));
        let s = stage_of(&a, Stage::Delivery);
        assert_eq!(s.status, Status::Degraded);
        assert_eq!(s.reasons, vec![ReasonCode::DeliveryFailed]);
        assert_eq!(s.outcomes[&Outcome::Sent], 4);
        assert_eq!(a.status, Status::Degraded);
    }

    #[test]
    fn unconfirmed_is_a_separate_reason() {
        let e = with_outcomes(current_stage(2), &[(Outcome::Unconfirmed, 1)]);
        let a = run(&evidence(idle_stage(), idle_stage(), e));
        let s = stage_of(&a, Stage::Delivery);
        assert_eq!(s.status, Status::Degraded);
        assert_eq!(s.reasons, vec![ReasonCode::DeliveryUnconfirmed]);
    }

    #[test]
    fn recipient_rejection_and_suppression_never_degrade() {
        let e = with_outcomes(
            current_stage(3),
            &[
                (Outcome::Rejected, 5),
                (Outcome::Suppressed, 2),
                (Outcome::Cancelled, 1),
            ],
        );
        let a = run(&evidence(idle_stage(), idle_stage(), e));
        assert_eq!(stage_of(&a, Stage::Delivery).status, Status::Healthy);
    }

    #[test]
    fn a_failure_warning_never_masks_a_failing_or_unknown_stage() {
        let overdue = with_outcomes(
            lagging(0, 1, ReasonCode::DeliveryOverdue, 400),
            &[(Outcome::Failed, 1)],
        );
        let a = run(&evidence(idle_stage(), idle_stage(), overdue));
        let s = stage_of(&a, Stage::Delivery);
        assert_eq!(s.status, Status::Failing);
        assert!(s.reasons.contains(&ReasonCode::DeliveryOverdue));
        let mut stale = with_outcomes(idle_stage(), &[(Outcome::Failed, 1)]);
        stale.observed_at = at(-500);
        let a = run(&evidence(idle_stage(), idle_stage(), stale));
        assert_eq!(stage_of(&a, Stage::Delivery).status, Status::Unknown);
    }

    #[test]
    fn scheduled_retries_and_in_flight_sends_are_waiting_not_overdue() {
        let e = StageEvidence {
            expected: 3,
            current: 1,
            outstanding: BTreeMap::from([
                (ReasonCode::DeliveryRetryScheduled, 1),
                (ReasonCode::DeliveryInFlight, 1),
            ]),
            oldest_due_since: None,
            last_success: Some(at(-5)),
            ..idle_stage()
        };
        let a = run(&evidence(idle_stage(), idle_stage(), e));
        let s = stage_of(&a, Stage::Delivery);
        assert_eq!(s.status, Status::Healthy);
        assert_eq!(s.oldest_due_age_secs, None);
    }

    proptest! {
        /// Time only moves forward: with the same due time, a later check never reports a younger
        /// age or a milder status, however the other counts change. A new snapshot (more
        /// `current`) cannot hide a backlog because `oldest_due_since` is carried, not recomputed.
        #[test]
        fn overdue_age_and_status_are_monotonic(
            t1 in 0u64..4000, dt in 0u64..4000, cur1 in 0u64..50, cur2 in 0u64..50, out in 1u64..50,
        ) {
            let since = UnixMillis(NOW - ms(t1));
            let build = |cur: u64| {
                let mut e = lagging(cur, out, ReasonCode::AlertPending, 0);
                e.oldest_due_since = Some(since);
                e
            };
            let first = assess(
                at(0),
                &evidence(current_stage(1), build(cur1), idle_stage()),
                &th(),
            );
            let later_now = UnixMillis(NOW + ms(dt));
            let mut ev2 = evidence(current_stage(1), build(cur2), idle_stage());
            ev2.collection.as_mut().unwrap().observed_at = later_now;
            ev2.evaluation.as_mut().unwrap().observed_at = later_now;
            ev2.delivery.as_mut().unwrap().observed_at = later_now;
            ev2.platform.as_mut().unwrap().observed_at = later_now;
            let second = assess(later_now, &ev2, &th());
            let (a, b) = (stage_of(&first, Stage::Evaluation), stage_of(&second, Stage::Evaluation));
            prop_assert!(a.oldest_due_age_secs <= b.oldest_due_age_secs);
            prop_assert!(severity(a.status) <= severity(b.status));
        }

        /// Every unit lands in exactly one bucket: any evidence that breaks the partition is
        /// unknown, any that keeps it is not.
        #[test]
        fn partition_invariant_decides_consistency(
            current in 0u64..100, out in 0u64..100, delta in 0u64..3,
        ) {
            let mut e = if out == 0 { current_stage(current) } else { lagging(current, out, ReasonCode::MarketStale, 10) };
            e.expected += delta;
            let a = run(&evidence(e, idle_stage(), idle_stage()));
            let s = stage_of(&a, Stage::Collection);
            prop_assert_eq!(s.status == Status::Unknown, delta != 0);
        }
    }

    fn severity(s: Status) -> u8 {
        match s {
            Status::Idle | Status::Healthy => 0,
            Status::Degraded => 1,
            Status::Failing => 2,
            Status::Unknown => 3,
        }
    }
}
