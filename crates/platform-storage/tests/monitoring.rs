#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::collections::BTreeMap;
use std::time::Duration;

use kernel::{
    assess, Assessment, Dependency, DependencyCheck, Evidence, Outcome, PlatformEvidence,
    ReasonCode, StageEvidence, Status, Thresholds, UnixMillis,
};
use platform_storage::monitoring::{self, TransitionKind, BUCKET_MS};

/// 2027-01-15 00:00:00 UTC, a multiple of the bucket length and of a day.
const DAY: i64 = 1_800_057_600_000;

const fn minute(n: i64) -> i64 {
    n * 60_000
}
fn at(ms: i64) -> UnixMillis {
    UnixMillis(ms)
}
fn th() -> Thresholds {
    Thresholds::new(Duration::from_secs(300), Duration::from_secs(900))
}
fn idle(now: i64) -> StageEvidence {
    StageEvidence {
        crossings: None,
        due_units: BTreeMap::new(),
        observed_at: at(now),
        expected: 0,
        current: 0,
        outstanding: BTreeMap::new(),
        oldest_due_since: None,
        last_success: None,
        outcomes: BTreeMap::new(),
    }
}
fn current(now: i64, n: u64) -> StageEvidence {
    StageEvidence {
        expected: n,
        current: n,
        ..idle(now)
    }
}
/// `out` units outstanding for `reason`, oldest due `age_secs` before `now`.
fn lagging(now: i64, reason: ReasonCode, out: u64, age_secs: i64) -> StageEvidence {
    StageEvidence {
        expected: out + 1,
        current: 1,
        outstanding: BTreeMap::from([(reason, out)]),
        oldest_due_since: Some(at(now - age_secs * 1000)),
        ..idle(now)
    }
}
fn platform(now: i64, redis_up: bool) -> PlatformEvidence {
    let check = |dependency, available, required| DependencyCheck {
        dependency,
        available,
        required,
    };
    PlatformEvidence {
        observed_at: at(now),
        dependencies: vec![
            check(Dependency::Database, Some(true), true),
            check(Dependency::Redis, Some(redis_up), true),
            check(Dependency::Gateway, Some(true), false),
        ],
        oldest_due_since: None,
        last_esi_success: None,
    }
}
fn healthy(now: i64) -> Assessment {
    assess(
        at(now),
        &Evidence {
            collection: Some(current(now, 2)),
            evaluation: Some(current(now, 3)),
            delivery: Some(idle(now)),
            platform: Some(platform(now, true)),
        },
        &th(),
    )
}
fn stalled_evaluation(now: i64, age_secs: i64, out: u64) -> Assessment {
    assess(
        at(now),
        &Evidence {
            collection: Some(current(now, 2)),
            evaluation: Some(lagging(now, ReasonCode::AlertPending, out, age_secs)),
            delivery: Some(idle(now)),
            platform: Some(platform(now, true)),
        },
        &th(),
    )
}

async fn buckets(t: &common::TestDb) -> i64 {
    sqlx::query_scalar("SELECT count(*) FROM monitoring_buckets")
        .fetch_one(t.db.pool())
        .await
        .unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn recording_a_slot_twice_has_one_effect() {
    let t = common::migrated().await;
    let now = DAY + minute(1);
    let a = healthy(now);
    let first = monitoring::record(&t.db, at(now), &a).await.unwrap();
    let again = monitoring::record(&t.db, at(now), &a).await.unwrap();
    assert!(first.applied);
    assert!(!again.applied);
    let h = monitoring::history(&t.db, at(DAY), at(DAY + BUCKET_MS))
        .await
        .unwrap();
    assert_eq!(h[0].coverage.as_ref().unwrap().samples, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_older_slot_after_a_newer_one_is_ignored() {
    let t = common::migrated().await;
    monitoring::record(&t.db, at(DAY + minute(5)), &healthy(DAY + minute(5)))
        .await
        .unwrap();
    let late = monitoring::record(&t.db, at(DAY + minute(2)), &healthy(DAY + minute(2)))
        .await
        .unwrap();
    assert!(!late.applied);
    let current = monitoring::current(&t.db).await.unwrap().unwrap();
    assert_eq!(current.sampled_at, at(DAY + minute(5)));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn current_keeps_the_original_sample_time_so_age_can_grow() {
    let t = common::migrated().await;
    let now = DAY + minute(1);
    monitoring::record(&t.db, at(now), &healthy(now))
        .await
        .unwrap();
    let c = monitoring::current(&t.db).await.unwrap().unwrap();
    assert_eq!(c.sampled_at, at(now));
    assert_eq!(c.assessment.checked_at, at(now));
    assert_eq!(c.assessment, healthy(now));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn no_sample_yet_reads_as_none() {
    let t = common::migrated().await;
    assert!(monitoring::current(&t.db).await.unwrap().is_none());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn samples_in_one_bucket_count_once_each_and_keep_the_last_gauge() {
    let t = common::migrated().await;
    for m in 1..=3 {
        let now = DAY + minute(m);
        let a = if m == 3 {
            stalled_evaluation(now, 10, 4)
        } else {
            healthy(now)
        };
        monitoring::record(&t.db, at(now), &a).await.unwrap();
    }
    let h = monitoring::history(&t.db, at(DAY), at(DAY + BUCKET_MS))
        .await
        .unwrap();
    let cov = h[0].coverage.as_ref().unwrap();
    assert_eq!((cov.samples, cov.unknown_samples), (3, 0));
    assert_eq!(cov.first_sampled_at, at(DAY + minute(1)));
    assert_eq!(cov.last_sampled_at, at(DAY + minute(3)));
    let eval = h[0]
        .series
        .iter()
        .find(|s| s.series == "evaluation")
        .unwrap();
    assert_eq!(eval.last_status, Status::Healthy);
    assert_eq!((eval.expected, eval.outstanding), (Some(5), Some(4)));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn worst_status_never_improves_inside_a_bucket() {
    let t = common::migrated().await;
    let m1 = DAY + minute(1);
    monitoring::record(&t.db, at(m1), &stalled_evaluation(m1, 200, 2))
        .await
        .unwrap();
    let m2 = DAY + minute(2);
    monitoring::record(&t.db, at(m2), &healthy(m2))
        .await
        .unwrap();
    let h = monitoring::history(&t.db, at(DAY), at(DAY + BUCKET_MS))
        .await
        .unwrap();
    let overall = h[0].series.iter().find(|s| s.series == "overall").unwrap();
    assert_eq!(overall.worst_status, Status::Failing);
    assert_eq!(overall.last_status, Status::Healthy);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn downtime_shows_as_missing_buckets_and_a_long_gap_never_as_healthy() {
    let t = common::migrated().await;
    let before = DAY + minute(1);
    monitoring::record(&t.db, at(before), &healthy(before))
        .await
        .unwrap();
    let after = DAY + minute(46);
    monitoring::record(&t.db, at(after), &healthy(after))
        .await
        .unwrap();
    let h = monitoring::history(&t.db, at(DAY), at(DAY + 4 * BUCKET_MS))
        .await
        .unwrap();
    assert_eq!(h.len(), 4);
    assert!(h[0].coverage.is_some());
    assert!(
        h[1].coverage.is_none() && h[1].series.is_empty(),
        "missing bucket is a gap"
    );
    assert!(h[2].coverage.is_none());
    let resumed = h[3].coverage.as_ref().unwrap();
    assert_eq!(resumed.max_gap_ms, minute(45));
    assert!(
        !h[3].complete(),
        "the bucket that ends a long gap is incomplete"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_steady_minute_cadence_is_complete() {
    let t = common::migrated().await;
    for m in 0..15 {
        let now = DAY + minute(m) + 3_000;
        monitoring::record(&t.db, at(now), &healthy(now))
            .await
            .unwrap();
    }
    let h = monitoring::history(&t.db, at(DAY), at(DAY + BUCKET_MS))
        .await
        .unwrap();
    assert!(h[0].complete());
    assert_eq!(h[0].coverage.as_ref().unwrap().samples, 15);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn samples_across_utc_midnight_land_in_their_own_buckets() {
    let t = common::migrated().await;
    let before = DAY - minute(1);
    let after = DAY + 1_000;
    monitoring::record(&t.db, at(before), &healthy(before))
        .await
        .unwrap();
    monitoring::record(&t.db, at(after), &healthy(after))
        .await
        .unwrap();
    let h = monitoring::history(&t.db, at(DAY - BUCKET_MS), at(DAY + BUCKET_MS))
        .await
        .unwrap();
    assert_eq!(h.len(), 2);
    assert_eq!(h[0].bucket_start, at(DAY - BUCKET_MS));
    assert_eq!(h[1].bucket_start, at(DAY));
    assert_eq!(h[0].coverage.as_ref().unwrap().samples, 1);
    assert_eq!(h[1].coverage.as_ref().unwrap().samples, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn history_ranges_are_bounded_and_half_open() {
    let t = common::migrated().await;
    assert!(
        monitoring::history(&t.db, at(DAY), at(DAY + 8 * 86_400_000))
            .await
            .is_err()
    );
    assert!(monitoring::history(&t.db, at(DAY + BUCKET_MS), at(DAY))
        .await
        .is_err());
    // `to` is exclusive: a range ending exactly on a bucket start excludes that bucket.
    let h = monitoring::history(&t.db, at(DAY), at(DAY + BUCKET_MS))
        .await
        .unwrap();
    assert_eq!(h.len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_partial_read_is_stored_as_unknown_and_counted_separately() {
    let t = common::migrated().await;
    let now = DAY + minute(1);
    let mut ev = Evidence {
        collection: Some(current(now, 1)),
        evaluation: None,
        delivery: Some(idle(now)),
        platform: Some(platform(now, true)),
    };
    let a = assess(at(now), &ev, &th());
    monitoring::record(&t.db, at(now), &a).await.unwrap();
    ev.evaluation = Some(current(now + 60_000, 1));
    let h = monitoring::history(&t.db, at(DAY), at(DAY + BUCKET_MS))
        .await
        .unwrap();
    let cov = h[0].coverage.as_ref().unwrap();
    assert_eq!((cov.samples, cov.unknown_samples), (1, 1));
    let eval = h[0]
        .series
        .iter()
        .find(|s| s.series == "evaluation")
        .unwrap();
    assert_eq!(eval.last_status, Status::Unknown);
    assert_eq!(eval.expected, None);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn incident_opens_updates_in_place_and_resolves_on_recovery() {
    let t = common::migrated().await;
    let m1 = DAY + minute(1);
    let r = monitoring::record(&t.db, at(m1), &stalled_evaluation(m1, 200, 2))
        .await
        .unwrap();
    assert_eq!(r.transitions.len(), 1);
    assert_eq!(r.transitions[0].kind, TransitionKind::Opened);
    assert_eq!(r.transitions[0].component, "evaluation");
    assert_eq!(r.transitions[0].reason, ReasonCode::AlertPending);

    // Same condition, more affected units: updated in place, no second incident.
    let m2 = DAY + minute(2);
    let r = monitoring::record(&t.db, at(m2), &stalled_evaluation(m2, 260, 5))
        .await
        .unwrap();
    assert_eq!(r.transitions.len(), 1);
    assert_eq!(r.transitions[0].kind, TransitionKind::Changed);
    let list = monitoring::incidents(&t.db, None, 100).await.unwrap();
    assert_eq!(list.len(), 1);
    assert_eq!(list[0].affected, 5);
    assert_eq!(list[0].opened_at, at(m1));
    assert_eq!(list[0].updated_at, at(m2));
    assert!(list[0].resolved_at.is_none());

    // An identical sample later changes nothing and reports no transition.
    let m3 = DAY + minute(3);
    let r = monitoring::record(&t.db, at(m3), &stalled_evaluation(m3, 320, 5))
        .await
        .unwrap();
    assert!(r.applied && r.transitions.is_empty());

    let m4 = DAY + minute(4);
    let r = monitoring::record(&t.db, at(m4), &healthy(m4))
        .await
        .unwrap();
    assert_eq!(r.transitions[0].kind, TransitionKind::Resolved);
    let list = monitoring::incidents(&t.db, None, 100).await.unwrap();
    assert_eq!(list[0].resolved_at, Some(at(m4)));
    assert_eq!(
        monitoring::open_incident_counts(&t.db).await.unwrap(),
        BTreeMap::new()
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn escalation_changes_severity_of_the_same_incident() {
    let t = common::migrated().await;
    let th = Thresholds::new(Duration::from_secs(300), Duration::from_secs(900));
    let build = |now: i64, age: i64| {
        assess(
            at(now),
            &Evidence {
                collection: Some(lagging(now, ReasonCode::MarketStale, 1, age)),
                evaluation: Some(idle(now)),
                delivery: Some(idle(now)),
                platform: Some(platform(now, true)),
            },
            &th,
        )
    };
    let m1 = DAY + minute(1);
    let r = monitoring::record(&t.db, at(m1), &build(m1, 700))
        .await
        .unwrap();
    assert_eq!(r.transitions[0].severity, Status::Degraded);
    let m2 = DAY + minute(2);
    let r = monitoring::record(&t.db, at(m2), &build(m2, 1000))
        .await
        .unwrap();
    assert_eq!(r.transitions[0].kind, TransitionKind::Changed);
    assert_eq!(r.transitions[0].severity, Status::Failing);
    assert_eq!(
        monitoring::incidents(&t.db, None, 100).await.unwrap().len(),
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn unknown_evidence_never_clears_an_incident() {
    let t = common::migrated().await;
    let m1 = DAY + minute(1);
    monitoring::record(&t.db, at(m1), &stalled_evaluation(m1, 200, 2))
        .await
        .unwrap();
    let m2 = DAY + minute(2);
    let blind = assess(
        at(m2),
        &Evidence {
            collection: Some(current(m2, 2)),
            evaluation: None,
            delivery: Some(idle(m2)),
            platform: Some(platform(m2, true)),
        },
        &th(),
    );
    let r = monitoring::record(&t.db, at(m2), &blind).await.unwrap();
    assert!(r.transitions.is_empty());
    let open = monitoring::open_incident_counts(&t.db).await.unwrap();
    assert_eq!(open.values().sum::<u64>(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_stale_whole_sample_does_not_clear_incidents() {
    let t = common::migrated().await;
    let m1 = DAY + minute(1);
    monitoring::record(&t.db, at(m1), &stalled_evaluation(m1, 200, 2))
        .await
        .unwrap();
    // Evidence observed five minutes before the cutoff: every stage is stale, hence unknown.
    let now = DAY + minute(10);
    let old = DAY + minute(5);
    let stale = assess(
        at(now),
        &Evidence {
            collection: Some(current(old, 1)),
            evaluation: Some(current(old, 1)),
            delivery: Some(idle(old)),
            platform: Some(platform(old, true)),
        },
        &th(),
    );
    assert_eq!(stale.status, Status::Unknown);
    monitoring::record(&t.db, at(now), &stale).await.unwrap();
    assert_eq!(
        monitoring::open_incident_counts(&t.db)
            .await
            .unwrap()
            .values()
            .sum::<u64>(),
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_recurring_condition_opens_a_new_incident_after_resolution() {
    let t = common::migrated().await;
    for (m, a) in [(1, true), (2, false), (3, true)] {
        let now = DAY + minute(m);
        let assessment = if a {
            stalled_evaluation(now, 200, 1)
        } else {
            healthy(now)
        };
        monitoring::record(&t.db, at(now), &assessment)
            .await
            .unwrap();
    }
    let list = monitoring::incidents(&t.db, None, 100).await.unwrap();
    assert_eq!(list.len(), 2);
    assert!(list[0].resolved_at.is_none() && list[1].resolved_at.is_some());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn terminal_delivery_failures_warn_until_they_leave_the_window() {
    let t = common::migrated().await;
    let now = DAY + minute(1);
    let mut d = current(now, 3);
    d.outcomes.insert(Outcome::Failed, 2);
    let a = assess(
        at(now),
        &Evidence {
            collection: Some(current(now, 1)),
            evaluation: Some(current(now, 1)),
            delivery: Some(d),
            platform: Some(platform(now, true)),
        },
        &th(),
    );
    let r = monitoring::record(&t.db, at(now), &a).await.unwrap();
    assert_eq!(r.transitions[0].reason, ReasonCode::DeliveryFailed);
    assert_eq!(r.transitions[0].severity, Status::Degraded);
    let later = DAY + minute(2);
    let r = monitoring::record(&t.db, at(later), &healthy(later))
        .await
        .unwrap();
    assert_eq!(r.transitions[0].kind, TransitionKind::Resolved);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn incident_pages_are_newest_first_with_a_cursor() {
    let t = common::migrated().await;
    // Three open incidents on distinct reasons.
    let now = DAY + minute(1);
    let a = assess(
        at(now),
        &Evidence {
            collection: Some(lagging(now, ReasonCode::MarketStale, 1, 1000)),
            evaluation: Some(lagging(now, ReasonCode::AlertPending, 1, 200)),
            delivery: Some(lagging(now, ReasonCode::DeliveryOverdue, 1, 400)),
            platform: Some(platform(now, true)),
        },
        &th(),
    );
    monitoring::record(&t.db, at(now), &a).await.unwrap();
    let first = monitoring::incidents(&t.db, None, 2).await.unwrap();
    assert_eq!(first.len(), 2);
    let next = monitoring::incidents(&t.db, Some(first[1].id), 2)
        .await
        .unwrap();
    assert_eq!(next.len(), 1);
    assert!(first[0].id > first[1].id && first[1].id > next[0].id);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn prune_removes_week_old_buckets_and_resolved_incidents_but_keeps_open_ones() {
    let t = common::migrated().await;
    let week = 7 * 86_400_000;
    // Old resolved incident, old open incident, old and recent buckets.
    let old = DAY;
    monitoring::record(
        &t.db,
        at(old + minute(1)),
        &stalled_evaluation(old + minute(1), 200, 1),
    )
    .await
    .unwrap();
    // A different reason stays open while the first resolves.
    monitoring::record(&t.db, at(old + minute(2)), &healthy(old + minute(2)))
        .await
        .unwrap();
    let platform_down = |t: i64| {
        assess(
            at(t),
            &Evidence {
                collection: Some(idle(t)),
                evaluation: Some(idle(t)),
                delivery: Some(idle(t)),
                platform: Some(platform(t, false)),
            },
            &th(),
        )
    };
    let down = old + minute(3);
    monitoring::record(&t.db, at(down), &platform_down(down))
        .await
        .unwrap();
    let recent = old + week + minute(30);
    monitoring::record(&t.db, at(recent), &platform_down(recent))
        .await
        .unwrap();

    let now = at(old + week + 2 * BUCKET_MS);
    let removed = monitoring::prune(&t.db, now, 100).await.unwrap();
    assert_eq!(removed.buckets, 1, "only the bucket older than seven days");
    assert_eq!(removed.incidents, 1, "only the resolved incident");
    let list = monitoring::incidents(&t.db, None, 100).await.unwrap();
    assert_eq!(list.len(), 1);
    assert!(list[0].resolved_at.is_none(), "open incident preserved");
    assert_eq!(buckets(&t).await, 1);
    // Series rows of the removed bucket are gone with it.
    let series: i64 = sqlx::query_scalar("SELECT count(*) FROM monitoring_bucket_series")
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    assert_eq!(series, 5);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn prune_respects_the_batch_and_a_cutoff_row_is_kept() {
    let t = common::migrated().await;
    let week = 7 * 86_400_000;
    for i in 0..3 {
        let now = DAY + i * BUCKET_MS + minute(1);
        monitoring::record(&t.db, at(now), &healthy(now))
            .await
            .unwrap();
    }
    // Cutoff is exactly the start of the third bucket: it is kept, the first two go.
    let now = at(DAY + 2 * BUCKET_MS + week);
    let first = monitoring::prune(&t.db, now, 1).await.unwrap();
    assert_eq!(first.buckets, 1);
    let second = monitoring::prune(&t.db, now, 1).await.unwrap();
    assert_eq!(second.buckets, 1);
    let third = monitoring::prune(&t.db, now, 1).await.unwrap();
    assert_eq!(third.buckets, 0);
    assert_eq!(buckets(&t).await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn stored_data_has_no_personal_columns_and_no_identifiers() {
    let t = common::migrated().await;
    let now = DAY + minute(1);
    monitoring::record(&t.db, at(now), &stalled_evaluation(now, 200, 2))
        .await
        .unwrap();
    for table in [
        "monitoring_state",
        "monitoring_buckets",
        "monitoring_bucket_series",
        "monitoring_incidents",
    ] {
        let sql = format!("SELECT column_name::text FROM information_schema.columns WHERE table_schema = 'public' AND table_name = '{table}'");
        let cols: Vec<String> = sqlx::query_scalar(sqlx::AssertSqlSafe(sql))
            .fetch_all(t.db.pool())
            .await
            .unwrap();
        for c in cols {
            for banned in [
                "user",
                "workspace",
                "character",
                "alert_id",
                "discord",
                "message",
                "error",
            ] {
                assert!(!c.contains(banned), "{table}.{c} looks personal");
            }
        }
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_samplers_recording_the_same_slot_count_it_once() {
    let t = common::migrated().await;
    let now = DAY + minute(1);
    let workers = 8;
    let start = std::sync::Arc::new(tokio::sync::Barrier::new(workers));
    let mut tasks = Vec::new();
    for _ in 0..workers {
        let db = t.another().await;
        let start = start.clone();
        let assessment = stalled_evaluation(now, 200, 2);
        tasks.push(tokio::spawn(async move {
            start.wait().await;
            monitoring::record(&db, at(now), &assessment).await.unwrap()
        }));
    }
    let mut applied = 0;
    let mut opened = 0;
    for task in tasks {
        let recorded = task.await.unwrap();
        applied += u32::from(recorded.applied);
        opened += recorded
            .transitions
            .iter()
            .filter(|t| t.kind == TransitionKind::Opened)
            .count();
    }
    assert_eq!(applied, 1, "exactly one recorder wins the slot");
    assert!(opened >= 1);
    let samples: i64 = sqlx::query_scalar("SELECT samples FROM monitoring_buckets")
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    assert_eq!(samples, 1);
    let open_rows: i64 = sqlx::query_scalar("SELECT count(*) FROM monitoring_incidents")
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    assert_eq!(
        open_rows as usize, opened,
        "one incident per opened transition"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_samplers_with_different_slots_all_apply_in_order() {
    let t = common::migrated().await;
    let base = DAY + minute(1);
    let mut tasks = Vec::new();
    for n in 0..6 {
        let db = t.another().await;
        let now = base + minute(n);
        let assessment = healthy(now);
        tasks.push(tokio::spawn(async move {
            monitoring::record(&db, at(now), &assessment)
                .await
                .unwrap()
                .applied
        }));
    }
    let mut applied = 0;
    for task in tasks {
        applied += u32::from(task.await.unwrap());
    }
    // A slot older than one already recorded is ignored, so between one and six apply, and the
    // newest one is always the stored state.
    assert!((1..=6).contains(&applied));
    let current = monitoring::current(&t.db).await.unwrap().unwrap();
    assert_eq!(current.sampled_at, at(base + minute(5)));
    let samples: i64 = sqlx::query_scalar("SELECT sum(samples)::bigint FROM monitoring_buckets")
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    assert_eq!(samples, i64::from(applied));
}
