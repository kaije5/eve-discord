//! Service tests over a real PostgreSQL database and fakes of the ports planning reads.

use std::time::Duration;

use kernel::{
    ExceptionKind, GoalState, GoalView, JobStatus, LinePolicy, LineSpec, PlanningConsole,
    PlanningError, SuggestionKind, SuggestionStatus, SuggestionView, TypeId,
};

use crate::testkit::*;

fn of_kind(g: &GoalView, kind: SuggestionKind, status: SuggestionStatus) -> Vec<&SuggestionView> {
    g.suggestions
        .iter()
        .filter(|s| s.kind == kind && s.status == status)
        .collect()
}

fn open(g: &GoalView, kind: SuggestionKind) -> &SuggestionView {
    let found = of_kind(g, kind, SuggestionStatus::Open);
    assert_eq!(found.len(), 1, "{:?}", g.suggestions);
    found[0]
}

fn line(g: &GoalView, type_id: u32) -> &kernel::LinePosition {
    g.lines
        .iter()
        .find(|l| l.type_id == TypeId::new(type_id))
        .unwrap()
}

async fn started() -> (Rig, GoalView) {
    let rig = rig().await;
    rig.colonies.forecast(PI, 100, Some(START + 2 * DAY));
    let g = rig.service.create_goal(&ws(WS), goal()).await.unwrap();
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    (rig, g)
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_pickup_and_one_shopping_requirement_and_replays_add_nothing() {
    let (rig, g) = started().await;
    let pi = line(&g, PI);
    let bought = line(&g, BOUGHT);
    assert_eq!(
        (pi.needed_now, pi.expected_locally, pi.still_to_buy),
        (0, 100, 0)
    );
    assert_eq!(
        (
            bought.needed_now,
            bought.expected_locally,
            bought.still_to_buy
        ),
        (0, 0, 50)
    );
    assert_eq!(g.suggestions.len(), 2, "{:?}", g.suggestions);
    let pickup = open(&g, SuggestionKind::Pickup);
    let shop = open(&g, SuggestionKind::Shopping);
    assert_eq!((pickup.type_id, pickup.quantity), (TypeId::new(PI), 100));
    assert_eq!((shop.type_id, shop.quantity), (TypeId::new(BOUGHT), 50));
    assert_eq!(pickup.due_at.unwrap().as_i64(), START + 2 * DAY);
    assert!(shop
        .requirement_ref
        .starts_with(&format!("planning:{}:", g.id)));

    for _ in 0..5 {
        let again = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
        assert_eq!(again.suggestions, g.suggestions);
    }
    let overview = rig.service.overview(&ws(WS)).await.unwrap();
    assert_eq!(overview.goals[0].suggestions.len(), 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_forecast_is_never_counted_as_owned() {
    let (_rig, g) = started().await;
    let pi = line(&g, PI);
    assert_eq!(pi.needed_now, 0);
    assert_eq!(pi.received, 0);
    assert_eq!(pi.expected_locally, 100);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_missed_pickup_is_flagged_and_only_an_explicit_replan_moves_on() {
    let (rig, g) = started().await;
    let pickup_id = open(&g, SuggestionKind::Pickup).id.clone();
    let shop_id = open(&g, SuggestionKind::Shopping).id.clone();
    rig.service.commit(&ws(WS), &pickup_id).await.unwrap();
    rig.service.commit(&ws(WS), &shop_id).await.unwrap();

    // The forecast ends, nothing was collected, and the colony no longer forecasts anything.
    rig.clock
        .advance(Duration::from_millis(u64::try_from(3 * DAY).unwrap()));
    rig.colonies.clear_forecast();
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(
        of_kind(&g, SuggestionKind::Pickup, SuggestionStatus::Missed).len(),
        1
    );
    assert!(g
        .exceptions
        .iter()
        .any(|e| e.kind == ExceptionKind::MissedPickup));
    assert!(line(&g, PI).blocked);
    assert_eq!(line(&g, PI).still_to_buy, 100);
    // The planner does not repair it by itself: no new suggestion, nothing committed changed.
    assert!(of_kind(&g, SuggestionKind::Shopping, SuggestionStatus::Open).is_empty());
    assert_eq!(
        of_kind(&g, SuggestionKind::Shopping, SuggestionStatus::Committed).len(),
        1
    );
    for _ in 0..3 {
        assert_eq!(
            rig.service
                .refresh(&ws(WS), &g.id)
                .await
                .unwrap()
                .suggestions,
            g.suggestions
        );
    }

    let g = rig
        .service
        .replan(
            &ws(WS),
            &g.id,
            g.version,
            line(&g, PI).line_no,
            LinePolicy::Buy,
        )
        .await
        .unwrap();
    assert_eq!(
        of_kind(&g, SuggestionKind::Pickup, SuggestionStatus::Replanned).len(),
        1
    );
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert!(!line(&g, PI).blocked);
    let new_shop = g
        .suggestions
        .iter()
        .find(|s| s.type_id == TypeId::new(PI) && s.kind == SuggestionKind::Shopping)
        .unwrap();
    assert_eq!(
        (new_shop.status, new_shop.quantity, new_shop.line_revision),
        (SuggestionStatus::Open, 100, 2)
    );
    // The earlier committed shopping suggestion (another line) is untouched.
    assert_eq!(
        of_kind(&g, SuggestionKind::Shopping, SuggestionStatus::Committed).len(),
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn replan_needs_the_current_version() {
    let (rig, g) = started().await;
    let err = rig
        .service
        .replan(&ws(WS), &g.id, g.version + 5, 1, LinePolicy::Buy)
        .await
        .unwrap_err();
    assert_eq!(err, PlanningError::Conflict);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_return_trip_is_reconciled_once_however_often_it_is_replayed() {
    let (rig, g) = started().await;
    let shop = open(&g, SuggestionKind::Shopping).clone();
    rig.service.commit(&ws(WS), &shop.id).await.unwrap();
    rig.trips
        .set("trip-line-1", &shop.requirement_ref, BOUGHT, 50, 30);
    for _ in 0..3 {
        let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
        let bought = line(&g, BOUGHT);
        assert_eq!(
            (bought.received, bought.needed_now, bought.still_to_buy),
            (30, 30, 20)
        );
        // Part delivered is not a reason to call the committed trip outdated.
        assert!(g.exceptions.is_empty(), "{:?}", g.exceptions);
    }
    rig.trips
        .set("trip-line-1", &shop.requirement_ref, BOUGHT, 50, 50);
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(line(&g, BOUGHT).received, 50);
    assert_eq!(line(&g, BOUGHT).still_to_buy, 0);
    let done = g.suggestions.iter().find(|s| s.id == shop.id).unwrap();
    assert_eq!(done.status, SuggestionStatus::Fulfilled);
    // A smaller total replayed later never lowers what was received.
    rig.trips
        .set("trip-line-1", &shop.requirement_ref, BOUGHT, 50, 10);
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(line(&g, BOUGHT).received, 50);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_trip_line_for_another_type_is_not_counted() {
    let (rig, g) = started().await;
    let shop = open(&g, SuggestionKind::Shopping).clone();
    rig.trips
        .set("trip-line-9", &shop.requirement_ref, PI, 50, 50);
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(line(&g, BOUGHT).received, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_confirmed_pickup_after_commit_is_received_once_and_never_by_two_goals() {
    let (rig, g) = started().await;
    let pickup = open(&g, SuggestionKind::Pickup).clone();
    rig.service.commit(&ws(WS), &pickup.id).await.unwrap();
    // Before the commit: not ours.
    rig.colonies.pickup("early", PI, 40, START - 1);
    rig.colonies.pickup("p1", PI, 100, START + DAY);
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(line(&g, PI).received, 100);
    let p = g.suggestions.iter().find(|s| s.id == pickup.id).unwrap();
    assert_eq!((p.status, p.received), (SuggestionStatus::Fulfilled, 100));
    // A second goal wanting the same type cannot claim pickup p1 again.
    rig.colonies.forecast(PI, 100, None);
    let mut second = goal();
    second.name = "Second".into();
    second.product_type_id = TypeId::new(PRODUCT + 1);
    let second = rig.service.create_goal(&ws(WS), second).await.unwrap();
    let second = rig.service.refresh(&ws(WS), &second.id).await.unwrap();
    let pickup2 = of_kind(&second, SuggestionKind::Pickup, SuggestionStatus::Open)[0]
        .id
        .clone();
    rig.service.commit(&ws(WS), &pickup2).await.unwrap();
    let second = rig.service.refresh(&ws(WS), &second.id).await.unwrap();
    assert_eq!(line(&second, PI).received, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_install_consumes_the_inputs_once_and_only_delivered_surplus_is_exported() {
    let (rig, g) = started().await;
    // Reserved by industry: the held inputs count as in hand.
    rig.industry.set(
        "plan-1",
        JobStatus::Reserved,
        &[(PI, 100), (BOUGHT, 50)],
        None,
    );
    let g = rig
        .service
        .link_plan(&ws(WS), &g.id, g.version, "plan-1")
        .await
        .unwrap();
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert!(!g.inputs_consumed);
    assert_eq!(
        (line(&g, BOUGHT).needed_now, line(&g, BOUGHT).still_to_buy),
        (50, 0)
    );

    rig.industry.set(
        "plan-1",
        JobStatus::Running,
        &[(PI, 100), (BOUGHT, 50)],
        None,
    );
    for _ in 0..3 {
        let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
        assert!(g.inputs_consumed);
        assert!(g
            .lines
            .iter()
            .all(|l| l.needed_now + l.expected_locally + l.still_to_buy == 0));
        assert!(g
            .suggestions
            .iter()
            .all(|s| s.status != SuggestionStatus::Open));
    }

    // Finished but undelivered: no surplus to export.
    rig.industry.set(
        "plan-1",
        JobStatus::Finished,
        &[(PI, 100), (BOUGHT, 50)],
        None,
    );
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(g.surplus_exportable, 0);
    let err = rig
        .service
        .export_surplus(&ws(WS), &g.id, 1, "k1")
        .await
        .unwrap_err();
    assert_eq!(err, PlanningError::Exceeds { available: 0 });

    // Delivered 3 for a goal of 2: one unit of surplus.
    rig.industry
        .set("plan-1", JobStatus::Delivered, &[], Some(3));
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(g.state, GoalState::Completed);
    assert_eq!((g.delivered_output, g.surplus_exportable), (Some(3), 1));
    let g = rig
        .service
        .export_surplus(&ws(WS), &g.id, 1, "k1")
        .await
        .unwrap();
    assert_eq!((g.exported, g.surplus_exportable), (1, 0));
    // The same key again is a replay; a new key finds nothing left.
    let g = rig
        .service
        .export_surplus(&ws(WS), &g.id, 1, "k1")
        .await
        .unwrap();
    assert_eq!(g.exported, 1);
    let err = rig
        .service
        .export_surplus(&ws(WS), &g.id, 1, "k2")
        .await
        .unwrap_err();
    assert_eq!(err, PlanningError::Exceeds { available: 0 });
    let err = rig
        .service
        .export_surplus(&ws(WS), &g.id, 2, "k1")
        .await
        .unwrap_err();
    assert_eq!(err, PlanningError::Conflict);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn editing_the_goal_never_cancels_a_committed_suggestion() {
    let (rig, g) = started().await;
    let shop = open(&g, SuggestionKind::Shopping).clone();
    let pickup = open(&g, SuggestionKind::Pickup).clone();
    rig.service.commit(&ws(WS), &shop.id).await.unwrap();
    // Replay everything, then edit: the bought input goes from 50 to 80, the PI line is dropped.
    for _ in 0..2 {
        rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    }
    let g = rig.service.overview(&ws(WS)).await.unwrap().goals.remove(0);
    let edited = rig
        .service
        .edit_goal(
            &ws(WS),
            &g.id,
            g.version,
            kernel::GoalEdit {
                name: "Renamed".into(),
                units: 2,
                lines: vec![LineSpec {
                    type_id: TypeId::new(BOUGHT),
                    quantity: 80,
                    policy: LinePolicy::Buy,
                }],
            },
        )
        .await
        .unwrap();
    let committed = edited.suggestions.iter().find(|s| s.id == shop.id).unwrap();
    assert_eq!(
        (committed.status, committed.quantity),
        (SuggestionStatus::Committed, 50)
    );
    let old_pickup = edited
        .suggestions
        .iter()
        .find(|s| s.id == pickup.id)
        .unwrap();
    assert_eq!(
        old_pickup.status,
        SuggestionStatus::Superseded,
        "open ones are superseded"
    );
    assert!(edited
        .exceptions
        .iter()
        .any(|e| e.kind == ExceptionKind::CommittedOutdated));
    for _ in 0..3 {
        let again = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
        let committed = again.suggestions.iter().find(|s| s.id == shop.id).unwrap();
        assert_eq!(committed.status, SuggestionStatus::Committed);
        // The new revision gets its own open suggestion, once.
        assert_eq!(
            again
                .suggestions
                .iter()
                .filter(|s| s.kind == SuggestionKind::Shopping && s.status == SuggestionStatus::Open)
                .count(),
            1
        );
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_edit_with_a_stale_version_is_a_conflict() {
    let (rig, g) = started().await;
    let edit = kernel::GoalEdit {
        name: "x".into(),
        units: 1,
        lines: goal().lines,
    };
    rig.service
        .edit_goal(&ws(WS), &g.id, g.version, edit.clone())
        .await
        .unwrap();
    let err = rig
        .service
        .edit_goal(&ws(WS), &g.id, g.version, edit)
        .await
        .unwrap_err();
    assert_eq!(err, PlanningError::Conflict);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn suggestions_switch_off_on_their_own_and_goals_keep_working() {
    let (rig, g) = started().await;
    let pickup = open(&g, SuggestionKind::Pickup).clone();
    rig.service.commit(&ws(WS), &pickup.id).await.unwrap();
    let off = rig.service_with(false);
    let g = off.refresh(&ws(WS), &g.id).await.unwrap();
    // Positions are still computed; open suggestions are closed; the committed one stays.
    assert_eq!(line(&g, BOUGHT).still_to_buy, 50);
    assert!(g
        .suggestions
        .iter()
        .all(|s| s.status != SuggestionStatus::Open));
    assert_eq!(
        of_kind(&g, SuggestionKind::Pickup, SuggestionStatus::Committed).len(),
        1
    );
    assert!(!off.overview(&ws(WS)).await.unwrap().suggestions_enabled);
    // New goals work, and still make no suggestions; commit is refused.
    let mut other = goal();
    other.product_type_id = TypeId::new(PRODUCT + 1);
    rig.clock.advance(Duration::from_millis(5));
    let created = off.create_goal(&ws(WS), other).await.unwrap();
    let created = off.refresh(&ws(WS), &created.id).await.unwrap();
    assert!(created.suggestions.is_empty());
    assert_eq!(
        off.commit(&ws(WS), &pickup.id).await.unwrap_err(),
        PlanningError::SuggestionsOff
    );
    // Receipts and exports are not suggestions: they still work.
    rig.trips
        .set("t1", &format!("planning:{}:2:1", g.id), BOUGHT, 50, 20);
    let g = off.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(line(&g, BOUGHT).received, 20);
    // Switching back on regenerates.
    let on = rig.service_with(true);
    let g = on.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(open(&g, SuggestionKind::Shopping).quantity, 30);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn goals_compete_for_stock_in_creation_order() {
    let rig = rig().await;
    rig.inventory.set(BOUGHT, 60);
    let mut a = goal();
    a.lines = vec![LineSpec {
        type_id: TypeId::new(BOUGHT),
        quantity: 50,
        policy: LinePolicy::Buy,
    }];
    let mut b = a.clone();
    b.name = "B".into();
    b.product_type_id = TypeId::new(PRODUCT + 1);
    let a = rig.service.create_goal(&ws(WS), a).await.unwrap();
    rig.clock.advance(Duration::from_millis(5));
    let b = rig.service.create_goal(&ws(WS), b).await.unwrap();
    let all = rig.service.overview(&ws(WS)).await.unwrap().goals;
    let a = all.iter().find(|g| g.id == a.id).unwrap();
    let b = all.iter().find(|g| g.id == b.id).unwrap();
    assert_eq!(
        (line(a, BOUGHT).needed_now, line(a, BOUGHT).still_to_buy),
        (50, 0)
    );
    assert_eq!(
        (line(b, BOUGHT).needed_now, line(b, BOUGHT).still_to_buy),
        (10, 40)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn bad_goals_are_refused() {
    let rig = rig().await;
    let w = ws(WS);
    let bad = |f: &dyn Fn(&mut kernel::NewGoal)| {
        let mut g = goal();
        f(&mut g);
        g
    };
    for g in [
        bad(&|g| g.name = "  ".into()),
        bad(&|g| g.units = 0),
        bad(&|g| g.lines.clear()),
        bad(&|g| g.lines[0].quantity = 0),
        bad(&|g| g.lines[1].type_id = g.lines[0].type_id),
        bad(&|g| g.lines[0].type_id = g.product_type_id),
    ] {
        assert!(matches!(
            rig.service.create_goal(&w, g).await.unwrap_err(),
            PlanningError::Invalid(_)
        ));
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_recipe_cycle_across_goals_is_refused() {
    let rig = rig().await;
    let w = ws(WS);
    // Goal A: product 1230 needs 2000. Goal B: product 2000 needs 1230 would close the loop.
    rig.service.create_goal(&w, goal()).await.unwrap();
    let mut b = goal();
    b.product_type_id = TypeId::new(PI);
    b.lines = vec![LineSpec {
        type_id: TypeId::new(PRODUCT),
        quantity: 1,
        policy: LinePolicy::Buy,
    }];
    let err = rig.service.create_goal(&w, b).await.unwrap_err();
    assert!(
        matches!(err, PlanningError::Invalid(m) if m.contains("itself")),
        "{err:?}"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_cannot_see_or_change_a_goal() {
    let (rig, g) = started().await;
    let other = ws(OTHER_WS);
    assert_eq!(
        rig.service.refresh(&other, &g.id).await.unwrap_err(),
        PlanningError::NotFound
    );
    assert_eq!(
        rig.service
            .cancel_goal(&other, &g.id, g.version)
            .await
            .unwrap_err(),
        PlanningError::NotFound
    );
    let shop = open(&g, SuggestionKind::Shopping).id.clone();
    assert_eq!(
        rig.service.commit(&other, &shop).await.unwrap_err(),
        PlanningError::NotFound
    );
    assert!(rig.service.overview(&other).await.unwrap().goals.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn cancelling_a_goal_keeps_committed_suggestions() {
    let (rig, g) = started().await;
    let shop = open(&g, SuggestionKind::Shopping).clone();
    rig.service.commit(&ws(WS), &shop.id).await.unwrap();
    let g = rig
        .service
        .cancel_goal(&ws(WS), &g.id, g.version)
        .await
        .unwrap();
    assert_eq!(g.state, GoalState::Cancelled);
    assert_eq!(
        of_kind(&g, SuggestionKind::Shopping, SuggestionStatus::Committed).len(),
        1
    );
    assert!(g
        .suggestions
        .iter()
        .all(|s| s.status != SuggestionStatus::Open));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_port_failure_is_reported_not_treated_as_an_empty_forecast() {
    struct Down;
    impl kernel::ExpectedProduction for Down {
        fn expected<'a>(
            &'a self,
            _w: &'a kernel::WorkspaceId,
        ) -> futures_util::future::BoxFuture<
            'a,
            Result<Vec<kernel::ExpectedLine>, kernel::ColonyError>,
        > {
            Box::pin(async { Err(kernel::ColonyError::Unavailable) })
        }
    }
    let rig = rig().await;
    let service = crate::PlanningService::new(
        crate::PlanningStore::new(rig.t.db.clone()),
        rig.inventory.clone(),
        std::sync::Arc::new(Down),
        rig.colonies.clone(),
        rig.industry.clone(),
        rig.trips.clone(),
        rig.clock.clone(),
        crate::PlanningSettings {
            suggestions_enabled: true,
        },
    );
    let g = service.create_goal(&ws(WS), goal()).await.unwrap();
    assert_eq!(
        service.refresh(&ws(WS), &g.id).await.unwrap_err(),
        PlanningError::Unavailable
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_eraser_removes_every_row_of_a_workspace_and_only_that() {
    use kernel::WorkspaceDataEraser;
    let (rig, g) = started().await;
    rig.service
        .commit(&ws(WS), &open(&g, SuggestionKind::Shopping).id)
        .await
        .unwrap();
    rig.trips
        .set("t1", &format!("planning:{}:2:1", g.id), BOUGHT, 50, 5);
    rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    let mut other = goal();
    other.product_type_id = TypeId::new(PRODUCT + 7);
    rig.service.create_goal(&ws(OTHER_WS), other).await.unwrap();
    let eraser = crate::PlanningEraser::new(crate::PlanningStore::new(rig.t.db.clone()));
    assert_eq!(eraser.erase_workspace(&ws(WS)).await.unwrap(), 1);
    for sql in [
        "SELECT count(*) FROM planning_goals WHERE workspace_id = $1",
        "SELECT count(*) FROM planning_lines WHERE workspace_id = $1",
        "SELECT count(*) FROM planning_suggestions WHERE workspace_id = $1",
        "SELECT count(*) FROM planning_receipts WHERE workspace_id = $1",
    ] {
        let left: i64 = sqlx::query_scalar(sql)
            .bind(WS)
            .fetch_one(rig.t.db.pool())
            .await
            .unwrap();
        assert_eq!(left, 0, "{sql}");
    }
    assert_eq!(
        rig.service
            .overview(&ws(OTHER_WS))
            .await
            .unwrap()
            .goals
            .len(),
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn deleting_the_workspace_row_removes_planning_rows() {
    let (rig, _g) = started().await;
    sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
        .bind(WS)
        .execute(rig.t.db.pool())
        .await
        .unwrap();
    let left: i64 = sqlx::query_scalar("SELECT count(*) FROM planning_goals")
        .fetch_one(rig.t.db.pool())
        .await
        .unwrap();
    assert_eq!(left, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_racing_exports_of_the_last_unit_let_one_win() {
    let (rig, g) = started().await;
    rig.industry
        .set("plan-1", JobStatus::Delivered, &[], Some(3));
    let g = rig
        .service
        .link_plan(&ws(WS), &g.id, g.version, "plan-1")
        .await
        .unwrap();
    let service = std::sync::Arc::new(rig.service_with(true));
    let w = ws(WS);
    let a = service.export_surplus(&w, &g.id, 1, "a");
    let b = service.export_surplus(&w, &g.id, 1, "b");
    let (a, b) = tokio::join!(a, b);
    assert_eq!(a.is_ok() as u8 + b.is_ok() as u8, 1, "{a:?} {b:?}");
    let g = rig.service.refresh(&w, &g.id).await.unwrap();
    assert_eq!((g.exported, g.surplus_exportable), (1, 0));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_older_delivery_does_not_finish_a_new_suggestion_for_the_same_line() {
    let (rig, g) = started().await;
    let shop = open(&g, SuggestionKind::Shopping).clone();
    rig.service.commit(&ws(WS), &shop.id).await.unwrap();
    rig.trips
        .set("trip-line-1", &shop.requirement_ref, BOUGHT, 50, 50);
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    assert_eq!(line(&g, BOUGHT).received, 50);
    // The need grows from 50 to 80: 30 are still to buy and the new suggestion says so.
    let g = rig
        .service
        .edit_goal(
            &ws(WS),
            &g.id,
            g.version,
            kernel::GoalEdit {
                name: "Renamed".into(),
                units: 2,
                lines: vec![
                    LineSpec {
                        type_id: TypeId::new(PI),
                        quantity: 100,
                        policy: LinePolicy::Wait,
                    },
                    LineSpec {
                        type_id: TypeId::new(BOUGHT),
                        quantity: 80,
                        policy: LinePolicy::Buy,
                    },
                ],
            },
        )
        .await
        .unwrap();
    let next = open(&g, SuggestionKind::Shopping).clone();
    assert_eq!(next.quantity, 30);
    rig.service.commit(&ws(WS), &next.id).await.unwrap();
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    let still = g.suggestions.iter().find(|s| s.id == next.id).unwrap();
    assert_eq!(still.status, SuggestionStatus::Committed);
    rig.trips
        .set("trip-line-2", &next.requirement_ref, BOUGHT, 30, 30);
    let g = rig.service.refresh(&ws(WS), &g.id).await.unwrap();
    let done = g.suggestions.iter().find(|s| s.id == next.id).unwrap();
    assert_eq!(done.status, SuggestionStatus::Fulfilled);
    assert_eq!(line(&g, BOUGHT).received, 80);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_industry_plan_backs_one_goal() {
    let (rig, g) = started().await;
    rig.industry
        .set("plan-1", JobStatus::Delivered, &[], Some(10));
    rig.service
        .link_plan(&ws(WS), &g.id, g.version, "plan-1")
        .await
        .unwrap();
    rig.clock.advance(Duration::from_millis(5));
    let second = rig.service.create_goal(&ws(WS), goal()).await.unwrap();
    let err = rig
        .service
        .link_plan(&ws(WS), &second.id, second.version, "plan-1")
        .await
        .unwrap_err();
    assert!(
        matches!(err, PlanningError::Invalid(m) if m.contains("another goal")),
        "{err:?}"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_goals_cannot_close_a_recipe_cycle() {
    let rig = rig().await;
    let w = ws(WS);
    let service = std::sync::Arc::new(rig.service_with(true));
    let mut a = goal();
    a.product_type_id = TypeId::new(PRODUCT);
    a.lines = vec![LineSpec {
        type_id: TypeId::new(PI),
        quantity: 1,
        policy: LinePolicy::Buy,
    }];
    let mut b = goal();
    b.product_type_id = TypeId::new(PI);
    b.lines = vec![LineSpec {
        type_id: TypeId::new(PRODUCT),
        quantity: 1,
        policy: LinePolicy::Buy,
    }];
    let (x, y) = tokio::join!(service.create_goal(&w, a), service.create_goal(&w, b));
    assert_eq!(x.is_ok() as u8 + y.is_ok() as u8, 1, "{x:?} {y:?}");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_refresh_computed_from_older_state_is_rejected_once_a_newer_one_wrote() {
    use crate::store::{PlanningStore, RefreshWrite};
    let (rig, g) = started().await;
    let store = PlanningStore::new(rig.t.db.clone());
    let w = ws(WS);
    let now = kernel::UnixMillis(START);
    let write = RefreshWrite {
        delivered_output: Some(4),
        ..RefreshWrite::default()
    };
    store
        .apply_refresh(&w, &g.id, g.version, &write, now)
        .await
        .unwrap();
    let again = store
        .apply_refresh(&w, &g.id, g.version, &write, now)
        .await
        .unwrap_err();
    assert_eq!(again, PlanningError::Conflict);
    // A refresh that writes nothing leaves the version where it was.
    let snap = store.snapshot(&w).await.unwrap();
    let v = snap.goals[0].version;
    store
        .apply_refresh(&w, &g.id, v, &RefreshWrite::default(), now)
        .await
        .unwrap();
    assert_eq!(store.snapshot(&w).await.unwrap().goals[0].version, v);
}
