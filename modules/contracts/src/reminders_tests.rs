//! Private deadline reminders: once per obligation, deadline and threshold.

use std::sync::{Arc, Mutex};

use futures_util::future::BoxFuture;
use kernel::{
    DeliveryBlock, DeliveryFailure, DirectMessage, DiscordUserId, NotificationPermission,
    NotificationPolicy, NotificationSink, PortError, UnixMillis, WorkspaceDiscord, WorkspaceId,
};

use crate::testkit::*;
use crate::{ReminderReport, ReminderRunner, SqliteContractsStore};

const HOUR: i64 = 3_600_000;

struct Sink {
    sent: Mutex<Vec<(DiscordUserId, DirectMessage)>>,
    fail: Mutex<Option<DeliveryFailure>>,
}

impl NotificationSink for Sink {
    fn send_direct(
        &self,
        user: DiscordUserId,
        message: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        let message = message.clone();
        Box::pin(async move {
            if let Some(f) = self.fail.lock().unwrap().clone() {
                return Err(f);
            }
            self.sent.lock().unwrap().push((user, message));
            Ok(())
        })
    }
}

struct Policy {
    permission: Mutex<NotificationPermission>,
    blocked: Mutex<Vec<DeliveryBlock>>,
}

impl NotificationPolicy for Policy {
    fn block(
        &self,
        _user: DiscordUserId,
        reason: DeliveryBlock,
        _at: UnixMillis,
    ) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async move {
            self.blocked.lock().unwrap().push(reason);
            Ok(())
        })
    }
    fn permission(
        &self,
        _user: DiscordUserId,
    ) -> BoxFuture<'_, Result<NotificationPermission, PortError>> {
        Box::pin(async move { Ok(*self.permission.lock().unwrap()) })
    }
}

struct Discord(Mutex<Option<DiscordUserId>>, std::sync::atomic::AtomicBool);

impl WorkspaceDiscord for Discord {
    fn discord_user<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Option<DiscordUserId>, PortError>> {
        Box::pin(async move {
            if self.1.load(std::sync::atomic::Ordering::SeqCst) {
                return Err(PortError::new(
                    kernel::ErrorCategory::TransientInfra,
                    "directory down",
                ));
            }
            Ok(*self.0.lock().unwrap())
        })
    }
}

struct Rig {
    w: World,
    sink: Arc<Sink>,
    policy: Arc<Policy>,
    discord: Arc<Discord>,
    runner: ReminderRunner,
}

async fn rig(enabled: bool) -> Rig {
    let w = world().await;
    let sink = Arc::new(Sink {
        sent: Mutex::default(),
        fail: Mutex::default(),
    });
    let policy = Arc::new(Policy {
        permission: Mutex::new(NotificationPermission::Allowed),
        blocked: Mutex::default(),
    });
    let discord = Arc::new(Discord(
        Mutex::new(Some(DiscordUserId::new(42))),
        Default::default(),
    ));
    let runner = ReminderRunner::new(
        w.store.clone(),
        w.clock.clone(),
        sink.clone(),
        policy.clone(),
        discord.clone(),
        enabled,
    );
    Rig {
        w,
        sink,
        policy,
        discord,
        runner,
    }
}

async fn manual_due_in(r: &Rig, ms: i64) -> String {
    let mut m = manual_courier();
    m.expires_at = Some(UnixMillis(NOW + ms));
    r.w.store
        .insert_manual(&ws(WS), &m, "t", UnixMillis(NOW))
        .await
        .unwrap()
}

fn sent(r: &Rig) -> usize {
    r.sink.sent.lock().unwrap().len()
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn nothing_is_sent_while_the_deadline_is_far_away() {
    let r = rig(true).await;
    manual_due_in(&r, 3 * 24 * HOUR).await;
    assert_eq!(
        r.runner.run_once().await.unwrap(),
        ReminderReport::default()
    );
    assert_eq!(sent(&r), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_reminder_per_threshold_however_often_it_runs() {
    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    let first = r.runner.run_once().await.unwrap();
    assert_eq!((first.sent, first.skipped), (1, 0));
    for _ in 0..3 {
        assert_eq!(
            r.runner.run_once().await.unwrap(),
            ReminderReport::default()
        );
    }
    assert_eq!(sent(&r), 1);
    let (user, message) = r.sink.sent.lock().unwrap()[0].clone();
    assert_eq!(user, DiscordUserId::new(42));
    assert!(message.body.contains("hand-off"));
    assert!(message.body.contains("<t:"));
    let nonce = message.nonce.unwrap();
    assert!(nonce.len() <= 25, "Discord rejected nonce lengths above 25");
    // The tighter threshold gives one more, once.
    r.w.clock.set(UnixMillis(NOW + 19 * HOUR));
    assert_eq!(r.runner.run_once().await.unwrap().sent, 1);
    assert_eq!(r.runner.run_once().await.unwrap().sent, 0);
    assert_eq!(sent(&r), 2);
    assert_ne!(
        r.sink.sent.lock().unwrap()[1].1.nonce.as_ref(),
        Some(&nonce)
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_obligation_inside_both_windows_gets_only_the_tightest_reminder() {
    let r = rig(true).await;
    manual_due_in(&r, HOUR).await;
    assert_eq!(r.runner.run_once().await.unwrap().sent, 1);
    assert_eq!(sent(&r), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_new_deadline_is_a_new_reminder() {
    let r = rig(true).await;
    let mut exchange = exchange(5);
    exchange.expires_at = UnixMillis(NOW + 20 * HOUR);
    r.w.store
        .commit_sync(&commit(NOW, vec![exchange.clone()]))
        .await
        .unwrap();
    assert_eq!(r.runner.run_once().await.unwrap().sent, 1);
    // The same list again: nothing new.
    r.w.store
        .commit_sync(&commit(NOW + 1, vec![exchange.clone()]))
        .await
        .unwrap();
    assert_eq!(r.runner.run_once().await.unwrap().sent, 0);
    // The contract is replaced by one with a later deadline inside the window.
    exchange.expires_at = UnixMillis(NOW + 22 * HOUR);
    r.w.store
        .commit_sync(&commit(NOW + 2, vec![exchange]))
        .await
        .unwrap();
    assert_eq!(r.runner.run_once().await.unwrap().sent, 1);
    assert_eq!(sent(&r), 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn settled_closed_and_expired_obligations_are_not_reminded() {
    let r = rig(true).await;
    let mut done = exchange(1);
    done.status = crate::Status::Finished;
    done.expires_at = UnixMillis(NOW + 20 * HOUR);
    let mut closed = exchange(2);
    closed.status = crate::Status::Closed;
    closed.expires_at = UnixMillis(NOW + 20 * HOUR);
    let mut past = exchange(3);
    past.expires_at = UnixMillis(NOW - HOUR);
    r.w.store
        .commit_sync(&commit(NOW, vec![done, closed, past]))
        .await
        .unwrap();
    let id = manual_due_in(&r, 20 * HOUR).await;
    r.w.store
        .set_manual_status(&ws(WS), &id, crate::Status::Closed, 1, UnixMillis(NOW))
        .await
        .unwrap();
    assert_eq!(
        r.runner.run_once().await.unwrap(),
        ReminderReport::default()
    );
    assert_eq!(sent(&r), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn no_discord_user_or_no_consent_skips_the_reminder_for_good() {
    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    *r.discord.0.lock().unwrap() = None;
    let report = r.runner.run_once().await.unwrap();
    assert_eq!((report.sent, report.skipped), (0, 1));
    // Linking Discord later does not replay the old reminder.
    *r.discord.0.lock().unwrap() = Some(DiscordUserId::new(42));
    assert_eq!(
        r.runner.run_once().await.unwrap(),
        ReminderReport::default()
    );

    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    *r.policy.permission.lock().unwrap() = NotificationPermission::NoConsent;
    assert_eq!(r.runner.run_once().await.unwrap().skipped, 1);
    *r.policy.permission.lock().unwrap() = NotificationPermission::Blocked;
    assert_eq!(sent(&r), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_permanent_discord_failure_blocks_the_user_and_is_not_retried() {
    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    *r.sink.fail.lock().unwrap() = Some(DeliveryFailure::Blocked);
    let report = r.runner.run_once().await.unwrap();
    assert_eq!((report.sent, report.skipped), (0, 1));
    assert_eq!(
        *r.policy.blocked.lock().unwrap(),
        vec![DeliveryBlock::Blocked]
    );
    *r.sink.fail.lock().unwrap() = None;
    assert_eq!(
        r.runner.run_once().await.unwrap(),
        ReminderReport::default()
    );
    assert_eq!(sent(&r), 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_transient_failure_is_retried_by_a_later_run() {
    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    *r.sink.fail.lock().unwrap() = Some(DeliveryFailure::Transient("down".into()));
    let report = r.runner.run_once().await.unwrap();
    assert_eq!((report.sent, report.skipped, report.deferred), (0, 0, 1));
    *r.sink.fail.lock().unwrap() = None;
    assert_eq!(r.runner.run_once().await.unwrap().sent, 1);
    assert_eq!(
        r.runner.run_once().await.unwrap(),
        ReminderReport::default()
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_reminder_that_became_late_is_dropped_not_sent() {
    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    *r.sink.fail.lock().unwrap() = Some(DeliveryFailure::Transient("down".into()));
    r.runner.run_once().await.unwrap();
    *r.sink.fail.lock().unwrap() = None;
    r.w.clock.set(UnixMillis(NOW + 21 * HOUR));
    let report = r.runner.run_once().await.unwrap();
    assert_eq!((report.sent, report.skipped), (0, 1));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_pending_reminder_is_dropped_when_the_contract_vanishes() {
    let r = rig(true).await;
    let mut exchange = exchange(5);
    exchange.expires_at = UnixMillis(NOW + 20 * HOUR);
    r.w.store
        .commit_sync(&commit(NOW, vec![exchange]))
        .await
        .unwrap();
    *r.sink.fail.lock().unwrap() = Some(DeliveryFailure::Transient("down".into()));
    assert_eq!(r.runner.run_once().await.unwrap().deferred, 1);

    r.w.store
        .commit_sync(&commit(NOW + 1, vec![]))
        .await
        .unwrap();
    *r.sink.fail.lock().unwrap() = None;
    let report = r.runner.run_once().await.unwrap();
    assert_eq!((report.sent, report.skipped), (0, 1));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn with_reminders_switched_off_nothing_is_created_or_sent() {
    let r = rig(false).await;
    manual_due_in(&r, 20 * HOUR).await;
    assert_eq!(
        r.runner.run_once().await.unwrap(),
        ReminderReport::default()
    );
    assert_eq!(sent(&r), 0);
    let rows: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM contracts_reminders")
        .fetch_one(r.w.store.pool())
        .await
        .unwrap();
    assert_eq!(rows, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_tighter_window_replaces_a_deferred_early_reminder() {
    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    *r.sink.fail.lock().unwrap() = Some(DeliveryFailure::Transient("down".into()));
    assert_eq!(r.runner.run_once().await.unwrap().deferred, 1);
    r.w.clock.set(UnixMillis(NOW + 19 * HOUR));
    *r.sink.fail.lock().unwrap() = None;

    let report = r.runner.run_once().await.unwrap();
    assert_eq!((report.sent, report.skipped), (1, 1));
    let sent = r.sink.sent.lock().unwrap();
    assert!(sent[0].1.body.contains("less than 2 hours"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn runners_that_claim_at_once_never_take_the_same_reminder() {
    let r = rig(true).await;
    for i in 0..12 {
        let mut m = manual_courier();
        m.title = format!("m{i}");
        m.expires_at = Some(UnixMillis(NOW + 20 * HOUR));
        r.w.store
            .insert_manual(&ws(WS), &m, "t", UnixMillis(NOW))
            .await
            .unwrap();
    }
    r.w.store.enqueue_reminders(UnixMillis(NOW)).await.unwrap();
    let other = SqliteContractsStore::new(r.w.t.another().await);
    let (a, b) = tokio::join!(
        r.w.store.claim_reminders(12, UnixMillis(NOW)),
        other.claim_reminders(12, UnixMillis(NOW)),
    );
    let (a, b) = (a.unwrap(), b.unwrap());
    let mut ids: Vec<_> = a.iter().chain(&b).map(|p| p.id.clone()).collect();
    assert_eq!(ids.len(), 12, "every reminder is claimed exactly once");
    ids.sort();
    ids.dedup();
    assert_eq!(ids.len(), 12, "no reminder was claimed twice");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_claim_expires_and_a_release_gives_the_reminder_back() {
    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    r.w.store.enqueue_reminders(UnixMillis(NOW)).await.unwrap();
    let first =
        r.w.store
            .claim_reminders(10, UnixMillis(NOW))
            .await
            .unwrap();
    assert_eq!(first.len(), 1);
    // Still leased a minute later, free again once the lease has run out.
    let held =
        r.w.store
            .claim_reminders(10, UnixMillis(NOW + 60_000))
            .await
            .unwrap();
    assert!(held.is_empty());
    let later =
        r.w.store
            .claim_reminders(10, UnixMillis(NOW + 11 * 60_000))
            .await
            .unwrap();
    assert_eq!(later.len(), 1);
    r.w.store.release_reminder(&later[0].id).await.unwrap();
    let again =
        r.w.store
            .claim_reminders(10, UnixMillis(NOW + 11 * 60_000))
            .await
            .unwrap();
    assert_eq!(again.len(), 1);
    // A closed reminder is never claimed again.
    r.w.store
        .resolve_reminder(&again[0].id, true, UnixMillis(NOW))
        .await
        .unwrap();
    let none =
        r.w.store
            .claim_reminders(10, UnixMillis(NOW + 99 * 60_000))
            .await
            .unwrap();
    assert!(none.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn two_runners_send_one_message_per_reminder() {
    let r = rig(true).await;
    manual_due_in(&r, 20 * HOUR).await;
    let second = ReminderRunner::new(
        SqliteContractsStore::new(r.w.t.another().await),
        r.w.clock.clone(),
        r.sink.clone(),
        r.policy.clone(),
        r.discord.clone(),
        true,
    );
    let (a, b) = tokio::join!(r.runner.run_once(), second.run_once());
    let (a, b) = (a.unwrap(), b.unwrap());
    assert_eq!(a.sent + b.sent, 1);
    assert_eq!(sent(&r), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_error_mid_batch_releases_every_unfinished_claim() {
    let r = rig(true).await;
    for i in 0..3 {
        let mut m = manual_courier();
        m.title = format!("m{i}");
        m.expires_at = Some(UnixMillis(NOW + 20 * HOUR));
        r.w.store
            .insert_manual(&ws(WS), &m, "t", UnixMillis(NOW))
            .await
            .unwrap();
    }
    r.discord.1.store(true, std::sync::atomic::Ordering::SeqCst);
    assert!(r.runner.run_once().await.is_err());
    // The next run does not wait for the lease to end.
    r.discord
        .1
        .store(false, std::sync::atomic::Ordering::SeqCst);
    assert_eq!(r.runner.run_once().await.unwrap().sent, 3);
}
