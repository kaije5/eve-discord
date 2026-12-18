//! Trips, holds and the exit report through the console.

use std::time::Duration;

use kernel::{
    ExitKind, ExitReport, ExitState, HoldSpec, NewTrip, RouteNote, TripEdit, TripError, TripPhase,
    TypeId,
};

use crate::testkit::{harness, harness_with, ws, OTHER_WS, WS};

fn new_trip() -> NewTrip {
    NewTrip {
        name: "Jita run".into(),
        origin_label: "Home".into(),
        destination_label: "Jita".into(),
    }
}

fn general(capacity_m3: u64) -> HoldSpec {
    HoldSpec {
        name: "Cargo".into(),
        capacity_micro_m3: capacity_m3 * 1_000_000,
        accepted: None,
    }
}

#[tokio::test]
async fn a_new_trip_is_an_empty_draft_at_version_one() {
    let h = harness().await;
    let trip = h.service.create(&ws(WS), new_trip()).await.unwrap();
    assert_eq!(trip.version, 1);
    assert_eq!(trip.phase, TripPhase::Draft);
    assert!(trip.lines.is_empty() && trip.holds.is_empty() && trip.exit.is_none());
    assert_eq!(trip.id.len(), 32);
    let listed = h.service.list(&ws(WS)).await.unwrap();
    assert_eq!(listed.len(), 1);
    assert_eq!(listed[0].id, trip.id);
}

#[tokio::test]
async fn another_workspace_cannot_see_or_change_a_trip() {
    let h = harness().await;
    let trip = h.service.create(&ws(WS), new_trip()).await.unwrap();
    let other = ws(OTHER_WS);
    assert_eq!(
        h.service.get(&other, &trip.id).await,
        Err(TripError::NotFound)
    );
    assert_eq!(h.service.list(&other).await.unwrap(), vec![]);
    let edit = TripEdit {
        name: "Mine now".into(),
        origin_label: "x".into(),
        destination_label: "y".into(),
        outbound: RouteNote::default(),
        inbound: RouteNote::default(),
    };
    assert_eq!(
        h.service.edit(&other, &trip.id, 1, edit).await,
        Err(TripError::NotFound)
    );
    assert_eq!(
        h.service.get(&ws(WS), &trip.id).await.unwrap().name,
        "Jita run"
    );
}

#[tokio::test]
async fn an_edit_on_a_stale_version_is_a_conflict_and_changes_nothing() {
    let h = harness().await;
    let trip = h.service.create(&ws(WS), new_trip()).await.unwrap();
    let edit = |name: &str| TripEdit {
        name: name.into(),
        origin_label: "Home".into(),
        destination_label: "Jita".into(),
        outbound: RouteNote {
            gate_jumps: Some(9),
            wormhole_crossings: Some(0),
        },
        inbound: RouteNote::default(),
    };
    let edited = h
        .service
        .edit(&ws(WS), &trip.id, 1, edit("Renamed"))
        .await
        .unwrap();
    assert_eq!(edited.version, 2);
    assert_eq!(edited.outbound.gate_jumps, Some(9));
    assert_eq!(
        edited.inbound,
        RouteNote::default(),
        "unknown stays unknown"
    );
    assert_eq!(
        h.service.edit(&ws(WS), &trip.id, 1, edit("Late")).await,
        Err(TripError::Conflict)
    );
    assert_eq!(
        h.service.get(&ws(WS), &trip.id).await.unwrap().name,
        "Renamed"
    );
}

#[tokio::test]
async fn invalid_text_and_capacity_are_rejected() {
    let h = harness().await;
    let mut bad = new_trip();
    bad.name = "  ".into();
    assert!(matches!(
        h.service.create(&ws(WS), bad).await,
        Err(TripError::Invalid(_))
    ));
    let trip = h.service.create(&ws(WS), new_trip()).await.unwrap();
    let zero = HoldSpec {
        capacity_micro_m3: 0,
        ..general(1)
    };
    assert!(matches!(
        h.service.add_hold(&ws(WS), &trip.id, 1, zero).await,
        Err(TripError::Invalid(_))
    ));
    let mut line_break = general(1);
    line_break.name = "a\nb".into();
    assert!(matches!(
        h.service.add_hold(&ws(WS), &trip.id, 1, line_break).await,
        Err(TripError::Invalid(_))
    ));
}

#[tokio::test]
async fn holds_are_added_listed_and_removed_with_the_version_guard() {
    let h = harness().await;
    let trip = h.service.create(&ws(WS), new_trip()).await.unwrap();
    let gas = HoldSpec {
        name: "Gas hold".into(),
        capacity_micro_m3: 5_000_000_000,
        accepted: Some(vec![TypeId::new(25_268)]),
    };
    let with_cargo = h
        .service
        .add_hold(&ws(WS), &trip.id, 1, general(100))
        .await
        .unwrap();
    let with_gas = h.service.add_hold(&ws(WS), &trip.id, 2, gas).await.unwrap();
    assert_eq!(with_gas.version, 3);
    assert_eq!(with_gas.holds.len(), 2);
    let gas_view = with_gas
        .holds
        .iter()
        .find(|h| h.name == "Gas hold")
        .unwrap();
    assert_eq!(gas_view.accepted, Some(vec![TypeId::new(25_268)]));
    let cargo_id = with_cargo.holds[0].id.clone();
    assert_eq!(
        h.service.remove_hold(&ws(WS), &trip.id, 1, &cargo_id).await,
        Err(TripError::Conflict)
    );
    let removed = h
        .service
        .remove_hold(&ws(WS), &trip.id, 3, &cargo_id)
        .await
        .unwrap();
    assert_eq!(removed.holds.len(), 1);
    assert_eq!(
        h.service.remove_hold(&ws(WS), &trip.id, 4, &cargo_id).await,
        Err(TripError::NotFound)
    );
}

#[tokio::test]
async fn an_exit_report_goes_stale_and_a_new_report_freshens_it() {
    let h = harness().await;
    let trip = h.service.create(&ws(WS), new_trip()).await.unwrap();
    let report = || ExitReport {
        label: "K162 in Jita".into(),
        kind: ExitKind::Wormhole,
    };
    let reported = h
        .service
        .report_exit(&ws(WS), &trip.id, 1, report())
        .await
        .unwrap();
    let exit = reported.exit.unwrap();
    assert_eq!(
        (exit.kind, exit.state),
        (ExitKind::Wormhole, ExitState::Fresh)
    );
    h.clock.advance(Duration::from_secs(4 * 3600 + 1));
    let later = h.service.get(&ws(WS), &trip.id).await.unwrap();
    assert_eq!(later.exit.unwrap().state, ExitState::Stale);
    let again = h
        .service
        .report_exit(&ws(WS), &trip.id, 2, report())
        .await
        .unwrap();
    let exit = again.exit.unwrap();
    assert_eq!(exit.state, ExitState::Fresh);
    assert_eq!(exit.reported_at, kernel::Clock::now(&*h.clock));
}

#[tokio::test]
async fn dispatch_pause_refuses_new_trips_but_keeps_reading() {
    let h = harness_with(false).await;
    assert_eq!(
        h.service.create(&ws(WS), new_trip()).await,
        Err(TripError::Paused)
    );
    assert_eq!(h.service.list(&ws(WS)).await.unwrap(), vec![]);
}

#[tokio::test]
async fn cancelled_history_does_not_count_toward_the_open_trip_limit() {
    let h = harness().await;
    let workspace = ws(WS);
    let create = || NewTrip {
        name: "Run".into(),
        origin_label: "Home".into(),
        destination_label: "Jita".into(),
    };
    sqlx::query(
        "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200)
         INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label, cancelled_at, version, created_at, updated_at)
         SELECT printf('%032x', i), ?, 'Run', 'Home', 'Jita', NULL, 1, 0, 0 FROM n",
    )
    .bind(workspace.as_str())
    .execute(h.db.db.pool())
    .await
    .unwrap();
    assert!(matches!(
        h.service.create(&workspace, create()).await,
        Err(TripError::Blocked(_))
    ));
    h.service
        .cancel(&workspace, &format!("{:032x}", 1), 1)
        .await
        .unwrap();
    h.service.create(&workspace, create()).await.unwrap();
}
