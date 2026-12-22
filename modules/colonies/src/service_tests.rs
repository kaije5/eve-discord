//! Console behaviour: labeled forecasts, bounded proposals and one movement per pickup.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    Basis, CollectedMovements, ColoniesConsole, ColonyError, ColonyFlag, ExpectedProduction,
    ManualClock, PickupState, Quantity, TypeId,
};

use crate::testkit::{
    at, character, layout, test_db, ws, TestDb, HOUR, NOW, ORE, OTHER_WS, PLANET, WS,
};
use crate::{ColoniesService, ColoniesStore, SchematicBook};

struct Rig {
    t: TestDb,
    service: Arc<ColoniesService>,
}

async fn rig(enabled: bool) -> Rig {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    let service = Arc::new(ColoniesService::new(
        store,
        Arc::new(SchematicBook::default()),
        Arc::new(ManualClock::new(NOW)),
        enabled,
        Duration::from_secs(6 * 3_600),
    ));
    Rig { t, service }
}

impl Rig {
    /// Extractor ends in 3 h with 100 per 30 min cycle (600 assumed); storage holds 300 observed.
    async fn colony(&self) {
        ColoniesStore::new(self.t.db.clone())
            .commit_layouts(
                &ws(WS),
                character(),
                &[layout(PLANET, Some(at(3 * HOUR)))],
                at(0),
                at(0),
            )
            .await
            .unwrap();
    }

    async fn propose(&self, quantity: u64) -> Result<kernel::PickupView, ColonyError> {
        self.service
            .propose_pickup(&ws(WS), character(), PLANET, TypeId::new(ORE), quantity)
            .await
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn overview_labels_every_forecast_assumed() {
    let r = rig(true).await;
    r.colony().await;
    let overview = r.service.overview(&ws(WS)).await.unwrap();
    let colony = &overview.colonies[0];
    assert_eq!(colony.expected.len(), 1);
    assert_eq!(colony.expected[0].quantity, Quantity::assumed(600));
    assert!(colony
        .expected
        .iter()
        .all(|e| e.quantity.basis == Basis::Assumed));
    // Observed contents stay observed and are not mixed into the forecast.
    assert_eq!(colony.pins[1].contents, Some(vec![(TypeId::new(ORE), 300)]));
    let all = r.service.expected(&ws(WS)).await.unwrap();
    assert_eq!(all.len(), 1);
    assert_eq!(all[0].quantity.basis, Basis::Assumed);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn uncertain_storage_is_flagged_and_not_counted_as_observed() {
    let r = rig(true).await;
    let mut l = layout(PLANET, Some(at(3 * HOUR)));
    l.pins[1].contents = None;
    ColoniesStore::new(r.t.db.clone())
        .commit_layouts(&ws(WS), character(), &[l], at(0), at(0))
        .await
        .unwrap();
    let colony = &r.service.overview(&ws(WS)).await.unwrap().colonies[0];
    assert!(colony.flags.contains(&ColonyFlag::StorageUncertain));
    assert_eq!(colony.pins[1].contents, None);
    // Nothing observed: only the assumed forecast can bound a proposal, and it is labeled so.
    assert_eq!(
        r.propose(600).await.unwrap().proposed,
        Quantity::assumed(600)
    );
    assert_eq!(r.propose(601).await, Err(ColonyError::Invalid));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn proposal_is_bounded_by_observed_plus_forecast() {
    let r = rig(true).await;
    r.colony().await;
    assert_eq!(r.propose(0).await, Err(ColonyError::Invalid));
    assert_eq!(r.propose(901).await, Err(ColonyError::Invalid));
    assert_eq!(
        r.propose(300).await.unwrap().proposed,
        Quantity::observed(300)
    );
    assert_eq!(
        r.propose(900).await.unwrap().proposed,
        Quantity::assumed(900)
    );
    let wrong_type = r
        .service
        .propose_pickup(&ws(WS), character(), PLANET, TypeId::new(1), 1)
        .await;
    assert_eq!(wrong_type, Err(ColonyError::Invalid));
    let wrong_planet = r
        .service
        .propose_pickup(&ws(WS), character(), PLANET + 1, TypeId::new(ORE), 1)
        .await;
    assert_eq!(wrong_planet, Err(ColonyError::NotFound));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn proposal_is_not_a_collected_movement_until_confirmed() {
    let r = rig(true).await;
    r.colony().await;
    let p = r.propose(300).await.unwrap();
    assert_eq!(p.state, PickupState::Proposed);
    assert!(r.service.collected(&ws(WS)).await.unwrap().is_empty());
    r.service
        .confirm_pickup(&ws(WS), &p.pickup_id, 280, "k1")
        .await
        .unwrap();
    let moved = r.service.collected(&ws(WS)).await.unwrap();
    assert_eq!(moved.len(), 1);
    assert_eq!(moved[0].quantity, 280);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn repeated_confirmation_is_one_movement() {
    let r = rig(true).await;
    r.colony().await;
    let p = r.propose(300).await.unwrap();
    let first = r
        .service
        .confirm_pickup(&ws(WS), &p.pickup_id, 280, "k1")
        .await
        .unwrap();
    let again = r
        .service
        .confirm_pickup(&ws(WS), &p.pickup_id, 280, "k1")
        .await
        .unwrap();
    assert_eq!(first, again);
    assert_eq!(first.state, PickupState::Confirmed);
    assert_eq!(first.collected, Some(280));
    // A different confirmation of a confirmed pickup is refused, not added.
    assert_eq!(
        r.service
            .confirm_pickup(&ws(WS), &p.pickup_id, 280, "k2")
            .await,
        Err(ColonyError::WrongState)
    );
    // The same key with another quantity is a conflicting request.
    assert_eq!(
        r.service
            .confirm_pickup(&ws(WS), &p.pickup_id, 100, "k1")
            .await,
        Err(ColonyError::Conflict)
    );
    assert_eq!(r.service.collected(&ws(WS)).await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_key_cannot_confirm_two_pickups() {
    let r = rig(true).await;
    r.colony().await;
    let a = r.propose(100).await.unwrap();
    let b = r.propose(100).await.unwrap();
    r.service
        .confirm_pickup(&ws(WS), &a.pickup_id, 100, "same")
        .await
        .unwrap();
    assert_eq!(
        r.service
            .confirm_pickup(&ws(WS), &b.pickup_id, 100, "same")
            .await,
        Err(ColonyError::Conflict)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_confirmations_have_one_effect() {
    let r = rig(true).await;
    r.colony().await;
    let p = r.propose(300).await.unwrap();
    let go = |key: &'static str| {
        let s = r.service.clone();
        let id = p.pickup_id.clone();
        tokio::spawn(async move { s.confirm_pickup(&ws(WS), &id, 300, key).await })
    };
    // Same key twice: both succeed with one movement.
    let (a, b) = (go("k"), go("k"));
    let (a, b) = (a.await.unwrap(), b.await.unwrap());
    assert!(a.is_ok() && b.is_ok());
    assert_eq!(r.service.collected(&ws(WS)).await.unwrap().len(), 1);
    // Different keys on a fresh pickup: exactly one wins.
    let q = r.propose(300).await.unwrap();
    let go2 = |key: &'static str| {
        let s = r.service.clone();
        let id = q.pickup_id.clone();
        tokio::spawn(async move { s.confirm_pickup(&ws(WS), &id, 300, key).await })
    };
    let (a, b) = (go2("x"), go2("y"));
    let results = [a.await.unwrap(), b.await.unwrap()];
    assert_eq!(
        results.iter().filter(|r| r.is_ok()).count(),
        1,
        "{results:?}"
    );
    assert_eq!(r.service.collected(&ws(WS)).await.unwrap().len(), 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_cannot_see_or_confirm() {
    let r = rig(true).await;
    r.colony().await;
    let p = r.propose(300).await.unwrap();
    assert_eq!(
        r.service
            .confirm_pickup(&ws(OTHER_WS), &p.pickup_id, 300, "k")
            .await,
        Err(ColonyError::NotFound)
    );
    let theirs = r.service.overview(&ws(OTHER_WS)).await.unwrap();
    assert!(theirs.colonies.is_empty() && theirs.pickups.is_empty());
    assert!(r.service.collected(&ws(OTHER_WS)).await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn switched_off_service_refuses_changes_but_keeps_confirmed_pickups_readable() {
    let on = rig(true).await;
    on.colony().await;
    let p = on.propose(300).await.unwrap();
    on.service
        .confirm_pickup(&ws(WS), &p.pickup_id, 300, "k")
        .await
        .unwrap();
    let off = ColoniesService::new(
        ColoniesStore::new(on.t.db.clone()),
        Arc::new(SchematicBook::default()),
        Arc::new(ManualClock::new(NOW)),
        false,
        Duration::from_secs(3_600),
    );
    assert_eq!(
        off.propose_pickup(&ws(WS), character(), PLANET, TypeId::new(ORE), 1)
            .await,
        Err(ColonyError::Disabled)
    );
    assert_eq!(
        off.confirm_pickup(&ws(WS), &p.pickup_id, 1, "z").await,
        Err(ColonyError::Disabled)
    );
    assert_eq!(off.collected(&ws(WS)).await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_proposal_cannot_outlive_the_removal_of_its_character() {
    use kernel::CharacterRemovalListener;
    for _ in 0..10 {
        let r = rig(true).await;
        r.colony().await;
        let eraser = crate::ColoniesEraser::new(ColoniesStore::new(r.t.db.clone()));
        let w = ws(WS);
        let (proposal, removal) =
            tokio::join!(r.propose(10), eraser.character_removed(&w, character()));
        removal.unwrap();
        // Either order is fine, but no pickup of the removed character may remain.
        assert!(matches!(proposal, Ok(_) | Err(ColonyError::NotFound)));
        let left: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM colonies_pickups")
            .fetch_one(r.t.db.pool())
            .await
            .unwrap();
        assert_eq!(left, 0);
        assert_eq!(r.propose(10).await.unwrap_err(), ColonyError::NotFound);
    }
}
