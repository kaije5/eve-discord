//! `/eve-trips` and its buttons.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    Channel, DiscordUserId, EventKind, HoldSpec, Leg, NewLine, NewTrip, TripConsole, TripView,
    TypeId,
};

use crate::discord::{card, TripActions};
use crate::testkit::{
    group, harness, ws, FakeCatalog, FakeDiscord, FakeVolumes, Harness, HOME, OTHER_WS, TRITANIUM,
    WS,
};
use crate::{TripService, TripSettings, TripStore};

/// A service for `workspace` as Discord sees it, over the harness's database and stock.
fn actions_for(h: &Harness, workspace: Option<&str>) -> TripActions {
    let service = TripService::new(
        TripStore::new(h.db.db.clone()),
        h.inventory.clone(),
        Arc::new(FakeVolumes(Default::default())),
        Arc::new(FakeCatalog),
        h.stock.clone(),
        h.clock.clone(),
        TripSettings {
            exit_stale_after: Duration::from_secs(3600),
            dispatch_enabled: true,
        },
    )
    .with_discord(Arc::new(FakeDiscord(workspace.map(ws))));
    let console: Arc<dyn TripConsole> = Arc::new(service);
    TripActions::new(console, Arc::new(FakeDiscord(workspace.map(ws))))
}

fn user() -> DiscordUserId {
    DiscordUserId::new(7)
}

/// An allocated trip: 50 outbound, 100 to buy and bring back.
async fn trip(h: &Harness) -> TripView {
    let w = ws(WS);
    let t = h
        .service
        .create(
            &w,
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
            &w,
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
    let t = h
        .service
        .add_line(
            &w,
            &t.id,
            t.version,
            NewLine {
                leg: Leg::Outbound,
                hold_id: hold.clone(),
                type_id: TypeId::new(TRITANIUM),
                quantity: 50,
                source: Some(group(HOME, TRITANIUM)),
                requirement_ref: "manual".into(),
                value_limit_hundredths: None,
            },
        )
        .await
        .unwrap();
    let t = h
        .service
        .add_line(
            &w,
            &t.id,
            t.version,
            NewLine {
                leg: Leg::Return,
                hold_id: hold,
                type_id: TypeId::new(TRITANIUM),
                quantity: 100,
                source: None,
                requirement_ref: "build A".into(),
                value_limit_hundredths: None,
            },
        )
        .await
        .unwrap();
    h.service.allocate(&w, &t.id, t.version).await.unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_card_lists_what_is_outstanding_with_buttons_that_carry_the_totals_they_saw() {
    let h = harness().await;
    let t = trip(&h).await;
    let c = card(std::slice::from_ref(&t));
    assert!(
        c.text.contains("Jita run")
            && c.text.contains("Take 50 × Item 34")
            && c.text.contains("Buy 100 × Item 34 (build A)"),
        "{}",
        c.text
    );
    assert_eq!(c.buttons.len(), 2);
    let out = &t.lines[0].id;
    assert_eq!(c.buttons[0].0, format!("trip:c:{out}:0:50"));
    assert!(c
        .buttons
        .iter()
        .all(|(id, label)| id.len() <= 100 && label.chars().count() <= 80));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_empty_list_says_so_and_has_no_buttons() {
    let c = card(&[]);
    assert!(c.buttons.is_empty());
    assert!(c.text.contains("no trips"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn pressing_collect_then_deliver_changes_the_same_records_the_web_shows() {
    let h = harness().await;
    let t = trip(&h).await;
    let actions = actions_for(&h, Some(WS));
    let out = &t.lines[0].id;
    let text = actions.press(user(), &format!("trip:c:{out}:0:50")).await;
    assert!(text.contains("50 of 50"), "{text}");
    let web = h.service.get(&ws(WS), &t.id).await.unwrap();
    assert_eq!(web.lines[0].collected, 50);
    // The next card offers delivery of what is now in the hold.
    let next = actions.card_for(user()).await.unwrap();
    assert!(next
        .buttons
        .iter()
        .any(|(id, _)| id == &format!("trip:d:{out}:0:50")));
    let delivered = actions.press(user(), &format!("trip:d:{out}:0:50")).await;
    assert!(delivered.contains("50 of 50"), "{delivered}");
    assert_eq!(
        h.service.get(&ws(WS), &t.id).await.unwrap().lines[0].delivered,
        50
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn pressing_a_button_twice_or_after_the_web_did_it_counts_once() {
    let h = harness().await;
    let t = trip(&h).await;
    let actions = actions_for(&h, Some(WS));
    let back = t.lines[1].id.clone();
    h.service
        .collect(&ws(WS), &back, 0, 100, Channel::Web)
        .await
        .unwrap();
    let id = format!("trip:d:{back}:0:100");
    let first = actions.press(user(), &id).await;
    let second = actions.press(user(), &id).await;
    assert_eq!(first, second, "a repeat reads the same");
    let after = h.service.get(&ws(WS), &t.id).await.unwrap();
    assert_eq!(after.lines[1].delivered, 100);
    assert_eq!(
        after
            .history
            .iter()
            .filter(|e| e.kind == EventKind::Delivered)
            .count(),
        1
    );
    // The same step done on the web first, then the Discord button.
    let out = t.lines[0].id.clone();
    h.service
        .collect(&ws(WS), &out, 0, 50, Channel::Web)
        .await
        .unwrap();
    let late = actions.press(user(), &format!("trip:c:{out}:0:50")).await;
    assert!(late.contains("50 of 50"), "{late}");
    let after = h.service.get(&ws(WS), &t.id).await.unwrap();
    assert_eq!(
        after
            .history
            .iter()
            .filter(|e| e.kind == EventKind::Collected && e.quantity == 50)
            .count(),
        1,
        "the outbound line was collected once, by the web"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_stale_button_asks_the_user_to_reload_and_changes_nothing() {
    let h = harness().await;
    let t = trip(&h).await;
    let actions = actions_for(&h, Some(WS));
    let back = t.lines[1].id.clone();
    h.service
        .collect(&ws(WS), &back, 0, 100, Channel::Web)
        .await
        .unwrap();
    h.service
        .deliver(&ws(WS), &back, 0, 60, Channel::Web)
        .await
        .unwrap();
    let text = actions.press(user(), &format!("trip:d:{back}:0:100")).await;
    assert!(text.contains("/eve-trips"), "{text}");
    assert_eq!(
        h.service.get(&ws(WS), &t.id).await.unwrap().lines[1].delivered,
        60
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_users_line_and_malformed_ids_answer_not_found_without_changing_anything() {
    let h = harness().await;
    let t = trip(&h).await;
    let back = t.lines[1].id.clone();
    let stranger = actions_for(&h, Some(OTHER_WS));
    let text = stranger
        .press(user(), &format!("trip:c:{back}:0:100"))
        .await;
    assert!(text.contains("not found"), "{text}");
    let nobody = actions_for(&h, None);
    assert!(nobody
        .press(user(), &format!("trip:c:{back}:0:100"))
        .await
        .contains("not found"));
    let owner = actions_for(&h, Some(WS));
    for bad in [
        "trip:c:short:0:1",
        "trip:x:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee:0:1",
        "trip:c",
        "market:c:1",
        &format!("trip:c:{back}:a:1"),
        &format!("trip:c:{back}:0:1:2"),
    ] {
        assert!(
            owner.press(user(), bad).await.contains("not found"),
            "{bad}"
        );
    }
    assert_eq!(
        h.service.get(&ws(WS), &t.id).await.unwrap().lines[1].collected,
        0
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_cancelled_trip_offers_delivery_of_held_goods_and_no_collection() {
    let h = harness().await;
    let t = trip(&h).await;
    let out = t.lines[0].id.clone();
    h.service
        .collect(&ws(WS), &out, 0, 50, Channel::Web)
        .await
        .unwrap();
    let t = h.service.get(&ws(WS), &t.id).await.unwrap();
    let t = h.service.cancel(&ws(WS), &t.id, t.version).await.unwrap();
    let c = card(&[t]);
    assert!(
        c.text.contains("Cancelled") && c.text.contains("still with you"),
        "{}",
        c.text
    );
    assert_eq!(c.buttons.len(), 1);
    assert!(c.buttons[0].0.starts_with("trip:d:"));
}

#[test]
fn the_command_is_named_as_specified_and_installable_for_users() {
    let commands = crate::discord::commands();
    assert_eq!(commands.len(), 1);
    assert_eq!(commands[0].name, "eve-trips");
    assert_eq!(commands[0].checks.len(), 1);
    assert!(commands[0].install_context.is_some());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn repeated_cargo_actions_have_distinct_references_and_matching_text() {
    let h = harness().await;
    let t = trip(&h).await;
    let mut second = t.clone();
    second.name = "Other trip".into();
    let rendered = card(&[t.clone(), second.clone()]);
    assert_ne!(rendered.buttons[0].1, rendered.buttons[2].1);

    second.lines = (0..100).flat_map(|_| t.lines.clone()).collect();
    let rendered = card(&[t, second]);
    assert!(rendered.text.ends_with("More lines are on the web.\n"));
    assert!(rendered.buttons.len() <= 25);
    for (_, label) in rendered.buttons {
        let reference = label.split_whitespace().next().unwrap();
        assert!(rendered.text.contains(reference));
    }
}
