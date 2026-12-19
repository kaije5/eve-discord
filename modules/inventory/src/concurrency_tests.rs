//! Real concurrent PostgreSQL tests of the reservation guarantees (ADR 0033). Every contender
//! runs on its own pool (`TestDb::another`), so the requests are separate sessions, as separate
//! processes would be. Nothing sleeps: contenders are released together by a barrier.

use std::sync::Arc;

use kernel::{
    EveCharacterId, GroupKey, InventoryReservations, ManualClock, ReservationError,
    ReservationState, ReserveRequest, StockSource, TypeId, UnixMillis,
};
use tokio::sync::Barrier;

use crate::testkit::{character, group, test_db, ws, TestDb, CHARACTER, JITA, WS};
use crate::{InventoryStore, ReservationService, SnapshotCommit};

const CONTENDERS: usize = 16;

fn key() -> GroupKey {
    GroupKey {
        source: StockSource::Character(EveCharacterId::new(CHARACTER)),
        location_id: JITA,
        type_id: TypeId::new(34),
    }
}

fn req(idempotency_key: &str, quantity: u64) -> ReserveRequest {
    ReserveRequest {
        idempotency_key: idempotency_key.to_owned(),
        owner_ref: "trip-1".to_owned(),
        group: key(),
        quantity,
    }
}

fn snapshot(eligible: u64, at: i64) -> SnapshotCommit {
    SnapshotCommit {
        workspace: ws(WS),
        character: character(),
        observed_at: None,
        now: UnixMillis(at),
        skipped_invalid: 0,
        groups: vec![group(JITA, 34, eligible)],
    }
}

/// A service on a pool of its own, so each contender is a separate set of sessions.
async fn service(
    t: &TestDb,
    clock: &Arc<ManualClock>,
) -> (InventoryStore, Arc<ReservationService>) {
    let store = InventoryStore::new(t.another().await);
    let svc = Arc::new(ReservationService::new(store.clone(), clock.clone(), true));
    (store, svc)
}

async fn active_units(t: &TestDb) -> i64 {
    sqlx::query_scalar(
        "SELECT COALESCE(SUM(quantity), 0)::BIGINT FROM inventory_reservations WHERE state = 'active'",
    )
    .fetch_one(t.db.pool())
    .await
    .unwrap()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_last_units_go_to_exactly_the_requests_that_fit() {
    let t = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
    let (seed, _) = service(&t, &clock).await;
    seed.commit_snapshot(&snapshot(5, 5_000)).await.unwrap();

    // No reservation exists yet for this group: the guarantee cannot rest on a reservation row.
    let barrier = Arc::new(Barrier::new(CONTENDERS));
    let mut tasks = Vec::new();
    for i in 0..CONTENDERS {
        let (_, svc) = service(&t, &clock).await;
        let barrier = barrier.clone();
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            svc.reserve(&ws(WS), req(&format!("k{i}"), 1)).await
        }));
    }
    let mut won = 0;
    for task in tasks {
        match task.await.unwrap() {
            Ok(r) => {
                assert_eq!(r.state, ReservationState::Active);
                won += 1;
            }
            Err(ReservationError::Insufficient { .. }) => {}
            Err(other) => panic!("unexpected failure: {other:?}"),
        }
    }
    assert_eq!(won, 5, "exactly the five units that exist are reserved");
    assert_eq!(active_units(&t).await, 5);
    let (_, svc) = service(&t, &clock).await;
    let a = svc.available(&ws(WS), key()).await.unwrap();
    assert_eq!(
        (a.eligible, a.reserved, a.available, a.deficit),
        (5, 5, 0, 0)
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn large_requests_never_oversubscribe_together() {
    let t = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
    let (seed, _) = service(&t, &clock).await;
    seed.commit_snapshot(&snapshot(100, 5_000)).await.unwrap();

    let barrier = Arc::new(Barrier::new(CONTENDERS));
    let mut tasks = Vec::new();
    for i in 0..CONTENDERS {
        let (_, svc) = service(&t, &clock).await;
        let barrier = barrier.clone();
        // 16 requests of 7 units: 14 fit in 100, two cannot.
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            svc.reserve(&ws(WS), req(&format!("big{i}"), 7)).await
        }));
    }
    let mut won = 0;
    for task in tasks {
        if task.await.unwrap().is_ok() {
            won += 1;
        }
    }
    assert_eq!(won, 14);
    assert_eq!(active_units(&t).await, 98);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_duplicate_action_reserves_once_and_every_copy_gets_the_same_reservation() {
    let t = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
    let (seed, _) = service(&t, &clock).await;
    seed.commit_snapshot(&snapshot(10, 5_000)).await.unwrap();

    // The web and Discord send the same request at once, many times.
    let barrier = Arc::new(Barrier::new(CONTENDERS));
    let mut tasks = Vec::new();
    for _ in 0..CONTENDERS {
        let (_, svc) = service(&t, &clock).await;
        let barrier = barrier.clone();
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            svc.reserve(&ws(WS), req("same-key", 4)).await
        }));
    }
    let mut ids = std::collections::BTreeSet::new();
    for task in tasks {
        ids.insert(task.await.unwrap().unwrap().id.as_str().to_owned());
    }
    assert_eq!(ids.len(), 1, "one reservation, not one per copy");
    assert_eq!(active_units(&t).await, 4);

    // The same key for a different request is refused, never merged.
    let (_, svc) = service(&t, &clock).await;
    assert_eq!(
        svc.reserve(&ws(WS), req("same-key", 5)).await.unwrap_err(),
        ReservationError::Conflict
    );
    assert_eq!(active_units(&t).await, 4);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn release_and_consume_racing_leave_exactly_one_final_state() {
    let t = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
    let (seed, svc0) = service(&t, &clock).await;
    seed.commit_snapshot(&snapshot(100, 5_000)).await.unwrap();

    for round in 0..8 {
        let r = svc0
            .reserve(&ws(WS), req(&format!("r{round}"), 1))
            .await
            .unwrap();
        let barrier = Arc::new(Barrier::new(2));
        let (_, releaser) = service(&t, &clock).await;
        let (_, consumer) = service(&t, &clock).await;
        let (b1, b2) = (barrier.clone(), barrier);
        let (id1, id2) = (r.id.clone(), r.id.clone());
        let release = tokio::spawn(async move {
            b1.wait().await;
            releaser.release(&ws(WS), &id1).await
        });
        let consume = tokio::spawn(async move {
            b2.wait().await;
            consumer.consume(&ws(WS), &id2).await
        });
        let (released, consumed) = (release.await.unwrap(), consume.await.unwrap());
        assert!(
            released.is_ok() != consumed.is_ok(),
            "exactly one wins: {released:?} / {consumed:?}"
        );
        let loser = released.err().or(consumed.err()).unwrap();
        assert_eq!(loser, ReservationError::WrongState);
        let state: String = sqlx::query_scalar(
            "SELECT state FROM inventory_reservations WHERE reservation_id = $1",
        )
        .bind(r.id.as_str())
        .fetch_one(t.db.pool())
        .await
        .unwrap();
        assert!(state == "released" || state == "consumed");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn released_units_are_reserved_again_by_a_waiting_request() {
    let t = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
    let (seed, svc0) = service(&t, &clock).await;
    seed.commit_snapshot(&snapshot(1, 5_000)).await.unwrap();
    let first = svc0.reserve(&ws(WS), req("a", 1)).await.unwrap();
    assert!(matches!(
        svc0.reserve(&ws(WS), req("b", 1)).await,
        Err(ReservationError::Insufficient { available: 0 })
    ));

    let barrier = Arc::new(Barrier::new(2));
    let (_, releaser) = service(&t, &clock).await;
    let (_, taker) = service(&t, &clock).await;
    let (b1, b2) = (barrier.clone(), barrier);
    let id = first.id.clone();
    let release = tokio::spawn(async move {
        b1.wait().await;
        releaser.release(&ws(WS), &id).await
    });
    let take = tokio::spawn(async move {
        b2.wait().await;
        // Races the release: either sees the unit still held or free, never both holders.
        taker.reserve(&ws(WS), req("c", 1)).await
    });
    release.await.unwrap().unwrap();
    let raced = take.await.unwrap();
    let again = svc0.reserve(&ws(WS), req("d", 1)).await;
    let holders = i64::from(raced.is_ok()) + i64::from(again.is_ok());
    assert_eq!(
        holders, 1,
        "the one released unit has exactly one new holder"
    );
    assert_eq!(active_units(&t).await, 1);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_syncs_and_reservations_keep_one_current_snapshot_and_never_oversubscribe() {
    let t = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
    let (seed, _) = service(&t, &clock).await;
    seed.commit_snapshot(&snapshot(20, 1_000)).await.unwrap();

    let barrier = Arc::new(Barrier::new(CONTENDERS));
    let mut syncs = Vec::new();
    let mut reserves = Vec::new();
    for i in 0..CONTENDERS {
        let (store, svc) = service(&t, &clock).await;
        let barrier = barrier.clone();
        if i % 2 == 0 {
            // The same character synced from several places at once; stock stays 20.
            syncs.push(tokio::spawn(async move {
                barrier.wait().await;
                store
                    .commit_snapshot(&snapshot(20, 2_000 + i64::try_from(i).unwrap()))
                    .await
            }));
        } else {
            reserves.push(tokio::spawn(async move {
                barrier.wait().await;
                svc.reserve(&ws(WS), req(&format!("s{i}"), 4)).await
            }));
        }
    }
    for s in syncs {
        s.await.unwrap().unwrap();
    }
    let mut won = 0;
    for r in reserves {
        match r.await.unwrap() {
            Ok(_) => won += 1,
            Err(ReservationError::Insufficient { .. }) => {}
            Err(other) => panic!("a reservation failed during a sync: {other:?}"),
        }
    }
    // 8 requests of 4 against 20 units: 5 fit, however the syncs interleave.
    assert_eq!(won, 5);
    assert_eq!(active_units(&t).await, 20);
    let current: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM inventory_snapshots WHERE is_current = 1 AND character_id = $1",
    )
    .bind(i64::try_from(CHARACTER).unwrap())
    .fetch_one(t.db.pool())
    .await
    .unwrap();
    let previous: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM inventory_snapshots WHERE is_current = 0 AND character_id = $1",
    )
    .bind(i64::try_from(CHARACTER).unwrap())
    .fetch_one(t.db.pool())
    .await
    .unwrap();
    assert_eq!((current, previous), (1, 1));
    let (_, svc) = service(&t, &clock).await;
    let a = svc.available(&ws(WS), key()).await.unwrap();
    assert_eq!((a.eligible, a.reserved, a.deficit), (20, 20, 0));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erasing_a_workspace_while_reserving_leaves_nothing_behind() {
    for _ in 0..4 {
        let t = test_db().await;
        let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
        let (seed, _) = service(&t, &clock).await;
        seed.commit_snapshot(&snapshot(50, 1_000)).await.unwrap();

        let barrier = Arc::new(Barrier::new(CONTENDERS + 1));
        let mut tasks = Vec::new();
        for i in 0..CONTENDERS {
            let (_, svc) = service(&t, &clock).await;
            let barrier = barrier.clone();
            tasks.push(tokio::spawn(async move {
                barrier.wait().await;
                svc.reserve(&ws(WS), req(&format!("e{i}"), 1)).await
            }));
        }
        let (eraser_store, _) = service(&t, &clock).await;
        let eraser = {
            let barrier = barrier.clone();
            tokio::spawn(async move {
                barrier.wait().await;
                eraser_store.erase_workspace(&ws(WS)).await?;
                // Account deletion removes the owner row after the modules erased their rows.
                crate::testkit::delete_workspace_row(&eraser_store_db(&eraser_store), WS).await;
                Ok::<_, crate::InventoryError>(())
            })
        };
        for task in tasks {
            match task.await.unwrap() {
                // Won before the erase, or found the stock gone: both are fine.
                Ok(_) | Err(ReservationError::Insufficient { .. }) => {}
                Err(other) => panic!("reservation failed while erasing: {other:?}"),
            }
        }
        eraser.await.unwrap().unwrap();
        for table in [
            "inventory_snapshots",
            "inventory_groups",
            "inventory_manual_stock",
            "inventory_floors",
            "inventory_reservations",
        ] {
            let left: i64 =
                sqlx::query_scalar(sqlx::AssertSqlSafe(format!("SELECT COUNT(*) FROM {table}")))
                    .fetch_one(t.db.pool())
                    .await
                    .unwrap();
            // The other seeded workspace never held any stock.
            assert_eq!(left, 0, "{table} still holds rows of the erased workspace");
        }
    }
}

fn eraser_store_db(store: &InventoryStore) -> platform_storage::Database {
    store.db().clone()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn removing_a_character_while_reserving_drops_its_reservations_and_stock() {
    let t = test_db().await;
    let clock = Arc::new(ManualClock::new(UnixMillis(10_000)));
    let (seed, _) = service(&t, &clock).await;
    seed.commit_snapshot(&snapshot(50, 1_000)).await.unwrap();

    let barrier = Arc::new(Barrier::new(CONTENDERS + 1));
    let mut tasks = Vec::new();
    for i in 0..CONTENDERS {
        let (_, svc) = service(&t, &clock).await;
        let barrier = barrier.clone();
        tasks.push(tokio::spawn(async move {
            barrier.wait().await;
            svc.reserve(&ws(WS), req(&format!("c{i}"), 1)).await
        }));
    }
    let (purger, _) = service(&t, &clock).await;
    let purge = {
        let barrier = barrier.clone();
        tokio::spawn(async move {
            barrier.wait().await;
            purger
                .purge_character_with_reservations(&ws(WS), character())
                .await
        })
    };
    for task in tasks {
        match task.await.unwrap() {
            Ok(_) | Err(ReservationError::Insufficient { .. }) => {}
            Err(other) => panic!("reservation failed during removal: {other:?}"),
        }
    }
    purge.await.unwrap().unwrap();
    // A reservation that won after the purge would point at stock that is gone: it must not
    // exist, because the purge and every reservation take the workspace lock in turn, and a
    // reservation made later finds no stock to reserve.
    assert_eq!(
        active_units(&t).await,
        0,
        "no reservation outlives its character"
    );
    let (_, svc) = service(&t, &clock).await;
    let a = svc.available(&ws(WS), key()).await.unwrap();
    assert_eq!(a.eligible, 0);
    let after = svc.reserve(&ws(WS), req("late", 1)).await;
    assert!(matches!(
        after,
        Err(ReservationError::Insufficient { available: 0 })
    ));
}
