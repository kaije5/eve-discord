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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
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
#[ignore = "needs TEST_POSTGRES_URL"]
async fn dispatch_pause_refuses_new_trips_but_keeps_reading() {
    let h = harness_with(false).await;
    assert_eq!(
        h.service.create(&ws(WS), new_trip()).await,
        Err(TripError::Paused)
    );
    assert_eq!(h.service.list(&ws(WS)).await.unwrap(), vec![]);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn cancelled_history_does_not_count_toward_the_open_trip_limit() {
    let h = harness().await;
    let workspace = ws(WS);
    let create = || NewTrip {
        name: "Run".into(),
        origin_label: "Home".into(),
        destination_label: "Jita".into(),
    };
    sqlx::query(
        "INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label, cancelled_at, version, created_at, updated_at)
         SELECT lpad(to_hex(i), 32, '0'), $1, 'Run', 'Home', 'Jita', NULL, 1, 0, 0
         FROM generate_series(1, 200) AS i",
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

/// Two creates for a workspace with 199 open trips must take turns: without the workspace lock
/// both count 199, both insert and the limit is exceeded. The first session holds the lock after
/// counting; the second must wait for it, then see 200 and be refused.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_creates_cannot_exceed_the_open_trip_limit() {
    let h = harness().await;
    let w = ws(WS);
    sqlx::query(
        "INSERT INTO logistics_trips (trip_id, workspace_id, name, origin_label, destination_label, cancelled_at, version, created_at, updated_at)
         SELECT lpad(to_hex(i), 32, '0'), $1, 'Run', 'Home', 'Jita', NULL, 1, 0, 0
         FROM generate_series(1, 199) AS i",
    )
    .bind(w.as_str())
    .execute(h.db.db.pool())
    .await
    .unwrap();

    // The first request: lock the workspace, count 199, and stay open.
    let mut first = h.db.db.begin().await.unwrap();
    assert!(crate::store::lock_workspace(&mut first, &w).await.unwrap());
    assert_eq!(
        crate::store::count_open_trips(&mut first, &w)
            .await
            .unwrap(),
        199
    );

    let service = h.service.clone();
    let second_w = w.clone();
    let second = tokio::spawn(async move { service.create(&second_w, new_trip()).await });
    // Wait until the second request is blocked on a lock held by the first.
    let mut waiting = 0_i64;
    for _ in 0..400 {
        waiting = sqlx::query_scalar(
            "SELECT COUNT(*) FROM pg_stat_activity
             WHERE datname = current_database() AND wait_event_type = 'Lock'",
        )
        .fetch_one(h.db.db.pool())
        .await
        .unwrap();
        if waiting > 0 {
            break;
        }
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    assert_eq!(waiting, 1, "the second create must wait for the first");

    crate::store::insert_trip(
        &mut first,
        &w,
        &format!("{:032x}", 1_000),
        "Run",
        "Home",
        "Jita",
        kernel::UnixMillis(2_000_000),
    )
    .await
    .unwrap();
    first.commit().await.unwrap();

    assert!(matches!(second.await.unwrap(), Err(TripError::Blocked(_))));
    let mut conn = h.db.db.pool().acquire().await.unwrap();
    assert_eq!(
        crate::store::count_open_trips(&mut conn, &w).await.unwrap(),
        200
    );
}

/// The version guard must hold across sessions, not only inside one: a second change that read
/// the same version while the first was still open must be refused once the first commits.
/// Without the trip row lock the second would pass the guard on the stale version.
#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_change_that_read_a_stale_version_waits_for_the_open_one_and_is_refused() {
    let h = harness().await;
    let w = ws(WS);
    let trip = h.service.create(&w, new_trip()).await.unwrap();
    let now = kernel::UnixMillis(2_000_000);

    let mut first = h.db.db.begin().await.unwrap();
    crate::store::bump(&mut first, &w, &trip.id, trip.version, now)
        .await
        .unwrap();

    let other = h.db.another().await;
    let (second_w, id, version) = (w.clone(), trip.id.clone(), trip.version);
    let second = tokio::spawn(async move {
        let mut tx = other.begin().await.unwrap();
        crate::store::bump(&mut tx, &second_w, &id, version, now)
            .await
            .map(|_| ())
    });
    // Wait until the second session is blocked on a lock held by the first.
    let mut waiting = 0_i64;
    for _ in 0..400 {
        waiting = sqlx::query_scalar(
            "SELECT COUNT(*) FROM pg_stat_activity
             WHERE datname = current_database() AND wait_event_type = 'Lock'",
        )
        .fetch_one(h.db.db.pool())
        .await
        .unwrap();
        if waiting > 0 {
            break;
        }
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    assert_eq!(waiting, 1, "the second change must be waiting on the first");
    first.commit().await.unwrap();
    assert_eq!(second.await.unwrap(), Err(TripError::Conflict));
}
