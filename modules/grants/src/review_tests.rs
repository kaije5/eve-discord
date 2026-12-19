//! Races and failures found in review of P02: each test pins one of them.

use std::sync::atomic::Ordering;
use std::sync::Arc;

use kernel::{
    AccessTokens, EveCharacterId, GrantCallback, GrantError, GrantId, GrantStatus, SyncError,
    WorkspaceDataEraser,
};

use crate::rotation::Rotated;
use crate::runner::GrantSyncJob;
use crate::testkit::*;
use crate::{Aad, KeyRing, KeyRotation};

fn character() -> EveCharacterId {
    EveCharacterId::new(CHARACTER)
}

fn aad(id: &GrantId) -> Aad {
    Aad {
        grant_id: id.clone(),
        workspace: ws(WS),
        character: character(),
    }
}

async fn bump_generation(pool: &sqlx::PgPool) {
    sqlx::query("UPDATE grants_grants SET generation = generation + 1")
        .execute(pool)
        .await
        .unwrap();
}

async fn enabled_schedules(h: &Harness) -> i64 {
    sqlx::query_scalar(
        "SELECT COALESCE(SUM(enabled), 0)::BIGINT FROM scheduled_jobs WHERE schedule_key LIKE 'grants-sync:%'",
    )
    .fetch_one(h.db.pool())
    .await
    .unwrap()
}

fn job(id: &GrantId, generation: u64) -> GrantSyncJob {
    GrantSyncJob {
        grant_id: id.to_string(),
        source: "assets".into(),
        expected_generation: generation,
    }
}

async fn first_grant(h: &Harness) -> GrantId {
    h.store
        .for_workspace(&ws(WS))
        .await
        .unwrap()
        .remove(0)
        .grant_id
}

// 1. Disconnect must not report success while the credential is still stored.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn disconnect_reports_unavailable_when_the_delete_fails() {
    let h = harness().await;
    let id = connect(&h).await;
    sqlx::query(
        "CREATE FUNCTION refuse_grant_delete() RETURNS trigger LANGUAGE plpgsql AS \
         $$ BEGIN RAISE EXCEPTION 'refused'; END $$",
    )
    .execute(h.db.pool())
    .await
    .unwrap();
    sqlx::query(
        "CREATE TRIGGER refuse_grant_delete BEFORE DELETE ON grants_grants \
         FOR EACH ROW EXECUTE FUNCTION refuse_grant_delete()",
    )
    .execute(h.db.pool())
    .await
    .unwrap();
    let err = h.svc.disconnect(&ws(WS), &id).await.unwrap_err();
    assert_eq!(err, GrantError::Unavailable);
    assert!(h.store.get(&id).await.unwrap().is_some());
    assert_eq!(enabled_schedules(&h).await, 1, "the schedules were kept");
    assert_eq!(h.sso.revoke_calls.load(Ordering::SeqCst), 0);
    assert_eq!(h.source.purges.load(Ordering::SeqCst), 0);
}

// 2. Key rotation must not put an older refresh token back.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn rotation_does_not_restore_an_older_token() {
    let h = harness().await;
    let id = connect(&h).await;
    let read_by_rotation = h.store.get(&id).await.unwrap().unwrap();
    // A refresh stores a newer token (same generation) after the rotation batch was read.
    let newer = h.keys.seal(&"refresh-token-2".into(), &aad(&id)).unwrap();
    assert!(h
        .store
        .replace_ciphertext(
            &id,
            read_by_rotation.generation,
            &newer,
            kernel::UnixMillis(1)
        )
        .await
        .unwrap());
    let ring = Arc::new(KeyRing::new([5; 32], Some([9; 32])));
    let rotation = KeyRotation::new(h.store.clone(), ring, h.clock.clone());
    assert_eq!(
        rotation.rotate_one(&read_by_rotation).await.unwrap(),
        Rotated::Skipped
    );
    let stored = h.store.get(&id).await.unwrap().unwrap();
    assert_eq!(stored.sealed.bytes, newer.bytes);
}

// 3. A failure of an older connection must not disable the new one.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_late_unauthorized_from_an_old_run_leaves_the_new_connection_active() {
    let h = harness().await;
    let id = connect(&h).await;
    let pool = h.db.pool().clone();
    *h.source.during_run.lock().unwrap() = Some(Arc::new(move || {
        let pool = pool.clone();
        Box::pin(async move { bump_generation(&pool).await })
    }));
    *h.source.run_error.lock().unwrap() = Some(SyncError::Unauthorized);
    h.runner.run_job(job(&id, 1)).await.unwrap();
    let record = h.store.get(&id).await.unwrap().unwrap();
    assert_eq!(record.status, GrantStatus::Active);
    assert_eq!(enabled_schedules(&h).await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_refresh_rejected_after_a_reconnect_leaves_the_new_connection_active() {
    let h = harness().await;
    let id = connect(&h).await;
    h.sso.refresh_plan.lock().unwrap().fail = Some(GrantError::Rejected("reconnect"));
    let pool = h.db.pool().clone();
    *h.sso.refresh_hook.lock().unwrap() = Some(Arc::new(move || {
        let pool = pool.clone();
        Box::pin(async move { bump_generation(&pool).await })
    }));
    let err = h
        .tokens
        .access_token(&ws(WS), character(), "assets")
        .await
        .unwrap_err();
    assert_eq!(err, GrantError::NotFound);
    let record = h.store.get(&id).await.unwrap().unwrap();
    assert_eq!(record.status, GrantStatus::Active);
    assert_eq!(enabled_schedules(&h).await, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_owner_change_found_after_a_reconnect_does_not_remove_the_new_connection() {
    let h = harness().await;
    let id = connect(&h).await;
    h.sso.refresh_plan.lock().unwrap().owner = Some("owner-hash-2".to_owned());
    let pool = h.db.pool().clone();
    *h.sso.refresh_hook.lock().unwrap() = Some(Arc::new(move || {
        let pool = pool.clone();
        Box::pin(async move { bump_generation(&pool).await })
    }));
    let err = h
        .tokens
        .access_token(&ws(WS), character(), "assets")
        .await
        .unwrap_err();
    assert_eq!(err, GrantError::NotFound);
    assert!(h.store.get(&id).await.unwrap().is_some());
    assert_eq!(h.source.purges.load(Ordering::SeqCst), 0);
}

// 4. A purge that failed when the grant was removed is retried by erasure.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erasure_retries_a_purge_that_failed_when_the_grant_was_removed() {
    let h = harness().await;
    let id = connect(&h).await;
    h.source.fail_purge.store(true, Ordering::SeqCst);
    assert!(h.svc.erase_workspace(&ws(WS)).await.is_err());
    assert!(h.store.get(&id).await.unwrap().is_none());
    assert_eq!(h.store.pending_purges(None).await.unwrap().len(), 1);
    h.source.fail_purge.store(false, Ordering::SeqCst);
    h.svc.erase_workspace(&ws(WS)).await.unwrap();
    // Two failed tries in the first erasure (after the delete, and the owed-purge pass), then one.
    assert_eq!(h.source.purges.load(Ordering::SeqCst), 3);
    assert!(h.store.pending_purges(None).await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_sweep_finishes_purges_that_are_still_owed() {
    let h = harness().await;
    connect(&h).await;
    h.source.fail_purge.store(true, Ordering::SeqCst);
    h.svc
        .disconnect(&ws(WS), &first_grant(&h).await)
        .await
        .unwrap();
    assert_eq!(h.store.pending_purges(None).await.unwrap().len(), 1);
    assert!(h.svc.sweep_purges().await.is_err());
    h.source.fail_purge.store(false, Ordering::SeqCst);
    h.svc.sweep_purges().await.unwrap();
    assert!(h.store.pending_purges(None).await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_new_consent_replaces_an_owed_purge() {
    let h = harness().await;
    connect(&h).await;
    h.source.fail_purge.store(true, Ordering::SeqCst);
    h.svc
        .disconnect(&ws(WS), &first_grant(&h).await)
        .await
        .unwrap();
    assert_eq!(h.store.pending_purges(None).await.unwrap().len(), 1);
    connect(&h).await;
    assert!(h.store.pending_purges(None).await.unwrap().is_empty());
}

// 8. An owner change removes what the sources stored, or keeps the purge owed.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_owner_change_purges_what_sources_stored() {
    let h = harness().await;
    let id = connect(&h).await;
    h.sso.refresh_plan.lock().unwrap().owner = Some("owner-hash-2".to_owned());
    let err = h
        .tokens
        .access_token(&ws(WS), character(), "assets")
        .await
        .unwrap_err();
    assert!(matches!(err, GrantError::Rejected(_)));
    assert!(h.store.get(&id).await.unwrap().is_none());
    assert_eq!(h.source.purges.load(Ordering::SeqCst), 1);
    assert!(h.store.pending_purges(None).await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_owner_change_with_a_failing_purge_keeps_it_owed_for_erasure() {
    let h = harness().await;
    connect(&h).await;
    h.sso.refresh_plan.lock().unwrap().owner = Some("owner-hash-2".to_owned());
    h.source.fail_purge.store(true, Ordering::SeqCst);
    assert!(h
        .tokens
        .access_token(&ws(WS), character(), "assets")
        .await
        .is_err());
    assert_eq!(h.store.pending_purges(None).await.unwrap().len(), 1);
    h.source.fail_purge.store(false, Ordering::SeqCst);
    h.svc.erase_workspace(&ws(WS)).await.unwrap();
    assert!(h.store.pending_purges(None).await.unwrap().is_empty());
}

// 9. A stale run must not erase data a newer connection wrote.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_stale_run_that_commits_after_a_reconnect_does_not_purge() {
    let h = harness().await;
    let id = connect(&h).await;
    let pool = h.db.pool().clone();
    // The generation changes after the source's `run` but before the runner records the result.
    *h.source.during_commit.lock().unwrap() = Some(Arc::new(move || {
        let pool = pool.clone();
        Box::pin(async move { bump_generation(&pool).await })
    }));
    h.runner.run_job(job(&id, 1)).await.unwrap();
    assert_eq!(h.source.commits.load(Ordering::SeqCst), 1);
    assert_eq!(h.source.purges.load(Ordering::SeqCst), 0);
}

// 10. The refresh token is read after the lease is held.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn refresh_uses_the_token_another_process_stored_while_waiting_for_the_lease() {
    let h = harness().await;
    let id = connect(&h).await;
    let store = h.store.clone();
    let newer = h
        .keys
        .seal(&"refresh-token-other".into(), &aad(&id))
        .unwrap();
    let hook_id = id.clone();
    *h.leases.on_acquire.lock().unwrap() = Some(Arc::new(move || {
        let (store, newer, id) = (store.clone(), newer.clone(), hook_id.clone());
        Box::pin(async move {
            store
                .replace_ciphertext(
                    &id,
                    kernel::GrantGeneration(1),
                    &newer,
                    kernel::UnixMillis(1),
                )
                .await
                .unwrap();
        })
    }));
    h.tokens
        .access_token(&ws(WS), character(), "assets")
        .await
        .unwrap();
    assert_eq!(
        h.sso.refresh_seen.lock().unwrap().as_slice(),
        &["refresh-token-other".to_owned()]
    );
}

// 7. A consent that loses the race with a removal cannot recreate the credential.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn consent_for_a_character_removed_meanwhile_is_undone() {
    let h = harness().await;
    let url = h
        .svc
        .start_consent(&ws(WS), character(), vec!["assets".into()])
        .await
        .unwrap();
    let state = url
        .query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned();
    // The first membership check passes; the character is removed right after it.
    *h.characters.vanish_after.lock().unwrap() = Some(1);
    let err = h
        .svc
        .complete(&state, "code", Some(&ws(WS)))
        .await
        .unwrap_err();
    assert!(matches!(err, GrantError::Rejected(_)));
    assert!(h.store.for_workspace(&ws(WS)).await.unwrap().is_empty());
    assert_eq!(enabled_schedules(&h).await, 0);
    assert!(h.store.pending_purges(None).await.unwrap().is_empty());
}

// Second review round.
#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_new_consent_keeps_the_owed_purge_of_features_it_does_not_enable() {
    let h = harness().await;
    connect(&h).await;
    h.source.fail_purge.store(true, Ordering::SeqCst);
    h.svc
        .disconnect(&ws(WS), &first_grant(&h).await)
        .await
        .unwrap();
    // The removed grant also had a feature the new consent does not ask for.
    sqlx::query("UPDATE grants_pending_purges SET features = 'assets,wallet'")
        .execute(h.db.pool())
        .await
        .unwrap();
    connect(&h).await;
    let owed = h.store.pending_purges(None).await.unwrap();
    assert_eq!(owed.len(), 1);
    assert_eq!(owed[0].features, vec!["wallet".to_owned()]);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn purge_numbers_are_not_reused_after_the_table_empties() {
    let h = harness().await;
    connect(&h).await;
    h.source.fail_purge.store(true, Ordering::SeqCst);
    h.svc
        .disconnect(&ws(WS), &first_grant(&h).await)
        .await
        .unwrap();
    let old = h.store.pending_purges(None).await.unwrap().remove(0);
    h.store.clear_pending_purge(&old).await.unwrap();
    connect(&h).await;
    h.svc
        .disconnect(&ws(WS), &first_grant(&h).await)
        .await
        .unwrap();
    // An attempt that read the old row must not clear the newer one.
    h.store.clear_pending_purge(&old).await.unwrap();
    assert_eq!(h.store.pending_purges(None).await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_sweep_that_read_a_row_before_a_reconnect_leaves_the_new_data_alone() {
    let h = harness().await;
    connect(&h).await;
    // The row a sweep read earlier is still there, but a live grant covers its feature again.
    sqlx::query(
        "INSERT INTO grants_pending_purges (workspace_id, character_id, features, seq) \
         VALUES ($1, $2, 'assets', 999)",
    )
    .bind(WS)
    .bind(i64::try_from(character().get()).unwrap())
    .execute(h.db.pool())
    .await
    .unwrap();
    crate::purge::settle(&h.store, &h.registry, &h.stats, None, None)
        .await
        .unwrap();
    assert_eq!(h.source.purges.load(Ordering::SeqCst), 0);
    assert!(h.store.pending_purges(None).await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_sync_commit_waits_for_a_purge_that_is_running_on_the_same_character() {
    let h = harness().await;
    let id = connect(&h).await;
    // A sweep is purging this character right now.
    let purging = crate::purge::lock_character(&ws(WS), character()).await;
    let runner = h.runner.clone();
    let run = tokio::spawn(async move { runner.run_job(job(&id, 1)).await });
    for _ in 0..50 {
        tokio::task::yield_now().await;
    }
    assert_eq!(h.source.commits.load(Ordering::SeqCst), 0);
    drop(purging);
    run.await.unwrap().unwrap();
    assert_eq!(h.source.commits.load(Ordering::SeqCst), 1);
}
