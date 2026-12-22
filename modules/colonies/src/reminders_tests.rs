//! Extractor reminders: one per extractor, expiry and lead; restarts and replays never resend.

use std::sync::{Arc, Mutex};

use futures_util::future::BoxFuture;
use kernel::{
    DeliveryBlock, DeliveryFailure, DirectMessage, DiscordUserId, ManualClock,
    NotificationPermission, NotificationPolicy, NotificationSink, PortError, UnixMillis,
    WorkspaceDiscord, WorkspaceId,
};

use crate::testkit::{
    at, character, layout, test_db, ws, TestDb, CHARACTER, HOUR, NOW, PLANET, WS,
};
use crate::{ColoniesStore, ReminderReport, ReminderRunner};

struct Sink(Mutex<Vec<DirectMessage>>);

impl NotificationSink for Sink {
    fn send_direct(
        &self,
        _user: DiscordUserId,
        message: &DirectMessage,
    ) -> BoxFuture<'_, Result<(), DeliveryFailure>> {
        let message = message.clone();
        Box::pin(async move {
            self.0.lock().unwrap().push(message);
            Ok(())
        })
    }
}

struct Policy;

impl NotificationPolicy for Policy {
    fn block(
        &self,
        _user: DiscordUserId,
        _reason: DeliveryBlock,
        _at: UnixMillis,
    ) -> BoxFuture<'_, Result<(), PortError>> {
        Box::pin(async { Ok(()) })
    }
    fn permission(
        &self,
        _user: DiscordUserId,
    ) -> BoxFuture<'_, Result<NotificationPermission, PortError>> {
        Box::pin(async { Ok(NotificationPermission::Allowed) })
    }
}

struct Discord;

impl WorkspaceDiscord for Discord {
    fn discord_user<'a>(
        &'a self,
        _w: &'a WorkspaceId,
    ) -> BoxFuture<'a, Result<Option<DiscordUserId>, PortError>> {
        Box::pin(async { Ok(Some(DiscordUserId::new(42))) })
    }
}

struct Rig {
    t: TestDb,
    store: ColoniesStore,
    clock: Arc<ManualClock>,
    sink: Arc<Sink>,
}

impl Rig {
    async fn new() -> Self {
        let t = test_db().await;
        Self {
            store: ColoniesStore::new(t.db.clone()),
            t,
            clock: Arc::new(ManualClock::new(NOW)),
            sink: Arc::new(Sink(Mutex::default())),
        }
    }

    /// A fresh runner over the same database and sink: what a process restart looks like.
    fn runner(&self, enabled: bool) -> ReminderRunner {
        ReminderRunner::new(
            self.store.clone(),
            self.clock.clone(),
            self.sink.clone(),
            Arc::new(Policy),
            Arc::new(Discord),
            enabled,
        )
    }

    async fn commit(&self, expiry: UnixMillis) {
        self.store
            .commit_layouts(
                &ws(WS),
                character(),
                &[layout(PLANET, Some(expiry))],
                self.clock_now(),
                self.clock_now(),
            )
            .await
            .unwrap();
    }

    fn clock_now(&self) -> UnixMillis {
        use kernel::Clock;
        self.clock.now()
    }

    fn sent(&self) -> usize {
        self.sink.0.lock().unwrap().len()
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn due_reminder_is_sent_once() {
    let r = Rig::new().await;
    // 1 h left: the 2 h reminder is due; the 24 h one lapsed behind it and is closed unsent.
    r.commit(at(HOUR)).await;
    let report = r.runner(true).run_once().await.unwrap();
    assert_eq!(
        report,
        ReminderReport {
            sent: 1,
            skipped: 1,
            deferred: 0
        }
    );
    assert_eq!(
        r.runner(true).run_once().await.unwrap(),
        ReminderReport::default()
    );
    assert_eq!(r.sent(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn restart_after_send_does_not_resend() {
    let r = Rig::new().await;
    r.commit(at(HOUR)).await;
    r.runner(true).run_once().await.unwrap();
    // The process restarts (new runner) and the same layout is synced again.
    r.commit(at(HOUR)).await;
    r.runner(true).run_once().await.unwrap();
    assert_eq!(r.sent(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn restarted_extractor_never_sends_the_old_reminder() {
    let r = Rig::new().await;
    r.commit(at(30 * HOUR)).await;
    // Still 30 h out: nothing due yet.
    assert_eq!(
        r.runner(true).run_once().await.unwrap(),
        ReminderReport::default()
    );
    // The pilot restarts the extractor for another two days; later the old expiry passes.
    r.commit(at(78 * HOUR)).await;
    r.clock.set(at(29 * HOUR));
    let report = r.runner(true).run_once().await.unwrap();
    assert_eq!(r.sent(), 0, "{report:?}");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn expired_reminder_is_closed_unsent() {
    let r = Rig::new().await;
    r.commit(at(HOUR)).await;
    r.clock.set(at(2 * HOUR));
    let report = r.runner(true).run_once().await.unwrap();
    assert_eq!(report.sent, 0);
    assert_eq!(r.sent(), 0);
    let pending: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM colonies_reminders WHERE state = 'pending'")
            .fetch_one(r.t.db.pool())
            .await
            .unwrap();
    assert_eq!(pending, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn disabled_runner_sends_nothing_and_changes_nothing() {
    let r = Rig::new().await;
    r.commit(at(HOUR)).await;
    assert_eq!(
        r.runner(false).run_once().await.unwrap(),
        ReminderReport::default()
    );
    assert_eq!(r.sent(), 0);
    let pending: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM colonies_reminders WHERE state = 'pending'")
            .fetch_one(r.t.db.pool())
            .await
            .unwrap();
    assert_eq!(pending, 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn stopping_reminders_keeps_confirmed_pickups() {
    let r = Rig::new().await;
    r.commit(at(HOUR)).await;
    sqlx::query(
        "INSERT INTO colonies_pickups (pickup_id, workspace_id, character_id, planet_id, type_id,
             proposed_amount, proposed_basis, state, collected, confirm_key, proposed_at, confirmed_at)
         VALUES ('22222222222222222222222222222222', $1, $2, $3, 2268, 100, 'assumed',
                 'confirmed', 90, 'k1', 0, 1)",
    )
    .bind(WS)
    .bind(i64::try_from(CHARACTER).unwrap())
    .bind(i64::try_from(PLANET).unwrap())
    .execute(r.t.db.pool())
    .await
    .unwrap();
    // Reminders stop (switched off), time passes past the expiry, they come back on.
    r.runner(false).run_once().await.unwrap();
    r.clock.set(at(3 * HOUR));
    r.runner(true).run_once().await.unwrap();
    let collected: Vec<(String, i64)> =
        sqlx::query_as("SELECT state, collected FROM colonies_pickups")
            .fetch_all(r.t.db.pool())
            .await
            .unwrap();
    assert_eq!(collected, vec![("confirmed".to_owned(), 90)]);
}
