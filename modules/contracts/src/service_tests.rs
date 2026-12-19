//! The console: validation, views, appraisal, reconciliation and market demand.

use kernel::{
    ManualItemRequest, ManualRequest, ManualStatus, MarketId, ObligationError, ObligationView,
    ObligationsConsole, RegionId, TypeId, UnixMillis,
};

use crate::testkit::*;
use crate::{Imported, ItemsState, Role, Side, Status};

fn request_courier() -> ManualRequest {
    ManualRequest {
        kind: "courier".into(),
        title: "  hand-off  ".into(),
        start_location_id: Some(JITA),
        end_location_id: Some(AMARR),
        isk_in: "1000000.50".into(),
        isk_out: "0".into(),
        collateral: "50000000".into(),
        volume_m3: Some("5000.5".into()),
        expires_at: Some(UnixMillis(NOW + 5 * DAY)),
        items: Vec::new(),
    }
}

fn request_exchange() -> ManualRequest {
    ManualRequest {
        kind: "item_exchange".into(),
        title: "private swap".into(),
        start_location_id: Some(JITA),
        end_location_id: None,
        isk_in: "0".into(),
        isk_out: "2000".into(),
        collateral: "0".into(),
        volume_m3: None,
        expires_at: Some(UnixMillis(NOW + 5 * DAY)),
        items: vec![
            ManualItemRequest {
                type_id: 34,
                quantity: 100,
                give: false,
            },
            ManualItemRequest {
                type_id: 35,
                quantity: 10,
                give: true,
            },
        ],
    }
}

async fn find(w: &World, id: &str) -> ObligationView {
    w.service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .into_iter()
        .find(|o| o.id == id)
        .unwrap()
}

async fn invalid(w: &World, request: ManualRequest) -> ObligationError {
    w.service.add_manual(&ws(WS), request).await.unwrap_err()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_manual_courier_is_stored_sealed_with_its_volume() {
    let w = world().await;
    let view = w
        .service
        .add_manual(&ws(WS), request_courier())
        .await
        .unwrap();
    assert_eq!(view.title, "hand-off");
    assert_eq!((view.isk_in, view.collateral), (100_000_050, 5_000_000_000));
    assert_eq!(view.volume_micro_m3, Some(5_000_500_000));
    assert_eq!(
        (view.items_state, view.phase, view.origin),
        ("sealed", "open", "manual")
    );
    assert!(view.items.is_empty() && view.appraisal.is_none());
    assert_eq!(
        view.start.unwrap().label.as_deref(),
        Some("Jita IV - Moon 4")
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn bad_manual_input_is_refused_with_a_safe_message() {
    let w = world().await;
    type Change = Box<dyn Fn(&mut ManualRequest)>;
    let cases: Vec<(&str, Change)> = vec![
        ("empty title", Box::new(|r| r.title = "   ".into())),
        ("long title", Box::new(|r| r.title = "x".repeat(81))),
        ("unknown kind", Box::new(|r| r.kind = "auction".into())),
        ("courier without volume", Box::new(|r| r.volume_m3 = None)),
        ("zero volume", Box::new(|r| r.volume_m3 = Some("0".into()))),
        ("negative isk", Box::new(|r| r.isk_in = "-5".into())),
        ("garbage isk", Box::new(|r| r.isk_out = "lots".into())),
        (
            "courier with items",
            Box::new(|r| {
                r.items = vec![ManualItemRequest {
                    type_id: 34,
                    quantity: 1,
                    give: true,
                }]
            }),
        ),
        (
            "deadline in the past",
            Box::new(|r| r.expires_at = Some(UnixMillis(NOW - 1))),
        ),
        ("zero location", Box::new(|r| r.start_location_id = Some(0))),
    ];
    for (name, change) in cases {
        let mut request = request_courier();
        change(&mut request);
        assert!(
            matches!(invalid(&w, request).await, ObligationError::Invalid(_)),
            "{name}"
        );
    }
    let mut exchange = request_exchange();
    exchange.items.clear();
    assert!(matches!(
        invalid(&w, exchange).await,
        ObligationError::Invalid(_)
    ));
    let mut unknown = request_exchange();
    unknown.items[0].type_id = 999_999;
    assert!(matches!(
        invalid(&w, unknown).await,
        ObligationError::Invalid(_)
    ));
    let mut zero = request_exchange();
    zero.items[0].quantity = 0;
    assert!(matches!(
        invalid(&w, zero).await,
        ObligationError::Invalid(_)
    ));
    let mut many = request_exchange();
    many.items = (0..101)
        .map(|_| ManualItemRequest {
            type_id: 34,
            quantity: 1,
            give: true,
        })
        .collect();
    assert!(matches!(
        invalid(&w, many).await,
        ObligationError::Invalid(_)
    ));
    assert!(w.store.list(&ws(WS)).await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_number_of_manual_entries_is_limited() {
    let w = world().await;
    for _ in 0..199 {
        w.service
            .add_manual(&ws(WS), request_courier())
            .await
            .unwrap();
    }
    let workspace = ws(WS);
    let (a, b) = tokio::join!(
        w.service.add_manual(&workspace, request_courier()),
        w.service.add_manual(&workspace, request_courier()),
    );
    let error = match (a, b) {
        (Ok(_), Err(error)) | (Err(error), Ok(_)) => error,
        results => panic!("expected exactly one successful insert: {results:?}"),
    };
    assert!(matches!(error, ObligationError::Invalid(_)));
    assert_eq!(w.store.list(&workspace).await.unwrap().len(), 200);
    // Another workspace is not affected.
    w.service
        .add_manual(&ws(OTHER_WS), request_courier())
        .await
        .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn items_given_use_asks_and_items_received_use_bids() {
    let w = world().await;
    w.depth
        .quotes
        .lock()
        .unwrap()
        .insert((JITA, 34), trit_quote(500, 400, 1_000));
    let mut quote = trit_quote(900, 800, 1_000);
    quote.observed_at = Some(UnixMillis(NOW - 1));
    w.depth.quotes.lock().unwrap().insert((JITA, 35), quote);
    let view = w
        .service
        .add_manual(&ws(WS), request_exchange())
        .await
        .unwrap();
    let appraisal = find(&w, &view.id).await.appraisal.unwrap();
    // Receive 100 Tritanium at the bid 400; give 10 Pyerite at the ask 900; I pay 2 000.
    assert_eq!(appraisal.receive_liquidation, 100 * 400);
    assert_eq!(appraisal.give_replacement, 10 * 900);
    assert_eq!(appraisal.net_estimate, Some(100 * 400 - 10 * 900 - 200_000));
    assert!(appraisal.complete);
    let names: Vec<_> = appraisal
        .lines
        .iter()
        .map(|l| l.type_name.clone())
        .collect();
    assert_eq!(
        names,
        vec![Some("Tritanium".into()), Some("Pyerite".into())]
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn missing_quotes_leave_the_estimate_empty_not_zero() {
    let w = world().await;
    w.depth
        .quotes
        .lock()
        .unwrap()
        .insert((JITA, 34), trit_quote(500, 400, 1_000));
    let view = w
        .service
        .add_manual(&ws(WS), request_exchange())
        .await
        .unwrap();
    let appraisal = find(&w, &view.id).await.appraisal.unwrap();
    assert!(!appraisal.complete);
    assert_eq!(appraisal.net_estimate, None);
    assert_eq!(appraisal.lines[1].status, "not_collected");
}

fn imported_acceptor_exchange() -> Imported {
    let mut c = exchange(7);
    c.role = Role::Acceptor;
    c.status = Status::InProgress;
    c.isk_in = 0;
    c.isk_out = 300_000;
    c.items = vec![item(34, 100, Side::Receive), item(35, 5, Side::Give)];
    c.accepted_at = Some(UnixMillis(NOW - 1_000));
    c.acceptor_id = CHARACTER;
    c
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_same_goods_are_valued_the_other_way_for_the_other_party() {
    let w = world().await;
    w.depth
        .quotes
        .lock()
        .unwrap()
        .insert((JITA, 34), trit_quote(500, 400, 1_000));
    w.depth
        .quotes
        .lock()
        .unwrap()
        .insert((JITA, 35), trit_quote(900, 800, 1_000));
    let mut issuer = exchange(7);
    issuer.items = vec![item(34, 100, Side::Give)];
    w.store
        .commit_sync(&commit(NOW, vec![issuer]))
        .await
        .unwrap();
    let mut other = commit(NOW, vec![exchange(8)]);
    other.contracts[0].role = Role::Acceptor;
    other.contracts[0].items = vec![item(34, 100, Side::Receive)];
    other.character = kernel::EveCharacterId::new(OTHER_CHARACTER);
    w.store.commit_sync(&other).await.unwrap();
    let all = w.service.overview(&ws(WS)).await.unwrap().obligations;
    let gives = all.iter().find(|o| o.role == Some("issuer")).unwrap();
    let gets = all.iter().find(|o| o.role == Some("acceptor")).unwrap();
    assert_eq!(
        gives.appraisal.as_ref().unwrap().give_replacement,
        100 * 500
    );
    assert_eq!(
        gets.appraisal.as_ref().unwrap().receive_liquidation,
        100 * 400
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn partial_depth_is_labelled_and_never_completed() {
    let w = world().await;
    w.depth
        .quotes
        .lock()
        .unwrap()
        .insert((JITA, 34), trit_quote(500, 400, 30));
    w.depth
        .quotes
        .lock()
        .unwrap()
        .insert((JITA, 35), trit_quote(900, 800, 1_000));
    w.store
        .commit_sync(&commit(NOW, vec![imported_acceptor_exchange()]))
        .await
        .unwrap();
    let view = w
        .service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .remove(0);
    let appraisal = view.appraisal.unwrap();
    assert!(!appraisal.complete && appraisal.net_estimate.is_none());
    let line = &appraisal.lines[0];
    assert_eq!(
        (line.status, line.priced_quantity, line.quantity),
        ("partial", 30, 100)
    );
    assert_eq!(appraisal.receive_liquidation, 30 * 400);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn split_stacks_share_the_same_market_depth() {
    let w = world().await;
    w.depth
        .quotes
        .lock()
        .unwrap()
        .insert((JITA, 34), trit_quote(500, 400, 30));
    let mut exchange = imported_acceptor_exchange();
    exchange.items = vec![item(34, 20, Side::Receive), item(34, 20, Side::Receive)];
    w.store
        .commit_sync(&commit(NOW, vec![exchange]))
        .await
        .unwrap();

    let view = w
        .service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .remove(0);
    let appraisal = view.appraisal.unwrap();
    assert_eq!(appraisal.net_estimate, None);
    assert_eq!(appraisal.receive_liquidation, 30 * 400);
    assert_eq!(appraisal.lines.len(), 1);
    let line = &appraisal.lines[0];
    assert_eq!(
        (line.status, line.priced_quantity, line.quantity),
        ("partial", 30, 40)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn hidden_items_and_sealed_couriers_are_never_appraised() {
    let w = world().await;
    let mut hidden = exchange(1);
    hidden.items_state = ItemsState::Hidden;
    hidden.items.clear();
    w.store
        .commit_sync(&commit(NOW, vec![hidden, courier(2)]))
        .await
        .unwrap();
    let all = w.service.overview(&ws(WS)).await.unwrap().obligations;
    let hidden = all
        .iter()
        .find(|o| o.contract_id.as_deref() == Some("1"))
        .unwrap();
    assert_eq!(
        (hidden.appraisal.is_none(), hidden.appraisal_note),
        (true, Some("hidden"))
    );
    let sealed = all
        .iter()
        .find(|o| o.contract_id.as_deref() == Some("2"))
        .unwrap();
    assert_eq!(
        (sealed.appraisal.is_none(), sealed.appraisal_note),
        (true, Some("sealed"))
    );
    assert_eq!(sealed.volume_micro_m3, Some(12_500_000_000));
    assert!(sealed.items.is_empty());
    assert_eq!(*w.depth.calls.lock().unwrap(), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_outstanding_contract_past_its_expiry_is_expired_and_not_appraised() {
    let w = world().await;
    let mut late = exchange(1);
    late.expires_at = UnixMillis(NOW - DAY);
    w.store.commit_sync(&commit(NOW, vec![late])).await.unwrap();
    let view = w
        .service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .remove(0);
    assert_eq!(view.phase, "expired");
    assert_eq!(
        (view.appraisal.is_none(), view.appraisal_note),
        (true, Some("not_open"))
    );
    // Time moves: the clock decides, not the stored status.
    let fresh = w
        .service
        .add_manual(&ws(WS), request_exchange())
        .await
        .unwrap();
    assert_eq!(find(&w, &fresh.id).await.phase, "open");
    w.clock.set(UnixMillis(NOW + 6 * DAY));
    assert_eq!(find(&w, &fresh.id).await.phase, "expired");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn only_accepted_couriers_and_open_manual_ones_commit_volume() {
    let w = world().await;
    let mut accepted = courier(1);
    accepted.status = Status::InProgress;
    accepted.role = Role::Acceptor;
    accepted.accepted_at = Some(UnixMillis(NOW - 1_000));
    accepted.acceptor_id = CHARACTER;
    // An offer not yet accepted does not commit anything.
    w.store
        .commit_sync(&commit(NOW, vec![accepted, courier(2)]))
        .await
        .unwrap();
    w.service
        .add_manual(&ws(WS), request_courier())
        .await
        .unwrap();
    let overview = w.service.overview(&ws(WS)).await.unwrap();
    assert_eq!(
        overview.committed_volume_micro_m3,
        12_500_000_000 + 5_000_500_000
    );
}

async fn reconciliation(w: &World) -> &'static str {
    w.service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .remove(0)
        .reconciliation
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_settled_contract_waits_for_an_asset_refresh_that_postdates_it() {
    let w = world().await;
    let mut done = imported_acceptor_exchange();
    done.status = Status::Finished;
    done.completed_at = Some(UnixMillis(NOW - 10_000));
    w.store.commit_sync(&commit(NOW, vec![done])).await.unwrap();
    // No asset data at all.
    assert_eq!(reconciliation(&w).await, "no_asset_data");
    // Assets observed before the completion: stale, so wait.
    w.assets
        .latest
        .lock()
        .unwrap()
        .insert(CHARACTER, UnixMillis(NOW - 20_000));
    assert_eq!(reconciliation(&w).await, "awaiting_assets");
    // A refresh after the completion: ready for the player's review.
    w.assets
        .latest
        .lock()
        .unwrap()
        .insert(CHARACTER, UnixMillis(NOW - 5_000));
    assert_eq!(reconciliation(&w).await, "needs_review");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn acknowledging_needs_the_version_the_player_saw_and_changes_no_stock() {
    let w = world().await;
    let mut done = imported_acceptor_exchange();
    done.status = Status::Finished;
    done.completed_at = Some(UnixMillis(NOW - 10_000));
    w.store
        .commit_sync(&commit(NOW, vec![done.clone()]))
        .await
        .unwrap();
    w.assets
        .latest
        .lock()
        .unwrap()
        .insert(CHARACTER, UnixMillis(NOW));
    let view = w
        .service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .remove(0);
    assert_eq!(
        w.service
            .acknowledge(&ws(WS), &view.id, view.version + 1)
            .await,
        Err(ObligationError::Conflict)
    );
    w.service
        .acknowledge(&ws(WS), &view.id, view.version)
        .await
        .unwrap();
    assert_eq!(find(&w, &view.id).await.reconciliation, "acknowledged");
    // Doing it twice is harmless.
    w.service
        .acknowledge(&ws(WS), &view.id, view.version)
        .await
        .unwrap();
    // If ESI later changes the contract, the old acknowledgement no longer counts.
    done.title = "changed".into();
    w.store
        .commit_sync(&commit(NOW + 1, vec![done]))
        .await
        .unwrap();
    assert_eq!(find(&w, &view.id).await.reconciliation, "needs_review");
    // Another workspace cannot acknowledge it, and an open contract needs no review.
    assert_eq!(
        w.service.acknowledge(&ws(OTHER_WS), &view.id, 1).await,
        Err(ObligationError::NotFound)
    );
    let open = w
        .service
        .add_manual(&ws(WS), request_courier())
        .await
        .unwrap();
    assert!(matches!(
        w.service.acknowledge(&ws(WS), &open.id, open.version).await,
        Err(ObligationError::Invalid(_))
    ));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn manual_status_changes_are_guarded_by_version_and_workspace() {
    let w = world().await;
    let view = w
        .service
        .add_manual(&ws(WS), request_courier())
        .await
        .unwrap();
    assert_eq!(
        w.service
            .set_manual_status(&ws(WS), &view.id, ManualStatus::Done, 9)
            .await,
        Err(ObligationError::Conflict)
    );
    assert_eq!(
        w.service
            .set_manual_status(&ws(OTHER_WS), &view.id, ManualStatus::Done, 1)
            .await,
        Err(ObligationError::NotFound)
    );
    w.service
        .set_manual_status(&ws(WS), &view.id, ManualStatus::Done, 1)
        .await
        .unwrap();
    let after = find(&w, &view.id).await;
    assert_eq!(
        (after.phase, after.version, after.deadline_at),
        ("settled", 2, None)
    );
    // Reopening gives it its deadline back.
    w.service
        .set_manual_status(&ws(WS), &view.id, ManualStatus::Open, 2)
        .await
        .unwrap();
    assert_eq!(
        find(&w, &view.id).await.deadline_at,
        Some(UnixMillis(NOW + 5 * DAY))
    );
    assert_eq!(
        w.service.delete_manual(&ws(WS), &view.id, 1).await,
        Err(ObligationError::Conflict)
    );
    w.service.delete_manual(&ws(WS), &view.id, 3).await.unwrap();
    assert!(w
        .service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn imported_obligations_cannot_be_edited_or_deleted_by_hand() {
    let w = world().await;
    w.store
        .commit_sync(&commit(NOW, vec![courier(1)]))
        .await
        .unwrap();
    let view = w
        .service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .remove(0);
    assert_eq!(
        w.service
            .set_manual_status(&ws(WS), &view.id, ManualStatus::Done, view.version)
            .await,
        Err(ObligationError::NotFound)
    );
    assert_eq!(
        w.service
            .delete_manual(&ws(WS), &view.id, view.version)
            .await,
        Err(ObligationError::NotFound)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn requested_items_show_what_stock_could_hand_over() {
    let w = world().await;
    w.stock
        .available
        .lock()
        .unwrap()
        .insert((CHARACTER, JITA, 35), 3);
    w.store
        .commit_sync(&commit(NOW, vec![imported_acceptor_exchange()]))
        .await
        .unwrap();
    let view = w
        .service
        .overview(&ws(WS))
        .await
        .unwrap()
        .obligations
        .remove(0);
    assert_eq!(view.stock.len(), 1);
    assert_eq!(
        (
            view.stock[0].type_id,
            view.stock[0].needed,
            view.stock[0].available
        ),
        (35, 5, Some(3))
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn open_item_exchanges_hold_their_markets_and_closing_releases_them() {
    let w = world().await;
    let view = w
        .service
        .add_manual(&ws(WS), request_exchange())
        .await
        .unwrap();
    let prefix = format!("contracts:{WS}:");
    let holds = w
        .demand
        .holds
        .lock()
        .unwrap()
        .get(&prefix)
        .cloned()
        .unwrap();
    let markets: Vec<MarketId> = holds.iter().map(|(_, m)| *m).collect();
    let forge = RegionId::new(10_000_002);
    assert_eq!(markets.len(), 2);
    assert!(markets.contains(&MarketId {
        region: forge,
        type_id: TypeId::new(34)
    }));
    assert!(holds.iter().all(|(key, _)| key.starts_with(&prefix)));
    w.service
        .set_manual_status(&ws(WS), &view.id, ManualStatus::Cancelled, 1)
        .await
        .unwrap();
    assert!(w
        .demand
        .holds
        .lock()
        .unwrap()
        .get(&prefix)
        .unwrap()
        .is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn deleting_the_workspace_data_releases_the_holds() {
    let w = world().await;
    w.service
        .add_manual(&ws(WS), request_exchange())
        .await
        .unwrap();
    let eraser = crate::ContractsEraser::new(
        w.store.clone(),
        w.demand.clone(),
        std::sync::Arc::new(FakeCatalog),
        w.clock.clone(),
    );
    use kernel::WorkspaceDataEraser;
    assert!(eraser.erase_workspace(&ws(WS)).await.unwrap() >= 1);
    assert!(w
        .demand
        .holds
        .lock()
        .unwrap()
        .get(&format!("contracts:{WS}:"))
        .unwrap()
        .is_empty());
    assert_eq!(eraser.erase_workspace(&ws(WS)).await.unwrap(), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_sees_none_of_it() {
    let w = world().await;
    w.service
        .add_manual(&ws(WS), request_exchange())
        .await
        .unwrap();
    w.store
        .commit_sync(&commit(NOW, vec![courier(1)]))
        .await
        .unwrap();
    let other = w.service.overview(&ws(OTHER_WS)).await.unwrap();
    assert!(other.obligations.is_empty() && other.sources.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn demand_repair_retries_publication_and_releases_expired_or_deleted_exchanges() {
    use std::sync::{atomic::Ordering, Arc};
    let w = world().await;
    let workspace = ws(WS);
    let prefix = format!("contracts:{WS}:");
    let publisher = crate::DemandPublisher::new(
        w.store.clone(),
        w.demand.clone(),
        Arc::new(FakeCatalog),
        w.clock.clone(),
    );
    let mut request = request_exchange();
    request.expires_at = Some(UnixMillis(NOW + DAY));
    w.demand.unavailable.store(true, Ordering::SeqCst);
    w.service.add_manual(&workspace, request).await.unwrap();
    assert!(!w.demand.holds.lock().unwrap().contains_key(&prefix));
    assert!(publisher.repair_all().await.is_err());
    w.demand.unavailable.store(false, Ordering::SeqCst);
    publisher.repair_all().await.unwrap();
    assert!(!w.demand.holds.lock().unwrap()[&prefix].is_empty());

    w.clock.set(UnixMillis(NOW + 2 * DAY));
    publisher.repair_all().await.unwrap();
    assert!(w.demand.holds.lock().unwrap()[&prefix].is_empty());

    let mut request = request_exchange();
    request.expires_at = None;
    let created = w.service.add_manual(&workspace, request).await.unwrap();
    assert!(!w.demand.holds.lock().unwrap()[&prefix].is_empty());
    let expired = w
        .store
        .list(&workspace)
        .await
        .unwrap()
        .into_iter()
        .find(|obligation| obligation.id != created.id)
        .unwrap();
    w.service
        .delete_manual(&workspace, &expired.id, expired.version)
        .await
        .unwrap();
    w.demand.unavailable.store(true, Ordering::SeqCst);
    w.service
        .delete_manual(&workspace, &created.id, created.version)
        .await
        .unwrap();
    w.demand.unavailable.store(false, Ordering::SeqCst);
    publisher.repair_all().await.unwrap();
    assert!(w.demand.holds.lock().unwrap()[&prefix].is_empty());
}
