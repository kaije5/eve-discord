//! Store tests against a disposable PostgreSQL database (`TEST_POSTGRES_URL`).

use crate::store::ColoniesStore;
use crate::testkit::{at, character, layout, test_db, ws, CHARACTER, HOUR, OTHER_WS, PLANET, WS};

async fn reminders(store: &ColoniesStore, w: &str) -> Vec<(u64, i64, i64, String)> {
    let rows: Vec<(i64, i64, i64, String)> = sqlx::query_as(
        "SELECT pin_id, expiry_at, lead_secs, state FROM colonies_reminders
         WHERE workspace_id = $1 ORDER BY expiry_at, lead_secs",
    )
    .bind(w)
    .fetch_all(store.db().pool())
    .await
    .unwrap();
    rows.into_iter()
        .map(|(p, e, l, s)| (u64::try_from(p).unwrap(), e, l, s))
        .collect()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn commit_replaces_the_layout_atomically() {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    let w = ws(WS);
    store
        .commit_layouts(
            &w,
            character(),
            &[layout(PLANET, Some(at(30 * HOUR)))],
            at(0),
            at(0),
        )
        .await
        .unwrap();
    let mut smaller = layout(PLANET, Some(at(30 * HOUR)));
    smaller.pins.truncate(1);
    smaller.routes.clear();
    store
        .commit_layouts(&w, character(), &[smaller.clone()], at(1000), at(1000))
        .await
        .unwrap();
    let got = store.layouts(&w).await.unwrap();
    assert_eq!(got.len(), 1);
    assert_eq!(got[0].layout, smaller);
    assert_eq!(got[0].observed_at, at(1000));
    // Contents of the dropped pins are gone too.
    let rows: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM colonies_pin_contents")
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    assert_eq!(rows, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn layout_round_trips_with_unobserved_and_empty_contents() {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    let w = ws(WS);
    let l = layout(PLANET, Some(at(30 * HOUR)));
    store
        .commit_layouts(&w, character(), std::slice::from_ref(&l), at(0), at(0))
        .await
        .unwrap();
    let got = store.layouts(&w).await.unwrap();
    // Pin 1: no contents key (unobserved); pin 3: an empty list (observed empty).
    assert_eq!(got[0].layout, l);
    assert_eq!(got[0].layout.pins[0].contents, None);
    assert_eq!(got[0].layout.pins[2].contents, Some(vec![]));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn replaying_a_layout_creates_no_second_reminder() {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    let w = ws(WS);
    for _ in 0..3 {
        store
            .commit_layouts(
                &w,
                character(),
                &[layout(PLANET, Some(at(30 * HOUR)))],
                at(0),
                at(0),
            )
            .await
            .unwrap();
    }
    let rows = reminders(&store, WS).await;
    assert_eq!(rows.len(), 2, "one per lead (24 h and 2 h): {rows:?}");
    assert!(rows.iter().all(|r| r.3 == "pending"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn restarted_extractor_closes_old_reminders_unsent() {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    let w = ws(WS);
    let first = at(30 * HOUR);
    let second = at(60 * HOUR);
    store
        .commit_layouts(
            &w,
            character(),
            &[layout(PLANET, Some(first))],
            at(0),
            at(0),
        )
        .await
        .unwrap();
    // The pilot restarts the extractor: a new expiry.
    store
        .commit_layouts(
            &w,
            character(),
            &[layout(PLANET, Some(second))],
            at(HOUR),
            at(HOUR),
        )
        .await
        .unwrap();
    let rows = reminders(&store, WS).await;
    let state_of = |expiry: i64| -> Vec<&str> {
        rows.iter()
            .filter(|r| r.1 == expiry)
            .map(|r| r.3.as_str())
            .collect()
    };
    assert_eq!(state_of(first.as_i64()), vec!["closed", "closed"]);
    assert_eq!(state_of(second.as_i64()), vec!["pending", "pending"]);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn expired_extractor_gets_no_reminder() {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    store
        .commit_layouts(
            &ws(WS),
            character(),
            &[layout(PLANET, Some(at(-1)))],
            at(0),
            at(0),
        )
        .await
        .unwrap();
    assert!(reminders(&store, WS).await.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_workspace_sees_only_its_own_colonies() {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    store
        .commit_layouts(&ws(WS), character(), &[layout(PLANET, None)], at(0), at(0))
        .await
        .unwrap();
    assert!(store.layouts(&ws(OTHER_WS)).await.unwrap().is_empty());
    assert_eq!(store.layouts(&ws(WS)).await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_empty_complete_read_clears_the_colonies_and_closes_reminders() {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    let w = ws(WS);
    store
        .commit_layouts(
            &w,
            character(),
            &[layout(PLANET, Some(at(30 * HOUR)))],
            at(0),
            at(0),
        )
        .await
        .unwrap();
    store
        .commit_layouts(&w, character(), &[], at(HOUR), at(HOUR))
        .await
        .unwrap();
    assert!(store.layouts(&w).await.unwrap().is_empty());
    assert!(reminders(&store, WS).await.iter().all(|r| r.3 == "closed"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn purge_removes_layouts_and_reminders_but_not_pickups() {
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    let w = ws(WS);
    store
        .commit_layouts(
            &w,
            character(),
            &[layout(PLANET, Some(at(30 * HOUR)))],
            at(0),
            at(0),
        )
        .await
        .unwrap();
    sqlx::query(
        "INSERT INTO colonies_pickups (pickup_id, workspace_id, character_id, planet_id, type_id,
             proposed_amount, proposed_basis, state, collected, confirm_key, proposed_at, confirmed_at)
         VALUES ('11111111111111111111111111111111', $1, $2, $3, 2268, 100, 'assumed',
                 'confirmed', 100, 'k', 0, 1)",
    )
    .bind(WS)
    .bind(i64::try_from(CHARACTER).unwrap())
    .bind(i64::try_from(PLANET).unwrap())
    .execute(t.db.pool())
    .await
    .unwrap();
    store.purge_character(&w, character()).await.unwrap();
    assert!(store.layouts(&w).await.unwrap().is_empty());
    assert!(reminders(&store, WS).await.is_empty());
    let pickups: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM colonies_pickups")
        .fetch_one(t.db.pool())
        .await
        .unwrap();
    assert_eq!(pickups, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_read_never_mixes_two_observations() {
    use crate::testkit::ORE;
    use kernel::TypeId;
    let t = test_db().await;
    let store = ColoniesStore::new(t.db.clone());
    let w = ws(WS);
    // Observation A has a storage pin holding 300 ore; observation B has no storage pin at all.
    let with_storage = layout(PLANET, Some(at(30 * HOUR)));
    let mut without_storage = with_storage.clone();
    without_storage.pins.retain(|p| p.pin_id != 2);
    store
        .commit_layouts(
            &w,
            character(),
            std::slice::from_ref(&with_storage),
            at(0),
            at(0),
        )
        .await
        .unwrap();
    let writer = {
        let store = store.clone();
        let w = w.clone();
        tokio::spawn(async move {
            for i in 0..60 {
                let l = if i % 2 == 0 {
                    &without_storage
                } else {
                    &with_storage
                };
                store
                    .commit_layouts(&w, character(), std::slice::from_ref(l), at(i), at(0))
                    .await
                    .unwrap();
            }
        })
    };
    for _ in 0..120 {
        for stored in store.layouts(&w).await.unwrap() {
            if let Some(pin) = stored.layout.pins.iter().find(|p| p.pin_id == 2) {
                // Never "observed empty" for a pin ESI reported with contents.
                assert_eq!(pin.contents, Some(vec![(TypeId::new(ORE), 300)]));
            }
        }
    }
    writer.await.unwrap();
}
