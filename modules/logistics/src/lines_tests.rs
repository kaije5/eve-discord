//! Manifest and shopping lines: holds, volumes, capacity per leg and the stock hint.

use kernel::{HoldSpec, Leg, NewLine, NewTrip, TripError, TripPhase, TripView, TypeId};

use crate::testkit::{
    group, harness, harness_with, ws, Harness, GAS, HOME, OTHER_WS, PLASTIC_WRAP, TRITANIUM, WS,
};

/// A trip with one general 1 m³ hold (room for 100 units of the 0.01 m³ test items) and one gas
/// hold that accepts only gas.
async fn trip_with_holds(h: &Harness) -> (TripView, String, String) {
    let trip = h
        .service
        .create(
            &ws(WS),
            NewTrip {
                name: "Jita run".into(),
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
            &trip.id,
            1,
            HoldSpec {
                name: "Cargo".into(),
                capacity_micro_m3: 1_000_000,
                accepted: None,
            },
        )
        .await
        .unwrap();
    let t = h
        .service
        .add_hold(
            &ws(WS),
            &trip.id,
            t.version,
            HoldSpec {
                name: "Gas hold".into(),
                capacity_micro_m3: 10_000_000,
                accepted: Some(vec![TypeId::new(GAS)]),
            },
        )
        .await
        .unwrap();
    let cargo = t.holds[0].id.clone();
    let gas = t.holds[1].id.clone();
    (t, cargo, gas)
}

fn outbound(hold: &str, type_id: u32, quantity: u64) -> NewLine {
    NewLine {
        leg: Leg::Outbound,
        hold_id: hold.into(),
        type_id: TypeId::new(type_id),
        quantity,
        source: Some(group(HOME, type_id)),
        requirement_ref: "manual".into(),
        value_limit_hundredths: None,
    }
}

fn shopping(hold: &str, type_id: u32, quantity: u64, who: &str) -> NewLine {
    NewLine {
        leg: Leg::Return,
        hold_id: hold.into(),
        type_id: TypeId::new(type_id),
        quantity,
        source: None,
        requirement_ref: who.into(),
        value_limit_hundredths: Some(15_000_000),
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_known_volume_in_a_general_hold_is_loaded_and_counted() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, TRITANIUM, 60))
        .await
        .unwrap();
    assert_eq!(t.lines.len(), 1);
    assert_eq!(t.lines[0].loaded_volume_micro_m3, 600_000);
    assert_eq!(t.lines[0].type_name.as_deref(), Some("Item 34"));
    assert!(!t.lines[0].allocated);
    assert_eq!(t.holds[0].used_outbound_micro_m3, 600_000);
    assert_eq!(t.holds[0].used_return_micro_m3, 0);
    assert_eq!(t.phase, TripPhase::Draft);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_specialised_hold_rejects_what_is_not_on_its_list() {
    let h = harness().await;
    let (t, _, gas) = trip_with_holds(&h).await;
    let rejected = h
        .service
        .add_line(&ws(WS), &t.id, t.version, outbound(&gas, PLASTIC_WRAP, 10))
        .await;
    assert!(matches!(rejected, Err(TripError::Blocked(m)) if m.contains("does not accept")));
    let ok = h
        .service
        .add_line(&ws(WS), &t.id, t.version, outbound(&gas, GAS, 10))
        .await
        .unwrap();
    assert_eq!(ok.lines.len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_unknown_volume_cannot_be_confirmed_into_a_hold() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    let rejected = h
        .service
        .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, 99, 1))
        .await;
    assert!(matches!(rejected, Err(TripError::Blocked(m)) if m.contains("volume")));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_load_that_does_not_fit_says_how_many_do() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    assert_eq!(
        h.service
            .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, TRITANIUM, 150))
            .await,
        Err(TripError::DoesNotFit { fits: 100 })
    );
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, TRITANIUM, 100))
        .await
        .unwrap();
    assert_eq!(
        h.service
            .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, PLASTIC_WRAP, 1))
            .await,
        Err(TripError::DoesNotFit { fits: 0 })
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn capacity_is_counted_per_leg() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, TRITANIUM, 100))
        .await
        .unwrap();
    let t = h
        .service
        .add_line(
            &ws(WS),
            &t.id,
            t.version,
            shopping(&cargo, PLASTIC_WRAP, 100, "manual"),
        )
        .await
        .unwrap();
    assert_eq!(t.holds[0].used_outbound_micro_m3, 1_000_000);
    assert_eq!(t.holds[0].used_return_micro_m3, 1_000_000);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_outbound_line_needs_stock_and_a_return_line_must_not_name_one() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    let mut no_source = outbound(&cargo, TRITANIUM, 5);
    no_source.source = None;
    assert!(matches!(
        h.service
            .add_line(&ws(WS), &t.id, t.version, no_source)
            .await,
        Err(TripError::Invalid(_))
    ));
    let mut wrong_type = outbound(&cargo, TRITANIUM, 5);
    wrong_type.source = Some(group(HOME, PLASTIC_WRAP));
    assert!(matches!(
        h.service
            .add_line(&ws(WS), &t.id, t.version, wrong_type)
            .await,
        Err(TripError::Invalid(_))
    ));
    let mut with_source = shopping(&cargo, TRITANIUM, 5, "manual");
    with_source.source = Some(group(HOME, TRITANIUM));
    assert!(matches!(
        h.service
            .add_line(&ws(WS), &t.id, t.version, with_source)
            .await,
        Err(TripError::Invalid(_))
    ));
    h.inventory.set_stock(group(HOME, TRITANIUM), 40);
    assert_eq!(
        h.service
            .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, TRITANIUM, 41))
            .await,
        Err(TripError::Insufficient { available: 40 })
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_lines_of_one_trip_cannot_plan_the_same_units_twice() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    h.inventory.set_stock(group(HOME, TRITANIUM), 70);
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, TRITANIUM, 50))
        .await
        .unwrap();
    assert_eq!(
        h.service
            .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, TRITANIUM, 30))
            .await,
        Err(TripError::Insufficient { available: 20 })
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_foreign_hold_or_stale_version_is_refused_and_dispatch_pause_refuses_new_lines() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    let other_trip = h
        .service
        .create(
            &ws(OTHER_WS),
            NewTrip {
                name: "x".into(),
                origin_label: "a".into(),
                destination_label: "b".into(),
            },
        )
        .await
        .unwrap();
    assert_eq!(
        h.service
            .add_line(
                &ws(OTHER_WS),
                &other_trip.id,
                1,
                outbound(&cargo, TRITANIUM, 1)
            )
            .await,
        Err(TripError::NotFound),
        "a hold of another workspace is not found"
    );
    assert_eq!(
        h.service
            .add_line(&ws(WS), &t.id, 1, outbound(&cargo, TRITANIUM, 1))
            .await,
        Err(TripError::Conflict)
    );
    let paused = harness_with(false).await;
    assert_eq!(
        paused
            .service
            .add_line(
                &ws(WS),
                "0".repeat(32).as_str(),
                1,
                outbound("x", TRITANIUM, 1)
            )
            .await,
        Err(TripError::Paused)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn removing_a_line_frees_its_capacity_and_a_hold_in_use_cannot_be_removed() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    let t = h
        .service
        .add_line(&ws(WS), &t.id, t.version, outbound(&cargo, TRITANIUM, 100))
        .await
        .unwrap();
    assert!(matches!(
        h.service
            .remove_hold(&ws(WS), &t.id, t.version, &cargo)
            .await,
        Err(TripError::Blocked(_))
    ));
    let line = t.lines[0].id.clone();
    let t = h
        .service
        .remove_line(&ws(WS), &t.id, t.version, &line)
        .await
        .unwrap();
    assert!(t.lines.is_empty());
    assert_eq!(t.holds[0].used_outbound_micro_m3, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_shopping_list_keeps_who_asked_for_each_row() {
    let h = harness().await;
    let (t, cargo, _) = trip_with_holds(&h).await;
    let t = h
        .service
        .add_line(
            &ws(WS),
            &t.id,
            t.version,
            shopping(&cargo, TRITANIUM, 20, "build A"),
        )
        .await
        .unwrap();
    let t = h
        .service
        .add_line(
            &ws(WS),
            &t.id,
            t.version,
            shopping(&cargo, TRITANIUM, 30, "build B"),
        )
        .await
        .unwrap();
    let refs: Vec<_> = t
        .lines
        .iter()
        .map(|l| (l.requirement_ref.as_str(), l.quantity))
        .collect();
    assert_eq!(refs, vec![("build A", 20), ("build B", 30)]);
    assert!(t
        .lines
        .iter()
        .all(|l| l.value_limit_hundredths == Some(15_000_000)));
}
