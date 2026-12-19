//! Suggestions and the Discord entry point, through the `TripConsole` port.

use std::sync::Arc;

use kernel::{
    Channel, DiscordUserId, HoldSpec, Leg, NewLine, NewTrip, TripConsole, TripError, TripPhase,
    TypeId,
};

use crate::testkit::{
    group, harness, stock_line, ws, FakeDiscord, Harness, GAS, HOME, OTHER_WS, TRITANIUM, WS,
};

async fn trip(h: &Harness) -> kernel::TripView {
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
                capacity_micro_m3: 1_000_000,
                accepted: None,
            },
        )
        .await
        .unwrap();
    let hold = t.holds[0].id.clone();
    h.service
        .add_line(
            &ws(WS),
            &t.id,
            t.version,
            NewLine {
                leg: Leg::Outbound,
                hold_id: hold,
                type_id: TypeId::new(TRITANIUM),
                quantity: 40,
                source: Some(group(HOME, TRITANIUM)),
                requirement_ref: "manual".into(),
                value_limit_hundredths: None,
            },
        )
        .await
        .unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn suggestions_list_free_stock_that_fits_and_leave_out_what_the_trip_already_plans() {
    let h = harness().await;
    let t = trip(&h).await;
    {
        let mut overview = h.stock.0.lock().unwrap();
        overview.lines = vec![
            stock_line(group(HOME, TRITANIUM), 100),
            stock_line(group(HOME, GAS), 30),
            stock_line(group(HOME, 99), 7),
            stock_line(group(HOME, 81_143), 0),
        ];
    }
    let found = h.service.suggestions(&ws(WS), &t.id).await.unwrap();
    let by_type = |ty: u32| found.iter().find(|s| s.group.type_id.get() == ty);
    // 100 free, 40 already planned on this trip; 60 left, of which 60 fit (1 m³ hold, 40 used).
    let trit = by_type(TRITANIUM).unwrap();
    assert_eq!((trit.available, trit.fits), (60, Some(60)));
    // Gas is 0.1 m³ a unit: 60 m³... only 0.6 m³ left, so 6 fit.
    assert_eq!(by_type(GAS).unwrap().fits, Some(6));
    assert_eq!(
        by_type(99).unwrap().fits,
        None,
        "an unknown volume stays unknown"
    );
    assert!(by_type(81_143).is_none(), "nothing free, nothing suggested");
    assert_eq!(trit.location_label.as_deref(), Some("Home hangar"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn suggestions_of_another_workspaces_trip_are_not_found() {
    let h = harness().await;
    let t = trip(&h).await;
    assert_eq!(
        h.service.suggestions(&ws(OTHER_WS), &t.id).await,
        Err(TripError::NotFound)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_discord_user_sees_only_the_open_trips_of_their_own_workspace() {
    let h = harness().await;
    let t = trip(&h).await;
    let t = h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    let done = trip(&h).await;
    let done = h
        .service
        .cancel(&ws(WS), &done.id, done.version)
        .await
        .unwrap();
    assert_eq!(done.phase, TripPhase::Cancelled);

    let service = Arc::new(
        crate::TripService::new(
            crate::TripStore::new(h.db.db.clone()),
            h.inventory.clone(),
            Arc::new(crate::testkit::FakeVolumes(Default::default())),
            Arc::new(crate::testkit::FakeCatalog),
            h.stock.clone(),
            h.clock.clone(),
            crate::TripSettings {
                exit_stale_after: std::time::Duration::from_secs(60),
                dispatch_enabled: true,
            },
        )
        .with_discord(Arc::new(FakeDiscord(Some(ws(WS))))),
    );
    let console: Arc<dyn TripConsole> = service;
    let open = console
        .open_trips_for_discord(DiscordUserId::new(7))
        .await
        .unwrap();
    assert_eq!(
        open.len(),
        1,
        "a cancelled trip with no custody is not open"
    );
    assert_eq!(open[0].id, t.id);

    let stranger = crate::TripService::new(
        crate::TripStore::new(h.db.db.clone()),
        h.inventory.clone(),
        Arc::new(crate::testkit::FakeVolumes(Default::default())),
        Arc::new(crate::testkit::FakeCatalog),
        h.stock.clone(),
        h.clock.clone(),
        crate::TripSettings {
            exit_stale_after: std::time::Duration::from_secs(60),
            dispatch_enabled: true,
        },
    )
    .with_discord(Arc::new(FakeDiscord(None)));
    assert!(stranger
        .open_trips_for_discord(DiscordUserId::new(8))
        .await
        .unwrap()
        .is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_console_port_runs_the_same_confirmations() {
    let h = harness().await;
    let t = trip(&h).await;
    let console: Arc<dyn TripConsole> = h.service.clone();
    let t = console.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    let line = t.lines[0].id.clone();
    let once = console
        .collect(&ws(WS), &line, 0, 40, Channel::Discord)
        .await
        .unwrap();
    let twice = console
        .collect(&ws(WS), &line, 0, 40, Channel::Web)
        .await
        .unwrap();
    assert_eq!(once.version, twice.version);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn suggestions_do_not_deduct_stock_already_reserved_by_the_trip() {
    let h = harness().await;
    let t = trip(&h).await;
    let t = h.service.allocate(&ws(WS), &t.id, t.version).await.unwrap();
    h.stock.0.lock().unwrap().lines = vec![stock_line(group(HOME, TRITANIUM), 60)];
    let found = h.service.suggestions(&ws(WS), &t.id).await.unwrap();
    assert_eq!((found[0].available, found[0].fits), (60, Some(60)));
}
