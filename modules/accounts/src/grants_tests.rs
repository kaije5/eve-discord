//! The grants hooks of the accounts service: who is told when a character leaves a workspace and
//! what runs when an account is deleted. The grants module itself is replaced by `FakeGrants`.

use std::sync::atomic::Ordering;

use kernel::{DiscordUserId, EveCharacterId, WorkspaceId};
use secrecy::ExposeSecret;

use crate::testkit::*;
use crate::{AccountStore, AccountsError, IdentityClaim, WebSession, WebSignInOutcome};

fn u(n: u64) -> DiscordUserId {
    DiscordUserId::new(n)
}

fn claim(id: u64, name: &str, owner: &str) -> IdentityClaim {
    IdentityClaim {
        character_id: EveCharacterId::new(id),
        name: name.into(),
        owner_hash: Some(owner.into()),
    }
}

fn state_of(url: &url::Url) -> String {
    url.query_pairs()
        .find(|(k, _)| k == "state")
        .unwrap()
        .1
        .into_owned()
}

/// Links `claim` to Discord user `user` through the real login flow.
async fn link(h: &Harness, user: u64, who: IdentityClaim) {
    h.identity.set(Ok(who));
    let state = state_of(&h.svc.begin_login(u(user)).await.unwrap());
    h.svc.complete_login(&state, "code").await.unwrap();
}

async fn workspace_of(h: &Harness, user: u64) -> WorkspaceId {
    h.store
        .discord_workspace(u(user))
        .await
        .unwrap()
        .expect("the user has a workspace")
}

async fn web_sign_in(h: &Harness, who: IdentityClaim) -> Result<WebSession, AccountsError> {
    h.identity.set(Ok(who));
    let start = h.svc.begin_web_login(None).await?;
    let state = state_of(&start.url);
    h.svc
        .complete_web_login(&state, "code", start.binding.expose_secret())
        .await
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn logout_notifies_removal_listeners_for_every_character() {
    let h = harness_with_grants().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    link(&h, 1, claim(6, "Six", "B")).await;
    let workspace = workspace_of(&h, 1).await;
    assert_eq!(h.svc.logout(u(1)).await.unwrap(), 2);
    let mut removed = h.grants.removed.lock().unwrap().clone();
    removed.sort_by_key(|(_, c)| *c);
    assert_eq!(removed, vec![(workspace.clone(), 5), (workspace, 6)]);
    assert!(h.store.characters(u(1)).await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failing_removal_hook_leaves_the_removal_pending_and_logout_can_be_repeated() {
    let h = harness_with_grants().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    let workspace = workspace_of(&h, 1).await;
    h.grants.fail_removal.store(true, Ordering::SeqCst);
    assert!(h.svc.logout(u(1)).await.is_err());
    // The characters are unlinked at once (so a consent finishing now sees them gone) and the
    // removal is kept until every listener has run.
    assert!(h.store.characters(u(1)).await.unwrap().is_empty());
    assert_eq!(h.store.pending_removals().await.unwrap().len(), 1);
    h.grants.fail_removal.store(false, Ordering::SeqCst);
    assert_eq!(h.svc.logout(u(1)).await.unwrap(), 0);
    assert_eq!(
        h.grants.removed.lock().unwrap().clone(),
        // The fake records every attempt: the failed one and the retry.
        vec![(workspace.clone(), 5), (workspace, 5)]
    );
    assert!(h.store.pending_removals().await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn transferred_sign_in_notifies_old_workspace_listener() {
    let h = harness_with_grants().await;
    let first = web_sign_in(&h, claim(5, "Five", "A")).await.unwrap();
    assert_eq!(first.outcome, WebSignInOutcome::NewWorkspace);
    // The same owner signing in again is not a removal.
    let again = web_sign_in(&h, claim(5, "Five", "A")).await.unwrap();
    assert_eq!(again.outcome, WebSignInOutcome::Existing);
    assert!(h.grants.removed.lock().unwrap().is_empty());
    // A different owner means the character changed accounts.
    let moved = web_sign_in(&h, claim(5, "Five", "B")).await.unwrap();
    assert_eq!(moved.outcome, WebSignInOutcome::Transferred);
    assert_ne!(moved.workspace, first.workspace);
    assert_eq!(
        h.grants.removed.lock().unwrap().clone(),
        vec![(first.workspace, 5)]
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failing_hook_does_not_lose_the_transfer_cleanup() {
    let h = harness_with_grants().await;
    let first = web_sign_in(&h, claim(5, "Five", "A")).await.unwrap();
    h.grants.fail_removal.store(true, Ordering::SeqCst);
    // The transfer itself succeeds and is recorded durably.
    let moved = web_sign_in(&h, claim(5, "Five", "B")).await.unwrap();
    assert_eq!(moved.outcome, WebSignInOutcome::Transferred);
    assert_eq!(h.store.pending_removals().await.unwrap().len(), 1);
    // The next sign-in finds the character already in its new workspace (`Existing`), and
    // still runs the cleanup the earlier attempt could not finish.
    h.grants.fail_removal.store(false, Ordering::SeqCst);
    let again = web_sign_in(&h, claim(5, "Five", "B")).await.unwrap();
    assert_eq!(again.outcome, WebSignInOutcome::Existing);
    assert_eq!(
        h.grants.removed.lock().unwrap().clone(),
        vec![(first.workspace.clone(), 5), (first.workspace, 5)]
    );
    assert!(h.store.pending_removals().await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn pending_removals_can_be_run_at_start_up() {
    let h = harness_with_grants().await;
    web_sign_in(&h, claim(5, "Five", "A")).await.unwrap();
    h.grants.fail_removal.store(true, Ordering::SeqCst);
    web_sign_in(&h, claim(5, "Five", "B")).await.unwrap();
    assert!(h.svc.run_pending_removals().await.is_err());
    h.grants.fail_removal.store(false, Ordering::SeqCst);
    h.svc.run_pending_removals().await.unwrap();
    assert!(h.store.pending_removals().await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_character_sold_and_linked_through_discord_notifies_the_old_workspace() {
    let h = harness_with_grants().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    let old = workspace_of(&h, 1).await;
    // Another player proves control with a different owner: the character moves.
    link(&h, 2, claim(5, "Five", "B")).await;
    assert_ne!(workspace_of(&h, 2).await, old);
    assert_eq!(h.grants.removed.lock().unwrap().clone(), vec![(old, 5)]);
    assert!(h.store.pending_removals().await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn delete_account_runs_workspace_erasers_before_and_after_own_rows() {
    let h = harness_with_grants().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    let workspace = workspace_of(&h, 1).await;
    *h.grants.erase_rows.lock().unwrap() = 3;
    // 1 character + 1 user row + 3 rows from each of the two eraser runs.
    assert_eq!(h.svc.delete_account(u(1)).await.unwrap(), 8);
    assert_eq!(
        h.grants.erased.lock().unwrap().clone(),
        vec![(workspace.clone(), true), (workspace, false)]
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn delete_account_keeps_the_account_when_a_workspace_eraser_fails() {
    let h = harness_with_grants().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    h.grants.fail_erase.store(true, Ordering::SeqCst);
    assert!(h.svc.delete_account(u(1)).await.is_err());
    assert!(h.store.user(u(1)).await.unwrap().is_some());
    h.grants.fail_erase.store(false, Ordering::SeqCst);
    h.svc.delete_account(u(1)).await.unwrap();
    assert!(h.store.user(u(1)).await.unwrap().is_none());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn with_grants_absent_nothing_is_notified_and_nothing_changes() {
    let h = harness().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    assert_eq!(h.svc.logout(u(1)).await.unwrap(), 1);
    web_sign_in(&h, claim(6, "Six", "A")).await.unwrap();
    web_sign_in(&h, claim(6, "Six", "B")).await.unwrap();
    h.svc.delete_account(u(1)).await.unwrap();
    assert!(h.grants.removed.lock().unwrap().is_empty());
    assert!(h.grants.erased.lock().unwrap().is_empty());
    assert!(h.svc.grants().is_none());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn removals_stay_pending_while_grants_are_off() {
    let h = harness().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    h.svc.logout(u(1)).await.unwrap();
    h.svc.run_pending_removals().await.unwrap();
    // No listener could act, so the record waits for a start with grants on.
    assert_eq!(h.store.pending_removals().await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn account_characters_report_the_stored_owner_for_the_workspace_only() {
    use crate::AccountCharacters;
    use kernel::WorkspaceCharacters;
    let h = harness().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    link(&h, 2, claim(7, "Seven", "C")).await;
    let mine = workspace_of(&h, 1).await;
    let theirs = workspace_of(&h, 2).await;
    let characters = AccountCharacters::new(h.store.clone());
    assert_eq!(
        characters
            .owner_of(&mine, EveCharacterId::new(5))
            .await
            .unwrap(),
        Some(Some("A".to_owned()))
    );
    // A character of someone else's workspace, or an unknown one, is not in this workspace.
    assert_eq!(
        characters
            .owner_of(&mine, EveCharacterId::new(7))
            .await
            .unwrap(),
        None
    );
    assert_eq!(
        characters
            .owner_of(&theirs, EveCharacterId::new(5))
            .await
            .unwrap(),
        None
    );
    assert_eq!(
        characters
            .owner_of(&mine, EveCharacterId::new(999))
            .await
            .unwrap(),
        None
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_workspace_discord_user_is_answered_only_for_that_workspace() {
    use crate::AccountCharacters;
    use kernel::WorkspaceDiscord;
    let h = harness().await;
    link(&h, 1, claim(5, "Five", "A")).await;
    let mine = workspace_of(&h, 1).await;
    let characters = AccountCharacters::new(h.store.clone());
    assert_eq!(characters.discord_user(&mine).await.unwrap(), Some(u(1)));
    let stranger: WorkspaceId = "cccccccccccccccccccccccccccccccc".parse().unwrap();
    assert_eq!(characters.discord_user(&stranger).await.unwrap(), None);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_character_linked_before_owners_were_kept_has_an_unknown_owner() {
    use crate::AccountCharacters;
    use kernel::WorkspaceCharacters;
    let h = harness().await;
    h.identity.set(Ok(IdentityClaim {
        character_id: EveCharacterId::new(5),
        name: "Five".into(),
        owner_hash: None,
    }));
    let state = state_of(&h.svc.begin_login(u(1)).await.unwrap());
    h.svc.complete_login(&state, "code").await.unwrap();
    let workspace = workspace_of(&h, 1).await;
    let characters = AccountCharacters::new(h.store.clone());
    assert_eq!(
        characters
            .owner_of(&workspace, EveCharacterId::new(5))
            .await
            .unwrap(),
        Some(None)
    );
}

// Modules that keep per-workspace data of their own (inventory) are told even when grants are off.

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn workspace_modules_are_told_about_removals_without_grants() {
    let h = harness_with_workspace_modules(false).await;
    link(&h, 1, claim(5, "Five", "A")).await;
    let workspace = workspace_of(&h, 1).await;
    assert_eq!(h.svc.logout(u(1)).await.unwrap(), 1);
    assert_eq!(
        h.grants.removed.lock().unwrap().clone(),
        vec![(workspace, 5)]
    );
    // Grants are off, so the record waits for a start with grants on (their credentials).
    assert_eq!(h.store.pending_removals().await.unwrap().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn workspace_modules_are_erased_on_delete_without_grants() {
    let h = harness_with_workspace_modules(false).await;
    link(&h, 1, claim(5, "Five", "A")).await;
    let workspace = workspace_of(&h, 1).await;
    h.svc.delete_account(u(1)).await.unwrap();
    assert_eq!(
        h.grants.erased.lock().unwrap().clone(),
        vec![(workspace.clone(), true), (workspace, false)]
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failing_workspace_module_hook_leaves_the_removal_pending_with_grants_on() {
    let h = harness_with_workspace_modules(true).await;
    link(&h, 1, claim(5, "Five", "A")).await;
    h.grants.fail_removal.store(true, Ordering::SeqCst);
    assert!(h.svc.logout(u(1)).await.is_err());
    assert_eq!(h.store.pending_removals().await.unwrap().len(), 1);
    h.grants.fail_removal.store(false, Ordering::SeqCst);
    h.svc.run_pending_removals().await.unwrap();
    assert!(h.store.pending_removals().await.unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failing_workspace_module_eraser_keeps_the_account() {
    let h = harness_with_workspace_modules(false).await;
    link(&h, 1, claim(5, "Five", "A")).await;
    h.grants.fail_erase.store(true, Ordering::SeqCst);
    assert!(h.svc.delete_account(u(1)).await.is_err());
    assert!(h.store.user(u(1)).await.unwrap().is_some());
}
