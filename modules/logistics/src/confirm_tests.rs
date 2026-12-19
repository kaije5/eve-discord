//! Collection, delivery, custody resolution and cancellation.

use std::time::Duration;

use kernel::{
    Channel, EventKind, ExitKind, ExitReport, HoldSpec, Leg, NewLine, NewTrip, ReservationState,
    RouteNote, TripEdit, TripError, TripPhase, TripView, TypeId,
};

use crate::testkit::{group, harness, ws, Harness, HOME, OTHER_WS, PLASTIC_WRAP, TRITANIUM, WS};

/// An allocated trip: outbound 50 Tritanium and 20 Plastic Wrap, return 100 Tritanium bought
/// for two builds.
async fn allocated(h: &Harness) -> TripView {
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
    let out = |type_id: u32, quantity: u64| NewLine {
        leg: Leg::Outbound,
        hold_id: hold.clone(),
        type_id: TypeId::new(type_id),
        quantity,
        source: Some(group(HOME, type_id)),
        requirement_ref: "manual".into(),
        value_limit_hundredths: None,
    };
    let back = NewLine {
        leg: Leg::Return,
        hold_id: hold.clone(),
        type_id: TypeId::new(TRITANIUM),
        quantity: 100,
        source: None,
        requirement_ref: "build A".into(),
        value_limit_hundredths: None,
    };
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, out(TRITANIUM, 50))
        .await
        .unwrap();
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, out(PLASTIC_WRAP, 20))
        .await
        .unwrap();
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, back)
        .await
        .unwrap();
    h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap()
}

fn line_of(t: &TripView, leg: Leg, type_id: u32) -> String {
    t.lines
        .iter()
        .find(|l| l.leg == leg && l.type_id.get() == type_id)
        .unwrap()
        .id
        .clone()
}

fn consumed(h: &Harness) -> usize {
    h.inventory
        .states()
        .iter()
        .filter(|(_, _, s)| *s == ReservationState::Consumed)
        .count()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn collecting_an_outbound_line_consumes_its_reservation_once() {
    let h = harness().await;
    let t = allocated(&h).await;
    let line = line_of(&t, Leg::Outbound, TRITANIUM);
    let first = h
        .service
        .collect(&ws(WS), &line, 0, 50, Channel::Web)
        .await
        .unwrap();
    assert_eq!(consumed(&h), 1);
    assert_eq!(first.phase, TripPhase::PartiallyPickedUp);
    let again = h
        .service
        .collect(&ws(WS), &line, 0, 50, Channel::Web)
        .await
        .unwrap();
    assert_eq!(consumed(&h), 1);
    assert_eq!(again.version, first.version, "a repeat changes nothing");
    let collected = again
        .history
        .iter()
        .filter(|e| e.kind == EventKind::Collected)
        .count();
    assert_eq!(collected, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_outbound_line_is_collected_all_at_once_and_only_when_allocated() {
    let h = harness().await;
    let t = allocated(&h).await;
    let line = line_of(&t, Leg::Outbound, TRITANIUM);
    assert!(matches!(
        h.service.collect(&ws(WS), &line, 0, 20, Channel::Web).await,
        Err(TripError::Invalid(_))
    ));
    assert!(matches!(
        h.service.collect(&ws(WS), &line, 0, 51, Channel::Web).await,
        Err(TripError::Invalid(_))
    ));
    // A line added after allocation has no reservation yet.
    let hold = t.holds[0].id.clone();
    let late = h
        .service
        .add_line(
            &ws(WS),
            &t.id,
            t.version,
            NewLine {
                leg: Leg::Outbound,
                hold_id: hold,
                type_id: TypeId::new(TRITANIUM),
                quantity: 10,
                source: Some(group(HOME, TRITANIUM)),
                requirement_ref: "manual".into(),
                value_limit_hundredths: None,
            },
        )
        .await
        .unwrap();
    let new_line = late.lines.iter().find(|l| !l.allocated).unwrap().id.clone();
    assert!(matches!(
        h.service.collect(&ws(WS), &new_line, 0, 10, Channel::Web).await,
        Err(TripError::Blocked(m)) if m.contains("Allocate")
    ));
    assert_eq!(consumed(&h), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn departure_needs_a_fresh_exit_on_a_wormhole_route_but_delivery_never_does() {
    let h = harness().await;
    let t = allocated(&h).await;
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
                    gate_jumps: None,
                    wormhole_crossings: Some(1),
                },
                inbound: RouteNote::default(),
            },
        )
        .await
        .unwrap();
    let report = ExitReport {
        label: "K162".into(),
        kind: ExitKind::Wormhole,
    };
    let t = h
        .service
        .report_exit(&ws(WS), &t.id, t.version, report)
        .await
        .unwrap();
    let out = line_of(&t, Leg::Outbound, TRITANIUM);
    h.service
        .collect(&ws(WS), &out, 0, 50, Channel::Web)
        .await
        .unwrap();
    h.clock.advance(Duration::from_secs(5 * 3600));
    let other = line_of(&t, Leg::Outbound, PLASTIC_WRAP);
    assert!(matches!(
        h.service.collect(&ws(WS), &other, 0, 20, Channel::Web).await,
        Err(TripError::Blocked(m)) if m.contains("stale")
    ));
    assert_eq!(consumed(&h), 1, "the blocked line was not consumed");
    let done = h
        .service
        .deliver(&ws(WS), &out, 0, 50, Channel::Web)
        .await
        .unwrap();
    assert_eq!(
        done.lines.iter().find(|l| l.id == out).unwrap().delivered,
        50
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_duplicate_delivery_click_counts_once() {
    let h = harness().await;
    let t = allocated(&h).await;
    let back = line_of(&t, Leg::Return, TRITANIUM);
    h.service
        .collect(&ws(WS), &back, 0, 100, Channel::Web)
        .await
        .unwrap();
    let one = h
        .service
        .deliver(&ws(WS), &back, 0, 40, Channel::Web)
        .await
        .unwrap();
    let two = h
        .service
        .deliver(&ws(WS), &back, 0, 40, Channel::Web)
        .await
        .unwrap();
    assert_eq!(
        two.lines.iter().find(|l| l.id == back).unwrap().delivered,
        40
    );
    assert_eq!(one.version, two.version);
    let steps = two
        .history
        .iter()
        .filter(|e| e.kind == EventKind::Delivered)
        .count();
    assert_eq!(steps, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_late_retry_with_an_old_expectation_is_a_conflict() {
    let h = harness().await;
    let t = allocated(&h).await;
    let back = line_of(&t, Leg::Return, TRITANIUM);
    h.service
        .collect(&ws(WS), &back, 0, 100, Channel::Web)
        .await
        .unwrap();
    h.service
        .deliver(&ws(WS), &back, 0, 40, Channel::Web)
        .await
        .unwrap();
    h.service
        .deliver(&ws(WS), &back, 40, 80, Channel::Web)
        .await
        .unwrap();
    assert_eq!(
        h.service.deliver(&ws(WS), &back, 0, 60, Channel::Web).await,
        Err(TripError::Conflict)
    );
    assert_eq!(
        h.service
            .deliver(&ws(WS), &back, 80, 70, Channel::Web)
            .await,
        Err(TripError::Conflict),
        "a total never goes down"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_partial_return_delivery_leaves_the_balance_open() {
    let h = harness().await;
    let t = allocated(&h).await;
    let back = line_of(&t, Leg::Return, TRITANIUM);
    h.service
        .collect(&ws(WS), &back, 0, 100, Channel::Web)
        .await
        .unwrap();
    for (type_id, qty) in [(TRITANIUM, 50), (PLASTIC_WRAP, 20)] {
        let l = line_of(&t, Leg::Outbound, type_id);
        h.service
            .collect(&ws(WS), &l, 0, qty, Channel::Web)
            .await
            .unwrap();
    }
    let t = h
        .service
        .deliver(&ws(WS), &back, 0, 60, Channel::Web)
        .await
        .unwrap();
    assert_eq!(t.phase, TripPhase::PartiallyDelivered);
    let summary = h.service.list(&ws(WS)).await.unwrap().remove(0);
    assert_eq!(summary.in_custody, 70 + 40);
    assert_eq!(summary.to_collect, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn nothing_can_be_delivered_that_was_not_collected() {
    let h = harness().await;
    let t = allocated(&h).await;
    let back = line_of(&t, Leg::Return, TRITANIUM);
    assert!(matches!(
        h.service.deliver(&ws(WS), &back, 0, 1, Channel::Web).await,
        Err(TripError::Invalid(_))
    ));
    h.service
        .collect(&ws(WS), &back, 0, 30, Channel::Web)
        .await
        .unwrap();
    assert!(matches!(
        h.service.deliver(&ws(WS), &back, 0, 31, Channel::Web).await,
        Err(TripError::Invalid(_))
    ));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn web_and_discord_confirmations_share_one_state() {
    let h = harness().await;
    let t = allocated(&h).await;
    let back = line_of(&t, Leg::Return, TRITANIUM);
    h.service
        .collect(&ws(WS), &back, 0, 100, Channel::Web)
        .await
        .unwrap();
    h.service
        .deliver(&ws(WS), &back, 0, 100, Channel::Web)
        .await
        .unwrap();
    let repeat = h
        .service
        .deliver(&ws(WS), &back, 0, 100, Channel::Discord)
        .await
        .unwrap();
    assert_eq!(
        repeat
            .lines
            .iter()
            .find(|l| l.id == back)
            .unwrap()
            .delivered,
        100
    );
    let delivered: Vec<_> = repeat
        .history
        .iter()
        .filter(|e| e.kind == EventKind::Delivered)
        .collect();
    assert_eq!(delivered.len(), 1);
    assert_eq!(
        delivered[0].channel,
        Channel::Web,
        "the first confirmation keeps its channel"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_confirmations_at_once_have_one_effect() {
    let h = harness().await;
    let t = allocated(&h).await;
    let back = line_of(&t, Leg::Return, TRITANIUM);
    h.service
        .collect(&ws(WS), &back, 0, 100, Channel::Web)
        .await
        .unwrap();
    let w = ws(WS);
    let (a, b) = tokio::join!(
        h.service.deliver(&w, &back, 0, 100, Channel::Web),
        h.service.deliver(&w, &back, 0, 100, Channel::Discord),
    );
    assert!(a.is_ok() && b.is_ok());
    let t = h.service.get(&w, &t.id).await.unwrap();
    assert_eq!(
        t.lines.iter().find(|l| l.id == back).unwrap().delivered,
        100
    );
    assert_eq!(
        t.history
            .iter()
            .filter(|e| e.kind == EventKind::Delivered)
            .count(),
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_cannot_confirm_a_line() {
    let h = harness().await;
    let t = allocated(&h).await;
    let back = line_of(&t, Leg::Return, TRITANIUM);
    assert_eq!(
        h.service
            .collect(&ws(OTHER_WS), &back, 0, 1, Channel::Discord)
            .await,
        Err(TripError::NotFound)
    );
    assert_eq!(
        h.service
            .deliver(&ws(OTHER_WS), &back, 0, 1, Channel::Discord)
            .await,
        Err(TripError::NotFound)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn cancelling_after_pickup_releases_the_rest_and_keeps_the_collected_goods_in_custody() {
    let h = harness().await;
    let t = allocated(&h).await;
    let picked = line_of(&t, Leg::Outbound, TRITANIUM);
    h.service
        .collect(&ws(WS), &picked, 0, 50, Channel::Web)
        .await
        .unwrap();
    let t = h.service.get(&ws(WS), &t.id).await.unwrap();
    let t = h.service.cancel(&ws(WS), &t.id, t.version).await.unwrap();
    assert_eq!(t.phase, TripPhase::Cancelled);
    assert!(
        t.custody_open,
        "the collected goods are still with the pilot"
    );
    assert_eq!(consumed(&h), 1, "collected stock stays consumed");
    let released = h
        .inventory
        .states()
        .iter()
        .filter(|(_, _, s)| *s == ReservationState::Released)
        .count();
    assert_eq!(released, 1, "the uncollected line was released");
    assert_eq!(
        t.lines
            .iter()
            .find(|l| l.id == picked)
            .unwrap()
            .in_custody(),
        50
    );
    assert!(t.history.iter().any(|e| e.kind == EventKind::Released));
    let summary = h.service.list(&ws(WS)).await.unwrap().remove(0);
    assert_eq!((summary.to_collect, summary.in_custody), (0, 50));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_cancelled_trip_stays_open_until_every_collected_unit_is_resolved() {
    let h = harness().await;
    let t = allocated(&h).await;
    let picked = line_of(&t, Leg::Outbound, TRITANIUM);
    h.service
        .collect(&ws(WS), &picked, 0, 50, Channel::Web)
        .await
        .unwrap();
    let t = h.service.get(&ws(WS), &t.id).await.unwrap();
    let t = h.service.cancel(&ws(WS), &t.id, t.version).await.unwrap();
    assert!(matches!(
        h.service
            .collect(
                &ws(WS),
                &line_of(&t, Leg::Outbound, PLASTIC_WRAP),
                0,
                20,
                Channel::Web
            )
            .await,
        Err(TripError::Blocked(_))
    ));
    assert!(matches!(
        h.service
            .add_line(
                &ws(WS),
                &t.id,
                t.version,
                NewLine {
                    leg: Leg::Return,
                    hold_id: t.holds[0].id.clone(),
                    type_id: TypeId::new(TRITANIUM),
                    quantity: 1,
                    source: None,
                    requirement_ref: "x".into(),
                    value_limit_hundredths: None,
                }
            )
            .await,
        Err(TripError::Blocked(_))
    ));
    h.service
        .deliver(&ws(WS), &picked, 0, 10, Channel::Web)
        .await
        .unwrap();
    h.service
        .resolve(&ws(WS), &picked, 0, 30, false, Channel::Web)
        .await
        .unwrap();
    let still = h.service.get(&ws(WS), &t.id).await.unwrap();
    assert!(still.custody_open);
    let done = h
        .service
        .resolve(&ws(WS), &picked, 0, 10, true, Channel::Discord)
        .await
        .unwrap();
    assert!(!done.custody_open);
    assert_eq!(done.phase, TripPhase::Cancelled);
    let l = done.lines.iter().find(|l| l.id == picked).unwrap();
    assert_eq!((l.delivered, l.returned, l.lost), (10, 30, 10));
    // Repeating a resolution changes nothing.
    let repeat = h
        .service
        .resolve(&ws(WS), &picked, 0, 30, false, Channel::Web)
        .await
        .unwrap();
    assert_eq!(repeat.version, done.version);
    assert!(matches!(
        h.service
            .resolve(&ws(WS), &picked, 10, 11, true, Channel::Web)
            .await,
        Err(TripError::Invalid(_))
    ));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn cancel_is_guarded_and_collecting_delivering_and_cancelling_survive_a_dispatch_pause() {
    let h = harness().await;
    let t = allocated(&h).await;
    assert_eq!(
        h.service.cancel(&ws(WS), &t.id, t.version - 1).await,
        Err(TripError::Conflict)
    );
    assert_eq!(
        h.service.cancel(&ws(OTHER_WS), &t.id, t.version).await,
        Err(TripError::NotFound)
    );
    let paused = h.paused();
    let back = line_of(&t, Leg::Return, TRITANIUM);
    paused
        .collect(&ws(WS), &back, 0, 10, Channel::Discord)
        .await
        .unwrap();
    paused
        .deliver(&ws(WS), &back, 0, 10, Channel::Discord)
        .await
        .unwrap();
    let t = paused.get(&ws(WS), &t.id).await.unwrap();
    assert!(!t.dispatch_enabled);
    let cancelled = paused.cancel(&ws(WS), &t.id, t.version).await.unwrap();
    assert_eq!(cancelled.phase, TripPhase::Cancelled);
    assert_eq!(
        paused.allocate(&ws(WS), &t.id, cancelled.version).await,
        Err(TripError::Paused)
    );
}
