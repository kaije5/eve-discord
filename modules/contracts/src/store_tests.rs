//! Store behaviour: idempotent imports, evidence, vanishing, pruning, purging and isolation.

use kernel::{EveCharacterId, UnixMillis};

use crate::testkit::*;
use crate::{EvidenceKind, ItemsState, Origin, SqliteContractsStore, Status};

async fn store() -> (TestDb, SqliteContractsStore) {
    let t = test_db().await;
    let store = SqliteContractsStore::new(t.db.clone());
    (t, store)
}

async fn list(store: &SqliteContractsStore) -> Vec<crate::Obligation> {
    store.list(&ws(WS)).await.unwrap()
}

async fn count(t: &TestDb, query: &'static str) -> i64 {
    sqlx::query_scalar(query)
        .fetch_one(t.db.pool())
        .await
        .unwrap()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_import_creates_the_obligation_with_its_items() {
    let (_t, store) = store().await;
    let report = store
        .commit_sync(&commit(NOW, vec![exchange(7)]))
        .await
        .unwrap();
    assert_eq!(
        (report.inserted, report.updated, report.unchanged),
        (1, 0, 0)
    );
    let got = list(&store).await;
    assert_eq!(got.len(), 1);
    let o = &got[0];
    assert_eq!(
        (o.origin, o.contract_id, o.version),
        (Origin::Esi, Some(7), 1)
    );
    assert_eq!(o.character_id, Some(character()));
    assert_eq!((o.isk_in, o.isk_out), (500_000, 0));
    assert_eq!(o.items_state, ItemsState::Known);
    assert_eq!(o.items.len(), 1);
    assert_eq!(o.deadline_at, Some(UnixMillis(NOW + 13 * DAY)));
    assert_eq!(o.last_seen_at, Some(UnixMillis(NOW)));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn importing_the_same_list_twice_changes_nothing() {
    let (t, store) = store().await;
    let input = vec![exchange(7), courier(8)];
    store
        .commit_sync(&commit(NOW, input.clone()))
        .await
        .unwrap();
    let first = list(&store).await;
    let report = store
        .commit_sync(&commit(NOW + 3_600_000, input))
        .await
        .unwrap();
    assert_eq!(
        (report.inserted, report.updated, report.unchanged),
        (0, 0, 2)
    );
    let second = list(&store).await;
    // Versions and rows are untouched; only the sighting time moves.
    assert_eq!(
        first.iter().map(|o| (&o.id, o.version)).collect::<Vec<_>>(),
        second
            .iter()
            .map(|o| (&o.id, o.version))
            .collect::<Vec<_>>()
    );
    assert_eq!(second[0].last_seen_at, Some(UnixMillis(NOW + 3_600_000)));
    assert_eq!(count(&t, "SELECT COUNT(*) FROM contracts_items").await, 1);
    assert_eq!(
        count(&t, "SELECT COUNT(*) FROM contracts_reminders").await,
        0
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_sealed_courier_stores_its_volume_and_never_any_items() {
    let (t, store) = store().await;
    store
        .commit_sync(&commit(NOW, vec![courier(8)]))
        .await
        .unwrap();
    let o = &list(&store).await[0];
    assert_eq!(o.items_state, ItemsState::Sealed);
    assert_eq!(o.volume_micro_m3, Some(12_500_000_000));
    assert_eq!(o.collateral, 100_000_000);
    assert!(o.items.is_empty());
    assert_eq!(count(&t, "SELECT COUNT(*) FROM contracts_items").await, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn acceptance_is_recorded_once_however_often_it_is_seen() {
    let (t, store) = store().await;
    store
        .commit_sync(&commit(NOW, vec![courier(8)]))
        .await
        .unwrap();
    let mut accepted = courier(8);
    accepted.status = Status::InProgress;
    accepted.role = crate::Role::Acceptor;
    accepted.accepted_at = Some(UnixMillis(NOW + 1_000));
    accepted.acceptor_id = CHARACTER;
    for hour in 1..=3 {
        store
            .commit_sync(&commit(NOW + hour * 3_600_000, vec![accepted.clone()]))
            .await
            .unwrap();
    }
    let o = &list(&store).await[0];
    // One change (outstanding to in progress) is one version bump; repeats add none.
    assert_eq!((o.status, o.version), (Status::InProgress, 2));
    assert_eq!(o.evidence.len(), 1);
    assert_eq!(o.evidence[0].kind, EvidenceKind::Accepted);
    assert_eq!(o.evidence[0].actor_id, CHARACTER);
    assert_eq!(o.evidence[0].first_seen_at, UnixMillis(NOW + 3_600_000));
    assert!(!o.evidence_conflict);
    // The courier now has until acceptance plus three days.
    assert_eq!(o.deadline_at, Some(UnixMillis(NOW + 1_000 + 3 * DAY)));
    assert_eq!(
        count(&t, "SELECT COUNT(*) FROM contracts_evidence").await,
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn contradicting_acceptance_evidence_is_flagged_and_never_rewritten() {
    let (_t, store) = store().await;
    let mut accepted = courier(8);
    accepted.status = Status::InProgress;
    accepted.accepted_at = Some(UnixMillis(NOW));
    accepted.acceptor_id = CHARACTER;
    store
        .commit_sync(&commit(NOW, vec![accepted.clone()]))
        .await
        .unwrap();
    let mut other = accepted.clone();
    other.acceptor_id = CHARACTER + 1;
    store
        .commit_sync(&commit(NOW + 1, vec![other]))
        .await
        .unwrap();
    let o = &list(&store).await[0];
    assert!(o.evidence_conflict);
    assert_eq!(o.evidence[0].actor_id, CHARACTER);
    let version = o.version;
    // Seeing the contradiction again changes nothing more.
    let mut again = accepted;
    again.acceptor_id = CHARACTER + 1;
    store
        .commit_sync(&commit(NOW + 2, vec![again]))
        .await
        .unwrap();
    assert_eq!(list(&store).await[0].version, version);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn completion_adds_its_own_evidence() {
    let (_t, store) = store().await;
    let mut done = exchange(7);
    done.status = Status::Finished;
    done.accepted_at = Some(UnixMillis(NOW - 10));
    done.completed_at = Some(UnixMillis(NOW - 5));
    done.acceptor_id = 99;
    store.commit_sync(&commit(NOW, vec![done])).await.unwrap();
    let o = &list(&store).await[0];
    let kinds: Vec<_> = o.evidence.iter().map(|e| e.kind).collect();
    assert_eq!(kinds, vec![EvidenceKind::Accepted, EvidenceKind::Completed]);
    assert_eq!(o.deadline_at, None);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn known_items_survive_a_run_that_has_not_read_them() {
    let (_t, store) = store().await;
    store
        .commit_sync(&commit(NOW, vec![exchange(7)]))
        .await
        .unwrap();
    let mut unread = exchange(7);
    unread.items_state = ItemsState::Pending;
    unread.items.clear();
    store
        .commit_sync(&commit(NOW + 1, vec![unread]))
        .await
        .unwrap();
    let o = &list(&store).await[0];
    assert_eq!(
        (o.items_state, o.items.len(), o.version),
        (ItemsState::Known, 1, 1)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn pending_items_become_known_or_hidden_later() {
    let (_t, store) = store().await;
    let mut unread = exchange(7);
    unread.items_state = ItemsState::Pending;
    unread.items.clear();
    store.commit_sync(&commit(NOW, vec![unread])).await.unwrap();
    assert_eq!(list(&store).await[0].items_state, ItemsState::Pending);
    store
        .commit_sync(&commit(NOW + 1, vec![exchange(7)]))
        .await
        .unwrap();
    let o = &list(&store).await[0];
    assert_eq!(
        (o.items_state, o.items.len(), o.version),
        (ItemsState::Known, 1, 2)
    );
    let mut hidden = exchange(9);
    hidden.items_state = ItemsState::Hidden;
    hidden.items.clear();
    store
        .commit_sync(&commit(NOW + 2, vec![exchange(7), hidden]))
        .await
        .unwrap();
    assert_eq!(
        store
            .item_states(&ws(WS), character())
            .await
            .unwrap()
            .get(&9),
        Some(&ItemsState::Hidden)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_open_contract_that_leaves_the_list_is_flagged_not_dropped() {
    let (_t, store) = store().await;
    store
        .commit_sync(&commit(NOW, vec![exchange(7), exchange(8)]))
        .await
        .unwrap();
    let report = store
        .commit_sync(&commit(NOW + 1_000, vec![exchange(8)]))
        .await
        .unwrap();
    assert_eq!(report.vanished, 1);
    let got = list(&store).await;
    let seven = got.iter().find(|o| o.contract_id == Some(7)).unwrap();
    assert!(seven.vanished);
    assert_eq!(seven.version, 2);
    // Back in the list: the flag clears.
    store
        .commit_sync(&commit(NOW + 2_000, vec![exchange(7), exchange(8)]))
        .await
        .unwrap();
    assert!(!list(&store).await.iter().any(|o| o.vanished));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn closed_contracts_are_pruned_after_sixty_days_unseen_and_open_ones_never() {
    let (_t, store) = store().await;
    let mut closed = exchange(7);
    closed.status = Status::Closed;
    store
        .commit_sync(&commit(NOW, vec![closed, exchange(8)]))
        .await
        .unwrap();
    let report = store
        .commit_sync(&commit(NOW + 61 * DAY, Vec::new()))
        .await
        .unwrap();
    assert_eq!(report.pruned, 1);
    let got = list(&store).await;
    assert_eq!(got.len(), 1);
    assert_eq!(got[0].contract_id, Some(8));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_source_row_records_the_last_complete_import() {
    let (_t, store) = store().await;
    let mut input = commit(NOW, vec![exchange(7)]);
    input.skipped_invalid = 2;
    input.skipped_other = 3;
    store.commit_sync(&input).await.unwrap();
    let sources = store.sources(&ws(WS)).await.unwrap();
    assert_eq!(sources.len(), 1);
    assert_eq!(sources[0].committed_at, UnixMillis(NOW));
    assert_eq!(
        (sources[0].skipped_invalid, sources[0].skipped_other),
        (2, 3)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn purging_a_character_removes_its_imports_only() {
    let (t, store) = store().await;
    store
        .commit_sync(&commit(NOW, vec![exchange(7)]))
        .await
        .unwrap();
    let mut other = commit(NOW, vec![exchange(7)]);
    other.character = EveCharacterId::new(OTHER_CHARACTER);
    store.commit_sync(&other).await.unwrap();
    let manual = manual_courier();
    store
        .insert_manual(&ws(WS), &manual, "web", UnixMillis(NOW))
        .await
        .unwrap();
    store.purge_character(&ws(WS), character()).await.unwrap();
    let got = list(&store).await;
    assert_eq!(got.len(), 2);
    assert!(got.iter().any(|o| o.origin == Origin::Manual));
    assert!(got
        .iter()
        .any(|o| o.character_id == Some(EveCharacterId::new(OTHER_CHARACTER))));
    assert_eq!(count(&t, "SELECT COUNT(*) FROM contracts_sources").await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn another_workspace_sees_nothing_and_cannot_touch_it() {
    let (_t, store) = store().await;
    store
        .commit_sync(&commit(NOW, vec![exchange(7)]))
        .await
        .unwrap();
    let id = list(&store).await[0].id.clone();
    assert!(store.list(&ws(OTHER_WS)).await.unwrap().is_empty());
    assert!(store.get(&ws(OTHER_WS), &id).await.unwrap().is_none());
    assert!(store.sources(&ws(OTHER_WS)).await.unwrap().is_empty());
    assert_eq!(
        store.delete_manual(&ws(OTHER_WS), &id, 1).await,
        Err(crate::ContractsError::NotFound)
    );
    assert_eq!(list(&store).await.len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_commit_that_races_account_deletion_leaves_nothing() {
    let (t, store) = store().await;
    delete_workspace_row(&t.db, WS).await;
    let err = store
        .commit_sync(&commit(NOW, vec![exchange(7)]))
        .await
        .unwrap_err();
    assert_eq!(err, crate::ContractsError::NotFound);
    for query in [
        "SELECT COUNT(*) FROM contracts_obligations",
        "SELECT COUNT(*) FROM contracts_items",
        "SELECT COUNT(*) FROM contracts_sources",
    ] {
        assert_eq!(count(&t, query).await, 0, "{query}");
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn deleting_the_workspace_removes_everything_and_the_eraser_is_idempotent() {
    let (t, store) = store().await;
    store
        .commit_sync(&commit(NOW, vec![exchange(7), courier(8)]))
        .await
        .unwrap();
    let removed = store.erase_workspace(&ws(WS)).await.unwrap();
    assert!(removed >= 2);
    assert_eq!(store.erase_workspace(&ws(WS)).await.unwrap(), 0);
    assert_eq!(
        count(&t, "SELECT COUNT(*) FROM contracts_obligations").await,
        0
    );
    assert_eq!(count(&t, "SELECT COUNT(*) FROM contracts_items").await, 0);
}

/// Waits until some other session is blocked on a lock, so a test knows its second writer has
/// reached the lock without guessing a delay.
async fn wait_for_lock_waiter(t: &TestDb) {
    for _ in 0..2_000 {
        let waiting: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM pg_stat_activity
             WHERE datname = current_database() AND wait_event_type = 'Lock'",
        )
        .fetch_one(t.db.pool())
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
async fn two_syncs_of_one_character_at_once_leave_one_copy() {
    let (t, store) = store().await;
    let other = SqliteContractsStore::new(t.another().await);
    let list_of = vec![exchange(7), courier(8)];
    let (first, second) = (commit(NOW, list_of.clone()), commit(NOW + 1, list_of));
    let (a, b) = tokio::join!(store.commit_sync(&first), other.commit_sync(&second));
    let (a, b) = (a.unwrap(), b.unwrap());
    // Whichever ran second found the first one's rows and updated nothing that mattered.
    assert_eq!(a.inserted + b.inserted, 2);
    assert_eq!(a.inserted.min(b.inserted), 0);
    assert_eq!(
        count(&t, "SELECT COUNT(*) FROM contracts_obligations").await,
        2
    );
    assert_eq!(count(&t, "SELECT COUNT(*) FROM contracts_items").await, 1);
    assert_eq!(count(&t, "SELECT COUNT(*) FROM contracts_sources").await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_sync_waits_for_a_workspace_being_deleted_and_then_finds_it_gone() {
    let (t, store) = store().await;
    let mut deleter = t.db.begin().await.unwrap();
    sqlx::query("DELETE FROM accounts_workspaces WHERE workspace_id = $1")
        .bind(WS)
        .execute(&mut *deleter)
        .await
        .unwrap();
    let writer =
        tokio::spawn(async move { store.commit_sync(&commit(NOW, vec![exchange(7)])).await });
    wait_for_lock_waiter(&t).await;
    deleter.commit().await.unwrap();
    assert_eq!(writer.await.unwrap(), Err(crate::ContractsError::NotFound));
    assert_eq!(
        count(&t, "SELECT COUNT(*) FROM contracts_obligations").await,
        0
    );
    assert_eq!(count(&t, "SELECT COUNT(*) FROM contracts_sources").await, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_manual_limit_holds_when_adds_race() {
    let (t, store) = store().await;
    for i in 0..crate::MAX_MANUAL - 1 {
        let mut m = manual_courier();
        m.title = format!("m{i}");
        store
            .insert_manual(&ws(WS), &m, "t", UnixMillis(NOW))
            .await
            .unwrap();
    }
    let other = SqliteContractsStore::new(t.another().await);
    let (w, m) = (ws(WS), manual_courier());
    let (a, b) = tokio::join!(
        store.insert_manual(&w, &m, "t", UnixMillis(NOW)),
        other.insert_manual(&w, &m, "t", UnixMillis(NOW)),
    );
    assert_eq!(u8::from(a.is_ok()) + u8::from(b.is_ok()), 1, "{a:?} {b:?}");
    assert_eq!(
        count(&t, "SELECT COUNT(*) FROM contracts_obligations").await,
        i64::try_from(crate::MAX_MANUAL).unwrap()
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_acknowledgement_loses_to_a_change_made_first() {
    let (t, store) = store().await;
    let mut done = exchange(7);
    done.status = Status::Finished;
    store
        .commit_sync(&commit(NOW, vec![done.clone()]))
        .await
        .unwrap();
    let id = list(&store).await[0].id.clone();
    // A change holds the row while the player's click arrives.
    let mut change = t.db.begin().await.unwrap();
    sqlx::query("UPDATE contracts_obligations SET version = version + 1 WHERE obligation_id = $1")
        .bind(&id)
        .execute(&mut *change)
        .await
        .unwrap();
    let other = SqliteContractsStore::new(t.another().await);
    let id2 = id.clone();
    let click = tokio::spawn(async move {
        other
            .acknowledge(&ws(WS), &id2, 1, "web", UnixMillis(NOW))
            .await
    });
    wait_for_lock_waiter(&t).await;
    change.commit().await.unwrap();
    assert_eq!(click.await.unwrap(), Err(crate::ContractsError::Conflict));
    assert_eq!(count(&t, "SELECT COUNT(*) FROM contracts_reviews").await, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_read_sees_one_version_even_when_a_purge_commits_midway() {
    let (t, store) = store().await;
    store
        .commit_sync(&commit(NOW, vec![exchange(7)]))
        .await
        .unwrap();
    let mut read = store.snapshot().await.unwrap();
    let before: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM contracts_obligations")
        .fetch_one(&mut *read)
        .await
        .unwrap();
    let other = SqliteContractsStore::new(t.another().await);
    other.purge_character(&ws(WS), character()).await.unwrap();
    // Obligations and their items must come from the same state.
    let items: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM contracts_items")
        .fetch_one(&mut *read)
        .await
        .unwrap();
    assert_eq!((before, items), (1, 1));
}
