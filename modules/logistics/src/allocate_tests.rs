//! Allocation: reserving the outbound lines through the inventory port.

use std::time::Duration;

use kernel::{
    EventKind, ExitKind, ExitReport, HoldSpec, Leg, NewLine, NewTrip, ReservationState,
    ReserveRequest, RouteNote, TripEdit, TripError, TripPhase, TripView, TypeId,
};

use crate::testkit::{group, harness, harness_with, ws, Harness, HOME, OTHER_WS, TRITANIUM, WS};

async fn trip_with_two_lines(h: &Harness) -> TripView {
    let t = h
        .service
        .create(
            &ws(WS),
            NewTrip {
                name: "Run".into(),
                origin_label: "Home".into(),
                destination_label: "Jita".into(),
            },
        )
        .await
        .unwrap();
    let t = h
        .service
        .add_hold(
            &ws(WS),
            &t.id,
            t.version,
            HoldSpec {
                name: "Cargo".into(),
                capacity_micro_m3: 100_000_000,
                accepted: None,
            },
        )
        .await
        .unwrap();
    let hold = t.holds[0].id.clone();
    let line = |type_id: u32, quantity: u64| NewLine {
        leg: Leg::Outbound,
        hold_id: hold.clone(),
        type_id: TypeId::new(type_id),
        quantity,
        source: Some(group(HOME, type_id)),
        requirement_ref: "manual".into(),
        value_limit_hundredths: None,
    };
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, line(TRITANIUM, 50))
        .await
        .unwrap();
    h.service
        .add_line(&ws(WS), &t.id, t.version, line(81_143, 20))
        .await
        .unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn allocate_reserves_each_line_once_even_when_repeated() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    let t = h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    assert_eq!(t.phase, TripPhase::Allocated);
    assert!(t.lines.iter().all(|l| l.allocated));
    assert_eq!(h.inventory.states().len(), 2);
    let again = h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    assert_eq!(h.inventory.states().len(), 2, "no second reservation");
    let allocated: Vec<_> = again
        .history
        .iter()
        .filter(|e| e.kind == EventKind::Allocated)
        .collect();
    assert_eq!(allocated.len(), 2, "one custody event per line");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn insufficient_stock_allocates_nothing_and_leaves_no_reservation_behind() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    h.inventory.set_stock(group(HOME, 81_143), 5);
    assert_eq!(
        h.service.allocate(&ws(WS), &t.id, t.version).await,
        Err(TripError::Insufficient { available: 5 })
    );
    let after = h.service.get(&ws(WS), &t.id).await.unwrap();
    assert!(after.lines.iter().all(|l| !l.allocated));
    assert_eq!(after.version, t.version, "nothing changed");
    assert!(
        h.inventory
            .states()
            .iter()
            .all(|(_, _, s)| *s == ReservationState::Released),
        "the first line's reservation was given back"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_reservation_made_before_a_crash_is_adopted_not_doubled() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    let line = &t.lines[0];
    // The reservation exists under the line's key, but the row never saved it.
    let key = format!("logistics:{}:{}:1", t.id, line.id);
    kernel::InventoryReservations::reserve(
        &*h.inventory,
        &ws(WS),
        ReserveRequest {
            idempotency_key: key,
            owner_ref: format!("trip:{}:line:{}", t.id, line.id),
            group: line.source.unwrap(),
            quantity: line.quantity,
        },
    )
    .await
    .unwrap();
    let t = h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    assert!(t.lines.iter().all(|l| l.allocated));
    assert_eq!(
        h.inventory.states().len(),
        2,
        "the existing reservation was reused"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_released_reservation_under_the_key_gets_a_fresh_one() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    let line = &t.lines[0];
    let key = format!("logistics:{}:{}:1", t.id, line.id);
    let made = kernel::InventoryReservations::reserve(
        &*h.inventory,
        &ws(WS),
        ReserveRequest {
            idempotency_key: key,
            owner_ref: format!("trip:{}:line:{}", t.id, line.id),
            group: line.source.unwrap(),
            quantity: line.quantity,
        },
    )
    .await
    .unwrap();
    kernel::InventoryReservations::release(&*h.inventory, &ws(WS), &made.id)
        .await
        .unwrap();
    let t = h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    assert!(t.lines.iter().all(|l| l.allocated));
    let active = h
        .inventory
        .states()
        .iter()
        .filter(|(_, _, s)| *s == ReservationState::Active)
        .count();
    assert_eq!(active, 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn dispatch_pause_and_switched_off_reservations_refuse_allocation() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    *h.inventory.disabled.lock().unwrap() = true;
    assert!(matches!(
        h.service.allocate(&ws(WS), &t.id, t.version).await,
        Err(TripError::Blocked(m)) if m.contains("switched off")
    ));
    let paused = harness_with(false).await;
    assert_eq!(
        paused.service.allocate(&ws(WS), &"0".repeat(32), 1).await,
        Err(TripError::Paused)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_and_a_stale_version_cannot_allocate() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    assert_eq!(
        h.service.allocate(&ws(OTHER_WS), &t.id, t.version).await,
        Err(TripError::NotFound)
    );
    assert_eq!(
        h.service.allocate(&ws(WS), &t.id, t.version - 1).await,
        Err(TripError::Conflict)
    );
    assert!(h.inventory.states().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_trip_with_nothing_on_it_cannot_be_allocated() {
    let h = harness().await;
    let t = h
        .service
        .create(
            &ws(WS),
            NewTrip {
                name: "Empty".into(),
                origin_label: "a".into(),
                destination_label: "b".into(),
            },
        )
        .await
        .unwrap();
    assert!(matches!(
        h.service.allocate(&ws(WS), &t.id, t.version).await,
        Err(TripError::Invalid(_))
    ));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_stale_exit_blocks_a_wormhole_route_until_it_is_confirmed_again() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    let t = h
        .service
        .edit(
            &ws(WS),
            &t.id,
            t.version,
            TripEdit {
                name: t.name.clone(),
                origin_label: t.origin_label.clone(),
                destination_label: t.destination_label.clone(),
                outbound: RouteNote {
                    gate_jumps: Some(3),
                    wormhole_crossings: Some(1),
                },
                inbound: RouteNote::default(),
            },
        )
        .await
        .unwrap();
    assert!(matches!(
        h.service.allocate(&ws(WS), &t.id, t.version).await,
        Err(TripError::Blocked(m)) if m.contains("Report the exit")
    ));
    let report = || ExitReport {
        label: "K162 near Jita".into(),
        kind: ExitKind::Wormhole,
    };
    let t = h
        .service
        .report_exit(&ws(WS), &t.id, t.version, report())
        .await
        .unwrap();
    h.clock.advance(Duration::from_secs(4 * 3600 + 1));
    assert!(matches!(
        h.service.allocate(&ws(WS), &t.id, t.version).await,
        Err(TripError::Blocked(m)) if m.contains("stale")
    ));
    assert!(
        h.inventory.states().is_empty(),
        "nothing was reserved while blocked"
    );
    let t = h
        .service
        .report_exit(&ws(WS), &t.id, t.version, report())
        .await
        .unwrap();
    let t = h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    assert_eq!(t.phase, TripPhase::Allocated);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_gate_only_route_ignores_the_age_of_the_exit_report() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    let t = h
        .service
        .report_exit(
            &ws(WS),
            &t.id,
            t.version,
            ExitReport {
                label: "Gate".into(),
                kind: ExitKind::Gate,
            },
        )
        .await
        .unwrap();
    h.clock.advance(Duration::from_secs(48 * 3600));
    assert_eq!(
        h.service
            .allocate(&ws(WS), &t.id, t.version)
            .await
            .unwrap()
            .phase,
        TripPhase::Allocated
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn removing_an_allocated_line_releases_its_stock_and_keeps_the_trail() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    let t = h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    let gone = t.lines[0].id.clone();
    let t = h
        .service
        .remove_line(&ws(WS), &t.id, t.version, &gone)
        .await
        .unwrap();
    assert_eq!(t.lines.len(), 1);
    assert!(t.history.iter().any(|e| e.kind == EventKind::Released));
    let released = h
        .inventory
        .states()
        .iter()
        .filter(|(_, _, s)| *s == ReservationState::Released)
        .count();
    assert_eq!(released, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn allocation_recovers_after_repeated_shortages() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    let workspace = ws(WS);
    h.inventory.set_stock(group(HOME, 81_143), 5);
    for _ in 0..6 {
        assert_eq!(
            h.service.allocate(&workspace, &t.id, t.version).await,
            Err(TripError::Insufficient { available: 5 })
        );
    }
    h.inventory.set_stock(group(HOME, 81_143), 20);
    assert!(h
        .service
        .allocate(&workspace, &t.id, t.version)
        .await
        .unwrap()
        .lines
        .iter()
        .all(|line| line.allocated));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_allocation_preserves_the_winning_reservations() {
    let h = harness().await;
    let t = trip_with_two_lines(&h).await;
    let workspace = ws(WS);
    let (a, b) = tokio::join!(
        h.service.allocate(&workspace, &t.id, t.version),
        h.service.allocate(&workspace, &t.id, t.version),
    );
    let (saved, stale) = if a.is_ok() { (a, b) } else { (b, a) };
    assert!(saved.unwrap().lines.iter().all(|line| line.allocated));
    assert_eq!(stale, Err(TripError::Conflict));
    assert_eq!(
        h.inventory
            .states()
            .iter()
            .filter(|(_, _, state)| *state == ReservationState::Active)
            .count(),
        2
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn stale_changes_leave_stock_reserved_and_committed_removal_can_retry_release() {
    let h = harness().await;
    let workspace = ws(WS);
    let t = trip_with_two_lines(&h).await;
    let saved = h
        .service
        .allocate(&workspace, &t.id, t.version)
        .await
        .unwrap();
    let line = &saved.lines[0].id;
    assert_eq!(
        h.service.cancel(&workspace, &t.id, t.version).await,
        Err(TripError::Conflict)
    );
    assert_eq!(
        h.service
            .remove_line(&workspace, &t.id, t.version, line)
            .await,
        Err(TripError::Conflict)
    );
    assert!(h
        .inventory
        .states()
        .iter()
        .all(|(_, _, state)| *state == ReservationState::Active));

    *h.inventory.release_unavailable.lock().unwrap() = true;
    let removed = h
        .service
        .remove_line(&workspace, &t.id, saved.version, line)
        .await
        .unwrap();
    assert!(removed.lines.iter().all(|row| row.id != *line));
    assert!(h
        .inventory
        .states()
        .iter()
        .all(|(_, _, state)| *state == ReservationState::Active));
    *h.inventory.release_unavailable.lock().unwrap() = false;
    h.service.recover_pending_releases().await.unwrap();
    assert_eq!(
        h.inventory
            .states()
            .iter()
            .filter(|(_, _, state)| *state == ReservationState::Released)
            .count(),
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn adding_to_an_allocated_trip_uses_the_remaining_stock() {
    let h = harness().await;
    let workspace = ws(WS);
    let source = group(HOME, TRITANIUM);
    h.inventory.set_stock(source, 100);
    let t = trip_with_two_lines(&h).await;
    let t = h
        .service
        .allocate(&workspace, &t.id, t.version)
        .await
        .unwrap();
    h.service
        .add_line(
            &workspace,
            &t.id,
            t.version,
            NewLine {
                leg: Leg::Outbound,
                hold_id: t.holds[0].id.clone(),
                type_id: TypeId::new(TRITANIUM),
                quantity: 20,
                source: Some(source),
                requirement_ref: "extra".into(),
                value_limit_hundredths: None,
            },
        )
        .await
        .unwrap();
}
