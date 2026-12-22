//! Service behaviour against a disposable PostgreSQL database and a fake inventory port. Needs
//! `TEST_POSTGRES_URL`; run with `--include-ignored` (scripts/test-integration.sh does).

use std::time::Duration;

use kernel::{
    IndustryConsole, IndustryError, Isk, JobStatus, PreviewDiff, PreviewLine, ReservationState,
    TypeId, UnixMillis,
};

use crate::testkit::*;

const NEEDS_DB: &str = "needs TEST_POSTGRES_URL";

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_plan_reserves_exact_inputs_and_an_unknown_fee_stays_unknown() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    let mut plan = plan_for(&bp.id, 3);
    plan.facility_modifiers_bp = vec![100]; // 1% structure reduction
    let view = r.service.create_plan(&w, plan).await.unwrap();
    // 100 × 3 × 0.99 = 297; 10 × 3 × 0.99 = 29.7 -> 30
    let need: Vec<_> = view
        .inputs
        .iter()
        .map(|i| (i.type_id.get(), i.quantity, i.reservation_held))
        .collect();
    assert_eq!(need, vec![(TRITANIUM, 297, true), (PYERITE, 30, true)]);
    assert_eq!(view.install_fee, None, "an unknown fee is not zero");
    assert_eq!(view.status, JobStatus::Reserved);
    assert_eq!(view.expected_output, 3);
    assert_eq!(view.facility_modifiers_bp, vec![100]);
    assert_eq!(r.inventory.active(TRITANIUM), 297);
    assert_eq!(r.inventory.active(PYERITE), 30);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_known_fee_is_kept_in_hundredths() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    let mut plan = plan_for(&bp.id, 1);
    plan.install_fee = Some(Isk::parse("12345.67").unwrap());
    let view = r.service.create_plan(&w, plan).await.unwrap();
    assert_eq!(view.install_fee.map(Isk::hundredths), Some(1_234_567));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_shortfall_lists_every_missing_input_and_reserves_nothing() {
    let r = rig(&[(TRITANIUM, 50), (PYERITE, 5)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    let error = r
        .service
        .create_plan(&w, plan_for(&bp.id, 1))
        .await
        .unwrap_err();
    let IndustryError::Shortfall(lines) = error else {
        panic!("expected a shortfall, got {error:?}");
    };
    let got: Vec<_> = lines
        .iter()
        .map(|l| (l.type_id.get(), l.needed, l.available))
        .collect();
    assert_eq!(got, vec![(TRITANIUM, 100, 50), (PYERITE, 10, 5)]);
    assert!(r.inventory.states().is_empty());
    // Nothing is left behind: the blueprint is free again.
    let overview = r.service.overview(&w).await.unwrap();
    assert!(overview.plans.is_empty());
    assert_eq!(overview.blueprints[0].committed_runs, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_blueprint_is_in_one_live_plan_at_a_time() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    r.service
        .create_plan(&w, plan_for(&bp.id, 1))
        .await
        .unwrap();
    let second = r
        .service
        .create_plan(&w, plan_for(&bp.id, 1))
        .await
        .unwrap_err();
    assert_eq!(second, IndustryError::Conflict);
    assert_eq!(
        r.inventory.active(TRITANIUM),
        100,
        "the loser reserved nothing"
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn simultaneous_builds_cannot_promise_the_last_stack_twice() {
    // Stock for one build only; two different blueprints race for it.
    let r = rig(&[(TRITANIUM, 150), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let a = r.service.add_blueprint(&w, original()).await.unwrap();
    let b = r.service.add_blueprint(&w, original()).await.unwrap();
    let (x, y) = tokio::join!(
        r.service.create_plan(&w, plan_for(&a.id, 1)),
        r.service.create_plan(&w, plan_for(&b.id, 1)),
    );
    let outcomes = [x, y];
    let won = outcomes.iter().filter(|o| o.is_ok()).count();
    let short = outcomes
        .iter()
        .filter(|o| matches!(o, Err(IndustryError::Shortfall(_))))
        .count();
    assert_eq!((won, short), (1, 1), "{outcomes:?}");
    assert_eq!(r.inventory.active(TRITANIUM), 100);
    assert_eq!(
        r.inventory.active(PYERITE),
        10,
        "the loser gave back what it took"
    );
    let overview = r.service.overview(&w).await.unwrap();
    assert_eq!(overview.plans.len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_race_lost_after_the_check_gives_back_what_was_taken_and_leaves_no_plan() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    *r.inventory.lose_race_for.lock().unwrap() = Some(PYERITE);
    let error = r
        .service
        .create_plan(&w, plan_for(&bp.id, 1))
        .await
        .unwrap_err();
    assert!(
        matches!(&error, IndustryError::Shortfall(l) if l[0].type_id.get() == PYERITE),
        "{error:?}"
    );
    assert_eq!(
        r.inventory.active(TRITANIUM),
        0,
        "the first reservation was released"
    );
    let overview = r.service.overview(&w).await.unwrap();
    assert!(
        overview.plans.is_empty(),
        "a failed creation leaves no history"
    );
    *r.inventory.lose_race_for.lock().unwrap() = None;
    assert!(r.service.create_plan(&w, plan_for(&bp.id, 1)).await.is_ok());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_copy_cannot_exceed_its_runs_and_install_spends_them() {
    let r = rig(&[(TRITANIUM, 10_000), (PYERITE, 1_000)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, copy_with(5)).await.unwrap();
    assert_eq!(
        r.service
            .create_plan(&w, plan_for(&bp.id, 6))
            .await
            .unwrap_err(),
        IndustryError::Invalid("This copy does not have that many runs left.")
    );
    let plan = r
        .service
        .create_plan(&w, plan_for(&bp.id, 3))
        .await
        .unwrap();
    // Reserved runs are held against the copy.
    let held = r.service.overview(&w).await.unwrap().blueprints[0].clone();
    assert_eq!((held.runs_remaining, held.committed_runs), (Some(5), 3));
    let end = r.clock_plus(3_600);
    r.service
        .install(&w, &plan.id, plan.version, end)
        .await
        .unwrap();
    let after = r.service.overview(&w).await.unwrap().blueprints[0].clone();
    assert_eq!((after.runs_remaining, after.committed_runs), (Some(2), 3));
    r.clock.advance(Duration::from_secs(3_601));
    r.service.deliver(&w, &plan.id, 3).await.unwrap();
    let done = r.service.overview(&w).await.unwrap().blueprints[0].clone();
    assert_eq!((done.runs_remaining, done.committed_runs), (Some(2), 0));
    // Only two runs left: three is refused, two is accepted.
    assert!(r
        .service
        .create_plan(&w, plan_for(&bp.id, 3))
        .await
        .is_err());
    assert!(r.service.create_plan(&w, plan_for(&bp.id, 2)).await.is_ok());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn installing_consumes_each_input_once_and_a_repeat_is_a_conflict() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, copy_with(5)).await.unwrap();
    let plan = r
        .service
        .create_plan(&w, plan_for(&bp.id, 2))
        .await
        .unwrap();
    let end = r.clock_plus(60);
    let view = r
        .service
        .install(&w, &plan.id, plan.version, end)
        .await
        .unwrap();
    assert_eq!(view.status, JobStatus::Running);
    assert!(view.inputs.iter().all(|i| !i.reservation_held));
    assert!(r
        .inventory
        .states()
        .iter()
        .all(|(_, _, s)| *s == ReservationState::Consumed));
    let again = r.service.install(&w, &plan.id, plan.version, end).await;
    assert_eq!(again.unwrap_err(), IndustryError::Conflict);
    // The copy lost its runs once.
    let bp_now = r.service.overview(&w).await.unwrap().blueprints[0].clone();
    assert_eq!(bp_now.runs_remaining, Some(3));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_finished_job_is_not_delivered_output() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    let plan = r
        .service
        .create_plan(&w, plan_for(&bp.id, 4))
        .await
        .unwrap();
    let end = r.clock_plus(3_600);
    r.service
        .install(&w, &plan.id, plan.version, end)
        .await
        .unwrap();
    // Before the end time: running, and delivery is refused.
    assert!(matches!(
        r.service.deliver(&w, &plan.id, 4).await,
        Err(IndustryError::Invalid(_))
    ));
    r.clock.advance(Duration::from_secs(7_200));
    let listed = r.service.overview(&w).await.unwrap().plans[0].clone();
    assert_eq!(listed.status, JobStatus::Finished);
    assert_eq!(listed.delivered_output, None, "ready is not delivered");
    // The blueprint stays tied to the job until the output is delivered.
    assert_eq!(
        r.service.overview(&w).await.unwrap().blueprints[0].committed_runs,
        4
    );
    assert!(r.service.deliver(&w, &plan.id, 0).await.is_err());
    assert!(r.service.deliver(&w, &plan.id, 5).await.is_err());
    let done = r.service.deliver(&w, &plan.id, 4).await.unwrap();
    assert_eq!(
        (done.status, done.delivered_output),
        (JobStatus::Delivered, Some(4))
    );
    assert_eq!(
        r.service.deliver(&w, &plan.id, 4).await.unwrap_err(),
        IndustryError::Conflict
    );
    assert_eq!(
        r.service.overview(&w).await.unwrap().blueprints[0].committed_runs,
        0
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn freezing_refuses_new_plans_and_frees_nothing_installed() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let a = r.service.add_blueprint(&w, original()).await.unwrap();
    let b = r.service.add_blueprint(&w, original()).await.unwrap();
    let installed = r.service.create_plan(&w, plan_for(&a.id, 1)).await.unwrap();
    let end = r.clock_plus(3_600);
    r.service
        .install(&w, &installed.id, installed.version, end)
        .await
        .unwrap();
    let held = r.service.create_plan(&w, plan_for(&b.id, 1)).await.unwrap();
    let before = r.inventory.states();

    let frozen = r.with_settings(false);
    assert_eq!(
        frozen
            .create_plan(&w, plan_for(&b.id, 2))
            .await
            .unwrap_err(),
        IndustryError::Frozen
    );
    assert_eq!(frozen.recover().await.unwrap(), 0);
    assert_eq!(r.inventory.states(), before, "freezing released nothing");
    assert_eq!(
        before
            .iter()
            .filter(|(_, _, s)| *s == ReservationState::Consumed)
            .count(),
        2,
        "installed inputs stay consumed"
    );
    // Existing plans keep working while frozen.
    let end2 = r.clock_plus(7_200);
    let view = frozen
        .install(&w, &held.id, held.version, end2)
        .await
        .unwrap();
    assert_eq!(view.status, JobStatus::Running);
    assert!(!frozen.overview(&w).await.unwrap().plans_enabled);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn cancel_releases_a_reserved_plan_and_never_an_installed_one() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let a = r.service.add_blueprint(&w, original()).await.unwrap();
    let b = r.service.add_blueprint(&w, original()).await.unwrap();
    let reserved = r.service.create_plan(&w, plan_for(&a.id, 1)).await.unwrap();
    let installed = r.service.create_plan(&w, plan_for(&b.id, 1)).await.unwrap();
    let end = r.clock_plus(60);
    r.service
        .install(&w, &installed.id, installed.version, end)
        .await
        .unwrap();

    let cancelled = r.service.cancel(&w, &reserved.id).await.unwrap();
    assert_eq!(cancelled.status, JobStatus::Cancelled);
    assert_eq!(r.inventory.active(TRITANIUM), 0);
    assert_eq!(
        r.service.cancel(&w, &installed.id).await.unwrap_err(),
        IndustryError::Conflict
    );
    // Cancelling again is harmless, and the blueprint is free to plan again.
    assert_eq!(
        r.service.cancel(&w, &reserved.id).await.unwrap().status,
        JobStatus::Cancelled
    );
    assert!(r.service.create_plan(&w, plan_for(&a.id, 1)).await.is_ok());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_inventory_outage_during_install_is_finished_by_recover() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    let plan = r
        .service
        .create_plan(&w, plan_for(&bp.id, 1))
        .await
        .unwrap();
    *r.inventory.fail_settle.lock().unwrap() = true;
    let end = r.clock_plus(60);
    let view = r
        .service
        .install(&w, &plan.id, plan.version, end)
        .await
        .unwrap();
    assert_eq!(view.status, JobStatus::Running, "the decision is recorded");
    assert_eq!(
        r.inventory.active(TRITANIUM),
        100,
        "inventory was not told yet"
    );
    *r.inventory.fail_settle.lock().unwrap() = false;
    assert_eq!(r.service.recover().await.unwrap(), 1);
    assert_eq!(r.inventory.active(TRITANIUM), 0);
    assert_eq!(r.service.recover().await.unwrap(), 0, "nothing left to do");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_abandoned_creation_is_cancelled_and_its_stock_returned() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    // Simulate a crash after the plan row and one reservation, before `mark_reserved`.
    let store = crate::IndustryStore::new(r.t.db.clone());
    let plan = plan_for(&bp.id, 1);
    let inputs = [(TypeId::new(TRITANIUM), 100), (TypeId::new(PYERITE), 10)];
    store
        .insert_pending(
            &w,
            "c".repeat(32).as_str(),
            &plan,
            &inputs,
            super::testkit::START,
        )
        .await
        .unwrap();
    let key = format!("industry:{}:{}", "c".repeat(32), TRITANIUM);
    kernel::InventoryReservations::reserve(
        r.inventory.as_ref(),
        &w,
        kernel::ReserveRequest {
            idempotency_key: key,
            owner_ref: "x".into(),
            group: group(TRITANIUM),
            quantity: 100,
        },
    )
    .await
    .unwrap();
    // Too fresh: left alone.
    assert_eq!(r.service.recover().await.unwrap(), 0);
    r.clock.advance(Duration::from_secs(601));
    assert_eq!(r.service.recover().await.unwrap(), 1);
    assert_eq!(r.inventory.active(TRITANIUM), 0);
    assert!(r.service.create_plan(&w, plan_for(&bp.id, 1)).await.is_ok());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_delivered_plan_whose_inputs_were_never_consumed_is_finished_by_recover() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    let plan = r
        .service
        .create_plan(&w, plan_for(&bp.id, 1))
        .await
        .unwrap();
    *r.inventory.fail_settle.lock().unwrap() = true;
    r.service
        .install(&w, &plan.id, plan.version, r.clock_plus(60))
        .await
        .unwrap();
    r.clock.advance(Duration::from_secs(61));
    let view = r.service.deliver(&w, &plan.id, 1).await.unwrap();
    assert_eq!(view.status, JobStatus::Delivered);
    assert_eq!(r.inventory.active(TRITANIUM), 100, "still held");
    *r.inventory.fail_settle.lock().unwrap() = false;
    assert_eq!(r.service.recover().await.unwrap(), 1);
    assert_eq!(r.inventory.active(TRITANIUM), 0);
    assert_eq!(r.inventory.active(PYERITE), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_reservation_that_may_have_committed_keeps_the_plan_for_recovery() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    *r.inventory.commit_then_fail_for.lock().unwrap() = Some(PYERITE);
    assert_eq!(
        r.service
            .create_plan(&w, plan_for(&bp.id, 1))
            .await
            .unwrap_err(),
        IndustryError::Unavailable
    );
    assert_eq!(
        r.inventory.active(TRITANIUM),
        0,
        "the known one is released"
    );
    assert_eq!(
        r.inventory.active(PYERITE),
        10,
        "the unseen one still holds stock"
    );
    *r.inventory.commit_then_fail_for.lock().unwrap() = None;
    r.clock.advance(Duration::from_secs(601));
    assert_eq!(r.service.recover().await.unwrap(), 1);
    assert_eq!(r.inventory.active(PYERITE), 0);
    assert!(r.service.create_plan(&w, plan_for(&bp.id, 1)).await.is_ok());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn recover_drains_more_plans_than_one_batch() {
    let r = rig(&[(TRITANIUM, 100_000), (PYERITE, 100_000)], true).await;
    let w = ws(WS);
    *r.inventory.fail_settle.lock().unwrap() = true;
    for _ in 0..105 {
        let bp = r.service.add_blueprint(&w, original()).await.unwrap();
        let plan = r
            .service
            .create_plan(&w, plan_for(&bp.id, 1))
            .await
            .unwrap();
        r.service.cancel(&w, &plan.id).await.unwrap();
    }
    assert_eq!(r.inventory.active(TRITANIUM), 10_500);
    *r.inventory.fail_settle.lock().unwrap() = false;
    assert_eq!(r.service.recover().await.unwrap(), 105);
    assert_eq!(r.inventory.active(TRITANIUM), 0);
    assert_eq!(r.service.recover().await.unwrap(), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_quantity_inventory_cannot_hold_is_refused_before_anything_is_saved() {
    let r = rig(&[(TRITANIUM, 5_000_000_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let mut big = original();
    big.materials = vec![(TypeId::new(TRITANIUM), 1_000_000)];
    let bp = r.service.add_blueprint(&w, big).await.unwrap();
    assert!(matches!(
        r.service
            .create_plan(&w, plan_for(&bp.id, 3_000))
            .await
            .unwrap_err(),
        IndustryError::Invalid(_)
    ));
    r.clock.advance(Duration::from_secs(601));
    assert_eq!(
        r.service.recover().await.unwrap(),
        0,
        "no pending plan was saved"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_abandoned_plan_with_an_impossible_quantity_does_not_stop_recovery() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let store = crate::IndustryStore::new(r.t.db.clone());
    for (id, quantity) in [("a", 3_000_000_000), ("b", 100)] {
        let bp = r.service.add_blueprint(&w, original()).await.unwrap();
        store
            .insert_pending(
                &w,
                id.repeat(32).as_str(),
                &plan_for(&bp.id, 1),
                &[(TypeId::new(TRITANIUM), quantity)],
                super::testkit::START,
            )
            .await
            .unwrap();
    }
    r.clock.advance(Duration::from_secs(601));
    assert_eq!(r.service.recover().await.unwrap(), 2);
    assert_eq!(r.service.recover().await.unwrap(), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_sees_nothing_and_cannot_touch_a_plan() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let (w, other) = (ws(WS), ws(OTHER_WS));
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    let plan = r
        .service
        .create_plan(&w, plan_for(&bp.id, 1))
        .await
        .unwrap();
    let theirs = r.service.overview(&other).await.unwrap();
    assert!(theirs.blueprints.is_empty() && theirs.plans.is_empty());
    assert_eq!(
        r.service.cancel(&other, &plan.id).await.unwrap_err(),
        IndustryError::NotFound
    );
    assert_eq!(
        r.service
            .install(&other, &plan.id, plan.version, r.clock_plus(60))
            .await
            .unwrap_err(),
        IndustryError::NotFound
    );
    assert_eq!(
        r.service
            .create_plan(&other, plan_for(&bp.id, 1))
            .await
            .unwrap_err(),
        IndustryError::NotFound
    );
    assert_eq!(
        r.service
            .check_preview(&other, &plan.id, vec![])
            .await
            .unwrap_err(),
        IndustryError::NotFound
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_preview_comparison_reports_each_difference() {
    let r = rig(&[(TRITANIUM, 1_000), (PYERITE, 100)], true).await;
    let w = ws(WS);
    let bp = r.service.add_blueprint(&w, original()).await.unwrap();
    let plan = r
        .service
        .create_plan(&w, plan_for(&bp.id, 2))
        .await
        .unwrap();
    let diff = r
        .service
        .check_preview(
            &w,
            &plan.id,
            vec![
                PreviewLine {
                    type_id: TypeId::new(TRITANIUM),
                    in_game: 200,
                },
                PreviewLine {
                    type_id: TypeId::new(PYERITE),
                    in_game: 21,
                },
            ],
        )
        .await
        .unwrap();
    assert!(diff.contains(&PreviewDiff::Match {
        type_id: TypeId::new(TRITANIUM),
        quantity: 200
    }));
    assert!(diff.contains(&PreviewDiff::Differs {
        type_id: TypeId::new(PYERITE),
        ours: 20,
        in_game: 21
    }));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn bad_blueprints_are_refused() {
    let r = rig(&[], true).await;
    let w = ws(WS);
    let mut no_runs = copy_with(1);
    no_runs.runs_remaining = None;
    let mut original_with_runs = original();
    original_with_runs.runs_remaining = Some(3);
    let mut no_materials = original();
    no_materials.materials.clear();
    let mut duplicate = original();
    duplicate.materials.push((TypeId::new(TRITANIUM), 5));
    let mut high_me = original();
    high_me.me_level = 11;
    for bad in [
        no_runs,
        original_with_runs,
        no_materials,
        duplicate,
        high_me,
    ] {
        assert!(matches!(
            r.service.add_blueprint(&w, bad).await,
            Err(IndustryError::Invalid(_))
        ),);
    }
    let _ = NEEDS_DB;
}

impl Rig {
    fn clock_plus(&self, secs: u64) -> UnixMillis {
        kernel::Clock::now(self.clock.as_ref()).plus(Duration::from_secs(secs))
    }
}
