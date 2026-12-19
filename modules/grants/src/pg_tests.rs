//! Concurrency and storage behaviour that only a shared database can show: racing disconnects,
//! reconnects and sync writes, lock order, workspace isolation and ciphertext fidelity.

use kernel::{EveCharacterId, GrantGeneration, GrantId, GrantStatus, SyncState, UnixMillis};
use platform_storage::StorageError;

use crate::sqlite::{NewGrant, SyncOutcome};
use crate::testkit::*;
use crate::{Sealed, SqliteGrantStore};

fn gid(n: u8) -> GrantId {
    format!("{n:02x}{}", "0".repeat(30)).parse().unwrap()
}

fn new_grant(id: &GrantId, workspace: &str, bytes: Vec<u8>) -> NewGrant {
    NewGrant {
        grant_id: id.clone(),
        workspace: ws(workspace),
        character: EveCharacterId::new(CHARACTER),
        owner_hash: "owner".into(),
        scopes: vec![ASSETS_SCOPE.into()],
        features: vec!["assets".into()],
        sealed: Sealed {
            key_id: "k1".into(),
            bytes,
        },
        now: UnixMillis(START_MS),
        sources: Vec::new(),
    }
}

fn outcome() -> SyncOutcome {
    SyncOutcome {
        now: UnixMillis(START_MS + 1),
        complete: true,
        state: SyncState::Ok,
        next_eligible_at: None,
    }
}

async fn count(h: &Harness, sql: &'static str) -> i64 {
    sqlx::query_scalar(sql)
        .fetch_one(h.db.pool())
        .await
        .unwrap()
}

/// Waits until a session is blocked on a lock, so the test knows its second writer has reached
/// the lock without guessing a delay.
async fn wait_for_lock_waiter(h: &Harness) {
    for _ in 0..2_000 {
        let waiting: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM pg_stat_activity
             WHERE datname = current_database() AND wait_event_type = 'Lock'",
        )
        .fetch_one(h.db.pool())
        .await
        .unwrap();
        if waiting > 0 {
            return;
        }
        tokio::task::yield_now().await;
    }
    panic!("no session ever waited for a lock");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn ciphertext_round_trips_every_byte_value() {
    let h = harness().await;
    let bytes: Vec<u8> = (0..=255u8).cycle().take(4096).collect();
    let id = gid(1);
    h.store
        .upsert_connected(&new_grant(&id, WS, bytes.clone()))
        .await
        .unwrap();
    let stored = h.store.get(&id).await.unwrap().unwrap();
    assert_eq!(stored.sealed.bytes, bytes);
    assert_eq!(stored.sealed.key_id, "k1");
    // A compare-and-swap on the exact bytes works, and a near miss does not.
    let mut other = bytes.clone();
    other[0] ^= 1;
    let next = Sealed {
        key_id: "k2".into(),
        bytes: vec![0, 0, 0],
    };
    let now = UnixMillis(START_MS);
    let generation = GrantGeneration(1);
    let miss = Sealed {
        key_id: "k1".into(),
        bytes: other,
    };
    assert!(!h
        .store
        .replace_ciphertext_if(&id, generation, &miss, &next, now)
        .await
        .unwrap());
    let hit = Sealed {
        key_id: "k1".into(),
        bytes,
    };
    assert!(h
        .store
        .replace_ciphertext_if(&id, generation, &hit, &next, now)
        .await
        .unwrap());
    assert_eq!(
        h.store.get(&id).await.unwrap().unwrap().sealed.bytes,
        vec![0, 0, 0]
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_sync_write_that_loses_to_a_disconnect_reports_false_and_writes_nothing() {
    let h = harness().await;
    let id = gid(1);
    h.store
        .upsert_connected(&new_grant(&id, WS, vec![1]))
        .await
        .unwrap();
    // The disconnect has deleted the grant but not yet committed.
    let mut deleter = h.db.begin().await.unwrap();
    sqlx::query("DELETE FROM grants_grants WHERE grant_id = $1")
        .bind(id.as_str())
        .execute(&mut *deleter)
        .await
        .unwrap();
    let store = SqliteGrantStore::new(h.db.clone());
    let writer = {
        let id = id.clone();
        tokio::spawn(async move {
            store
                .record_sync(&id, GrantGeneration(1), "assets", &outcome())
                .await
        })
    };
    wait_for_lock_waiter(&h).await;
    deleter.commit().await.unwrap();
    assert!(!writer.await.unwrap().unwrap(), "the write must give way");
    assert_eq!(count(&h, "SELECT COUNT(*) FROM grants_sync_state").await, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_refreshed_token_cannot_be_stored_after_the_grant_was_disconnected() {
    let h = harness().await;
    let id = gid(1);
    h.store
        .upsert_connected(&new_grant(&id, WS, vec![1]))
        .await
        .unwrap();
    assert!(h.store.delete(&id).await.unwrap().is_some());
    let fresh = Sealed {
        key_id: "k1".into(),
        bytes: vec![9, 9],
    };
    assert!(!h
        .store
        .replace_ciphertext(&id, GrantGeneration(1), &fresh, UnixMillis(START_MS))
        .await
        .unwrap());
    assert!(h.store.get(&id).await.unwrap().is_none());
    assert_eq!(count(&h, "SELECT COUNT(*) FROM grants_grants").await, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_disconnects_of_one_grant_remove_it_once_and_owe_one_purge() {
    let h = harness().await;
    let id = gid(1);
    h.store
        .upsert_connected(&new_grant(&id, WS, vec![1]))
        .await
        .unwrap();
    let before = count(&h, "SELECT next FROM grants_purge_seq").await;
    let other = SqliteGrantStore::new(h.t.another().await);
    let (a, b) = tokio::join!(h.store.delete(&id), other.delete(&id));
    let (a, b) = (a.unwrap(), b.unwrap());
    assert_eq!(u8::from(a.is_some()) + u8::from(b.is_some()), 1);
    assert_eq!(
        count(&h, "SELECT COUNT(*) FROM grants_pending_purges").await,
        1
    );
    assert_eq!(
        count(&h, "SELECT next FROM grants_purge_seq").await,
        before + 1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn disconnects_and_reconnects_racing_never_deadlock_and_leave_a_consistent_state() {
    let h = harness().await;
    let id = gid(1);
    h.store
        .upsert_connected(&new_grant(&id, WS, vec![1]))
        .await
        .unwrap();
    let other = SqliteGrantStore::new(h.t.another().await);
    for round in 0..25u8 {
        let reconnect = new_grant(&id, WS, vec![round]);
        let (deleted, upserted) =
            tokio::join!(h.store.delete(&id), other.upsert_connected(&reconnect));
        assert!(
            !matches!(deleted, Err(StorageError::Retryable(_))),
            "round {round}: {deleted:?}"
        );
        assert!(
            !matches!(upserted, Err(StorageError::Retryable(_))),
            "round {round}: {upserted:?}"
        );
        deleted.unwrap();
        upserted.unwrap();
        let present = count(&h, "SELECT COUNT(*) FROM grants_grants").await;
        let owed = count(&h, "SELECT COUNT(*) FROM grants_pending_purges").await;
        // Either the reconnect won (a live grant, nothing owed) or the delete did (nothing
        // live, a purge owed). Never both and never neither.
        assert_eq!(
            present + owed,
            1,
            "round {round}: present {present}, owed {owed}"
        );
        if present == 0 {
            h.store
                .upsert_connected(&new_grant(&id, WS, vec![0]))
                .await
                .unwrap();
        }
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_second_consent_under_another_grant_id_conflicts() {
    let h = harness().await;
    let other = SqliteGrantStore::new(h.t.another().await);
    let (a, b) = (gid(1), gid(2));
    let (first, second) = (new_grant(&a, WS, vec![1]), new_grant(&b, WS, vec![2]));
    let (x, y) = tokio::join!(
        h.store.upsert_connected(&first),
        other.upsert_connected(&second)
    );
    assert_eq!(u8::from(x.is_ok()) + u8::from(y.is_ok()), 1, "{x:?} {y:?}");
    let failed = x.err().or(y.err()).unwrap();
    assert_eq!(failed, StorageError::Conflict);
    assert_eq!(count(&h, "SELECT COUNT(*) FROM grants_grants").await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_sees_no_grant_and_no_owed_purge() {
    let h = harness().await;
    let id = gid(1);
    h.store
        .upsert_connected(&new_grant(&id, WS, vec![1]))
        .await
        .unwrap();
    let foreign = ws(OTHER_WS);
    let character = EveCharacterId::new(CHARACTER);
    assert!(h.store.find(&foreign, character).await.unwrap().is_none());
    assert!(h.store.for_workspace(&foreign).await.unwrap().is_empty());
    assert!(h
        .store
        .live_features(&foreign, character)
        .await
        .unwrap()
        .is_empty());
    h.store.delete(&id).await.unwrap();
    assert!(h
        .store
        .pending_purges(Some(&foreign))
        .await
        .unwrap()
        .is_empty());
    assert_eq!(
        h.store.pending_purges(Some(&ws(WS))).await.unwrap().len(),
        1
    );
    // The same character may be connected in the other workspace under its own grant.
    h.store
        .upsert_connected(&new_grant(&gid(2), OTHER_WS, vec![2]))
        .await
        .unwrap();
    assert_eq!(h.store.for_workspace(&foreign).await.unwrap().len(), 1);
    assert_eq!(
        h.store.status_counts().await.unwrap(),
        vec![(GrantStatus::Active, 1)]
    );
}
