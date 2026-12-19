//! Service and evaluator tests against a real migrated PostgreSQL database (`TEST_POSTGRES_URL`) and fake ports.

use std::sync::Arc;
use std::time::Duration;

use kernel::{
    Clock, Isk, MarketId, NotificationPermission, PriceSide, RegionId, Scope, TypeId, UnixMillis,
};
use rust_decimal::Decimal;

use crate::testkit::{ctx, market, rig, user, Rig, FORGE, JITA, START};
use crate::{AlertError, AlertId, AlertSpec, Direction, Evaluator, Phase, Status, Threshold};

fn price_spec(threshold: i64, direction: Direction, repeat: bool) -> AlertSpec {
    AlertSpec {
        market: market(),
        scope: Scope::Region,
        side: PriceSide::Sell,
        threshold: Threshold::absolute(Isk::from_hundredths(threshold), direction).unwrap(),
        repeat,
    }
}

fn average_spec(percent: i64, direction: Direction, days: u32) -> AlertSpec {
    AlertSpec {
        market: market(),
        scope: Scope::Region,
        side: PriceSide::Sell,
        threshold: Threshold::percentage(Decimal::from(percent), direction, days).unwrap(),
        repeat: true,
    }
}

async fn count(r: &Rig, sql: &'static str) -> i64 {
    sqlx::query_scalar(sql)
        .fetch_one(r.t.db.pool())
        .await
        .unwrap()
}

async fn events(r: &Rig) -> Vec<(i64, String, String)> {
    sqlx::query_as("SELECT alert_id, outcome, delivery FROM market_alerts_events ORDER BY event_id")
        .fetch_all(r.t.db.pool())
        .await
        .unwrap()
}

async fn status(r: &Rig, id: AlertId) -> String {
    sqlx::query_scalar("SELECT status FROM market_alerts_alerts WHERE alert_id = $1")
        .bind(id.0)
        .fetch_one(r.t.db.pool())
        .await
        .unwrap()
}

async fn evaluate(r: &Rig) -> crate::EvaluationReport {
    r.evaluator
        .evaluate_market(market(), &ctx(r.clock.clone()))
        .await
        .unwrap()
}

// ---- management ----

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn create_holds_the_market_and_queues_a_first_evaluation() {
    let r = rig().await;
    let id = r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    assert_eq!(r.demand.holders().len(), 1);
    assert_eq!(r.demand.holders().values().next(), Some(&market()));
    let (queue, key): (String, String) =
        sqlx::query_as("SELECT queue, idempotency_key FROM outbox")
            .fetch_one(r.t.db.pool())
            .await
            .unwrap();
    assert_eq!(queue, "jobs:alerts:evaluate");
    assert_eq!(key, format!("alert-created:{}", id.0));
    assert_eq!(r.service.active_count(user(1)).await.unwrap(), 1);
    let counter = crate::AlertCounter(r.t.db.clone());
    assert_eq!(counter.active_for_user(user(1)).await.unwrap(), 1);
    assert_eq!(counter.active_for_user(user(2)).await.unwrap(), 0);

    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    let list = r.service.list(user(1)).await.unwrap();
    assert_eq!(list.len(), 1);
    assert_eq!(list[0].item_name, "Tritanium");
    assert_eq!(list[0].region_name, "The Forge");
    assert_eq!(list[0].price.price, Some(Isk::from_hundredths(150)));
    assert_eq!(list[0].alert.status, Status::Active);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn invalid_input_creates_nothing() {
    let r = rig().await;
    let mut bad_period = average_spec(10, Direction::Above, 7);
    bad_period.threshold = Threshold::percentage(Decimal::from(10), Direction::Above, 8).unwrap();
    let mut unknown_item = price_spec(100, Direction::Above, true);
    unknown_item.market.type_id = TypeId::new(999);
    let mut not_marketable = price_spec(100, Direction::Above, true);
    not_marketable.market.type_id = TypeId::new(25);
    let mut unknown_station = price_spec(100, Direction::Above, true);
    unknown_station.scope = Scope::Location(60_000_001);
    let mut wrong_region = price_spec(100, Direction::Above, true);
    wrong_region.market.region = RegionId::new(10_000_043);
    wrong_region.scope = Scope::Location(JITA);
    let mut unknown_region = price_spec(100, Direction::Above, true);
    unknown_region.market.region = RegionId::new(1);
    for spec in [
        bad_period,
        unknown_item,
        not_marketable,
        unknown_station,
        wrong_region,
        unknown_region,
    ] {
        let err = r.service.create(user(1), spec).await.unwrap_err();
        assert_eq!(err.category(), kernel::ErrorCategory::Validation, "{err}");
    }
    assert_eq!(
        count(&r, "SELECT COUNT(*) FROM market_alerts_alerts").await,
        0
    );
    assert!(r.demand.holders().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn structures_are_accepted_by_id() {
    let r = rig().await;
    let mut spec = price_spec(100, Direction::Above, true);
    spec.scope = Scope::Location(1_035_466_617_946);
    let id = r.service.create(user(1), spec).await.unwrap();
    let list = r.service.list(user(1)).await.unwrap();
    assert_eq!(list[0].alert.id, id);
    assert_eq!(list[0].location_name, None);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn the_per_user_limit_holds_under_concurrent_creates() {
    let r = Arc::new(rig().await);
    let mut tasks = Vec::new();
    for _ in 0..8 {
        let r = Arc::clone(&r);
        tasks.push(tokio::spawn(async move {
            r.service
                .create(user(1), price_spec(100, Direction::Above, true))
                .await
        }));
    }
    let mut ok = 0;
    for t in tasks {
        match t.await.unwrap() {
            Ok(_) => ok += 1,
            Err(AlertError::LimitReached(3)) => {}
            Err(other) => panic!("unexpected {other}"),
        }
    }
    assert_eq!(ok, 3);
    assert_eq!(
        r.demand.holders().len(),
        3,
        "refused creates released their hold"
    );
    // Other users have their own limit.
    r.service
        .create(user(2), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn other_users_cannot_see_or_change_an_alert() {
    let r = rig().await;
    let id = r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    assert!(r.service.list(user(2)).await.unwrap().is_empty());
    assert!(r.service.choices(user(2)).await.unwrap().is_empty());
    for result in [
        r.service.pause(user(2), id).await,
        r.service.resume(user(2), id).await,
        r.service.delete(user(2), id).await,
    ] {
        assert_eq!(result, Err(AlertError::NotFound));
    }
    assert_eq!(status(&r, id).await, "active");
    assert_eq!(r.demand.holders().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn pause_resume_and_delete_follow_the_lifecycle_and_the_demand() {
    let r = rig().await;
    let id = r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    evaluate(&r).await;

    r.service.pause(user(1), id).await.unwrap();
    assert!(r.demand.holders().is_empty());
    assert_eq!(
        r.service.pause(user(1), id).await,
        Err(AlertError::WrongState("paused"))
    );
    assert_eq!(r.service.active_count(user(1)).await.unwrap(), 0);

    *r.demand.fail_next_hold.lock().unwrap() = true;
    assert!(r.service.resume(user(1), id).await.is_err());
    assert!(r.demand.holders().is_empty());
    r.service.resume(user(1), id).await.unwrap();
    assert_eq!(r.demand.holders().len(), 1);
    let list = r.service.list(user(1)).await.unwrap();
    assert_eq!(list[0].alert.state.phase, Phase::Unknown, "resume re-arms");
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM outbox WHERE idempotency_key LIKE 'alert-resumed:%'"
        )
        .await,
        1
    );

    r.service.delete(user(1), id).await.unwrap();
    assert!(r.demand.holders().is_empty());
    assert!(r.service.list(user(1)).await.unwrap().is_empty());
    assert_eq!(
        r.service.delete(user(1), id).await,
        Err(AlertError::NotFound)
    );
    assert_eq!(
        count(&r, "SELECT COUNT(*) FROM market_alerts_events").await,
        1,
        "the event history stays after deletion"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failed_hold_creates_nothing() {
    let r = rig().await;
    *r.demand.fail_next_hold.lock().unwrap() = true;
    let err = r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap_err();
    assert_eq!(err.category(), kernel::ErrorCategory::TransientInfra);
    assert_eq!(
        count(&r, "SELECT COUNT(*) FROM market_alerts_alerts").await,
        0
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failed_insert_releases_the_hold() {
    let r = rig().await;
    crate::testkit::trigger(
        &r.t.db,
        "refuse_alert",
        "market_alerts_alerts",
        "INSERT",
        None,
        false,
    )
    .await;
    assert!(r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .is_err());
    assert!(r.demand.holders().is_empty());
    assert_eq!(count(&r, "SELECT COUNT(*) FROM outbox").await, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn reconcile_repairs_demand_after_a_crash_between_the_two_commits() {
    let r = rig().await;
    let a = r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    let b = r
        .service
        .create(user(1), price_spec(200, Direction::Above, true))
        .await
        .unwrap();
    // Crash after the pause committed but before the release: the hold leaks.
    *r.demand.fail_next_release.lock().unwrap() = true;
    assert!(r.service.pause(user(1), a).await.is_err());
    assert_eq!(status(&r, a).await, "paused");
    // A hold left by a create that crashed before its insert, and a lost hold of an active alert.
    r.demand
        .holders
        .lock()
        .unwrap()
        .insert("market-alerts:orphan".into(), market());
    let b_holder = r
        .service
        .list(user(1))
        .await
        .unwrap()
        .into_iter()
        .find(|s| s.alert.id == b)
        .unwrap()
        .alert
        .holder();
    r.demand.holders.lock().unwrap().remove(&b_holder);
    // Another module's hold is left alone.
    r.demand
        .holders
        .lock()
        .unwrap()
        .insert("other:1".into(), market());

    let skipped = r.sync.reconcile().await.unwrap();
    assert!(skipped.is_empty());
    let holders: Vec<String> = r.demand.holders().into_keys().collect();
    assert_eq!(holders, vec![b_holder, "other:1".to_owned()]);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_pause_and_resume_converge_to_the_final_status() {
    let r = Arc::new(rig().await);
    let id = r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    for _ in 0..10 {
        let (a, b) = (Arc::clone(&r), Arc::clone(&r));
        let pause = tokio::spawn(async move { a.service.pause(user(1), id).await });
        let resume = tokio::spawn(async move { b.service.resume(user(1), id).await });
        let _ = pause.await.unwrap();
        let _ = resume.await.unwrap();
        let active = status(&r, id).await == "active";
        assert_eq!(r.demand.holders().len(), usize::from(active));
    }
}

// ---- evaluation ----

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn price_alert_triggers_once_per_crossing_with_cooldown() {
    let r = rig().await;
    let id = r
        .service
        .create(user(1), price_spec(17_500_000, Direction::Above, true))
        .await
        .unwrap();
    let mut at = START;
    let mut step = |price: i64| {
        at += 1;
        r.view.set_price(PriceSide::Sell, Some(price), at, true);
    };
    step(17_000_000);
    assert_eq!(evaluate(&r).await.triggered, 0);
    step(17_500_000);
    assert_eq!(evaluate(&r).await.triggered, 1, "inclusive threshold");
    assert_eq!(r.evaluator.counts().triggered, 1);
    // Duplicate delivery of the same event, then a still-met price: nothing new.
    assert_eq!(evaluate(&r).await.triggered, 0);
    step(18_000_000);
    assert_eq!(evaluate(&r).await.triggered, 0);
    // Clears, crosses again inside the 30-minute cooldown: recorded, not notified.
    step(16_000_000);
    evaluate(&r).await;
    step(18_000_000);
    assert_eq!(evaluate(&r).await.suppressed, 1);
    // Must clear again; after the cooldown the next crossing triggers.
    r.clock.advance(Duration::from_secs(1801));
    step(18_000_000);
    assert_eq!(
        evaluate(&r).await.triggered,
        0,
        "still met since the suppressed crossing"
    );
    step(16_000_000);
    evaluate(&r).await;
    step(18_000_000);
    assert_eq!(evaluate(&r).await.triggered, 1);
    assert_eq!(
        events(&r).await,
        vec![
            (id.0, "triggered".into(), "pending".into()),
            (id.0, "cooldown".into(), "suppressed_cooldown".into()),
            (id.0, "triggered".into(), "pending".into()),
        ]
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn missing_consent_and_blocked_delivery_are_recorded_and_never_sent_later() {
    let r = rig().await;
    r.policy
        .0
        .lock()
        .unwrap()
        .insert(1, NotificationPermission::NoConsent);
    r.policy
        .0
        .lock()
        .unwrap()
        .insert(2, NotificationPermission::Blocked);
    r.service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.service
        .create(user(2), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    evaluate(&r).await;
    let deliveries: Vec<String> = events(&r).await.into_iter().map(|e| e.2).collect();
    assert_eq!(
        deliveries,
        vec![
            "suppressed_no_consent".to_owned(),
            "suppressed_blocked".to_owned()
        ]
    );
    // Consent arrives later: no burst of old alerts.
    r.policy.0.lock().unwrap().clear();
    r.view
        .set_price(PriceSide::Sell, Some(160), START + 1, true);
    evaluate(&r).await;
    assert_eq!(events(&r).await.len(), 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn missing_and_stale_data_never_trigger_or_rearm() {
    let r = rig().await;
    r.service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, None, START, true);
    assert_eq!(evaluate(&r).await.skipped, 1);
    r.view
        .set_price(PriceSide::Sell, Some(150), START + 1, false);
    assert_eq!(evaluate(&r).await.skipped, 1);
    assert!(events(&r).await.is_empty());
    r.view
        .set_price(PriceSide::Sell, Some(150), START + 2, true);
    assert_eq!(evaluate(&r).await.triggered, 1);
    // A stale low price does not re-arm the alert.
    r.view
        .set_price(PriceSide::Sell, Some(50), START + 3, false);
    evaluate(&r).await;
    r.view
        .set_price(PriceSide::Sell, Some(150), START + 4, true);
    r.clock.advance(Duration::from_secs(3600));
    assert_eq!(evaluate(&r).await.triggered, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn older_observations_are_rejected() {
    let r = rig().await;
    r.service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.view
        .set_price(PriceSide::Sell, Some(150), START + 10, true);
    assert_eq!(evaluate(&r).await.triggered, 1);
    r.clock.advance(Duration::from_secs(3600));
    // An older snapshot (served late) showing a clear, then the newer met one again.
    r.view.set_price(PriceSide::Sell, Some(50), START + 5, true);
    assert_eq!(evaluate(&r).await.skipped, 1);
    r.view
        .set_price(PriceSide::Sell, Some(150), START + 10, true);
    assert_eq!(evaluate(&r).await.triggered, 0);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_history_change_cannot_rearm_a_crossing() {
    check_history_race(false).await;
    check_history_race(true).await;
}

async fn check_history_race(already_met: bool) {
    let r = rig().await;
    r.service
        .create(user(1), average_spec(15, Direction::Above, 7))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(115), START, true);
    r.view.set_baseline(7, 110);
    if already_met {
        r.view.set_baseline(7, 99);
        assert_eq!(evaluate(&r).await.triggered, 1);
        r.view.set_baseline(7, 110);
    }
    let (ready, waiting) = tokio::sync::oneshot::channel();
    let (resume, paused) = tokio::sync::oneshot::channel();
    *r.view.pause_read.lock().unwrap() = Some((ready, paused));
    tokio::join!(evaluate(&r), async {
        waiting.await.unwrap();
        r.view.set_baseline(7, 100);
        assert_eq!(evaluate(&r).await.triggered, usize::from(!already_met));
        resume.send(()).unwrap();
    });
    evaluate(&r).await;
    assert_eq!(events(&r).await.len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_new_baseline_reevaluates_with_the_same_snapshot() {
    let r = rig().await;
    r.service
        .create(user(1), average_spec(15, Direction::Above, 7))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(115), START, true);
    assert_eq!(evaluate(&r).await.skipped, 1, "no baseline yet");
    r.view.set_baseline(7, 110);
    assert_eq!(evaluate(&r).await.triggered, 0);
    // The next day's average drops; the order snapshot is unchanged.
    r.view.set_baseline(7, 100);
    assert_eq!(evaluate(&r).await.triggered, 1);
    let (baseline, deviation): (Option<i64>, Option<String>) =
        sqlx::query_as("SELECT baseline, deviation FROM market_alerts_events")
            .fetch_one(r.t.db.pool())
            .await
            .unwrap();
    assert_eq!(baseline, Some(100));
    assert_eq!(deviation.as_deref(), Some("15"));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn one_time_alert_completes_and_releases_its_market() {
    let r = rig().await;
    let id = r
        .service
        .create(user(1), price_spec(100, Direction::Below, false))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(90), START, true);
    assert_eq!(evaluate(&r).await.triggered, 1);
    assert_eq!(status(&r, id).await, "completed");
    assert!(r.demand.holders().is_empty());
    assert_eq!(r.service.active_count(user(1)).await.unwrap(), 0);
    r.view
        .set_price(PriceSide::Sell, Some(200), START + 1, true);
    evaluate(&r).await;
    r.view.set_price(PriceSide::Sell, Some(90), START + 2, true);
    assert_eq!(
        evaluate(&r).await.evaluated,
        0,
        "completed alerts are not evaluated"
    );
    assert_eq!(
        r.service.resume(user(1), id).await,
        Err(AlertError::WrongState("completed"))
    );
    r.service.delete(user(1), id).await.unwrap();
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn paused_alerts_are_not_evaluated() {
    let r = rig().await;
    let id = r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.service.pause(user(1), id).await.unwrap();
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    assert_eq!(evaluate(&r).await, crate::EvaluationReport::default());
    assert!(events(&r).await.is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_evaluations_record_one_event() {
    let r = Arc::new(rig().await);
    for n in 0..5 {
        r.service
            .create(user(n), price_spec(100, Direction::Above, true))
            .await
            .unwrap();
    }
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    let mut tasks = Vec::new();
    for _ in 0..12 {
        let r = Arc::clone(&r);
        tasks.push(tokio::spawn(async move {
            r.evaluator
                .evaluate_market(market(), &ctx(r.clock.clone()))
                .await
        }));
    }
    for t in tasks {
        t.await.unwrap().unwrap();
    }
    assert_eq!(events(&r).await.len(), 5, "one event per alert");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn state_survives_a_restart() {
    let r = rig().await;
    r.service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    assert_eq!(evaluate(&r).await.triggered, 1);
    // A new evaluator on the same database (as after a restart) sees the met state.
    let restarted = Evaluator::new(
        r.t.db.clone(),
        r.view.clone(),
        r.policy.clone(),
        r.sync.clone(),
        r.clock.clone(),
    );
    r.view
        .set_price(PriceSide::Sell, Some(160), START + 1, true);
    let report = restarted
        .evaluate_market(market(), &ctx(r.clock.clone()))
        .await
        .unwrap();
    assert_eq!(report.triggered, 0);
    assert_eq!(events(&r).await.len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn a_failed_event_write_rolls_back_the_state_and_the_retry_records_it() {
    let r = rig().await;
    r.service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    crate::testkit::trigger(
        &r.t.db,
        "refuse_event",
        "market_alerts_events",
        "INSERT",
        None,
        false,
    )
    .await;
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    assert!(r
        .evaluator
        .evaluate_market(market(), &ctx(r.clock.clone()))
        .await
        .is_err());
    let phase: String = sqlx::query_scalar("SELECT phase FROM market_alerts_alerts")
        .fetch_one(r.t.db.pool())
        .await
        .unwrap();
    assert_eq!(
        phase, "unknown",
        "the state write rolled back with the event"
    );
    sqlx::query("DROP TRIGGER refuse_event ON market_alerts_events")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    assert_eq!(evaluate(&r).await.triggered, 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn other_markets_are_not_touched() {
    let r = rig().await;
    r.service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    let other = MarketId {
        region: RegionId::new(FORGE),
        type_id: TypeId::new(35),
    };
    let report = r
        .evaluator
        .evaluate_market(other, &ctx(r.clock.clone()))
        .await
        .unwrap();
    assert_eq!(report, crate::EvaluationReport::default());
    let _ = UnixMillis(0);
}

async fn firing() -> Rig {
    let r = rig().await;
    r.service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    evaluate(&r).await;
    r
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_outbox_is_atomic_and_unique() {
    let r = firing().await;
    evaluate(&r).await;
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM outbox WHERE queue='jobs:notifications'"
        )
        .await,
        1
    );
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state='pending'"
        )
        .await,
        1
    );
    let r = rig().await;
    r.service
        .create(user(1), price_spec(100, Direction::Above, false))
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    crate::testkit::trigger(
        &r.t.db,
        "reject_dm",
        "outbox",
        "INSERT",
        Some("NEW.queue='jobs:notifications'"),
        false,
    )
    .await;
    assert!(r
        .evaluator
        .evaluate_market(market(), &ctx(r.clock.clone()))
        .await
        .is_err());
    assert!(events(&r).await.is_empty());
    assert_eq!(r.service.active_count(user(1)).await.unwrap(), 1);
}

#[derive(Default)]
struct Inbox {
    calls: std::sync::Mutex<Vec<kernel::DirectMessage>>,
    error: Option<kernel::DeliveryFailure>,
}
impl kernel::NotificationSink for Inbox {
    fn send_direct(
        &self,
        user: kernel::DiscordUserId,
        message: &kernel::DirectMessage,
    ) -> futures_util::future::BoxFuture<'_, Result<(), kernel::DeliveryFailure>> {
        assert_eq!(user.get(), 1);
        self.calls.lock().unwrap().push(message.clone());
        Box::pin(async { self.error.clone().map_or(Ok(()), Err) })
    }
}
fn worker(r: &Rig, sink: Arc<Inbox>) -> crate::NotificationWorker {
    crate::NotificationWorker::new(
        r.t.db.clone(),
        Arc::new(crate::testkit::FakeCatalog),
        r.policy.clone(),
        sink,
    )
}
fn dm(attempt: u32) -> crate::SendNotification {
    crate::SendNotification {
        event_id: 1,
        attempt,
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_concurrent_replay_and_authorized_actions() {
    let r = firing().await;
    let sink = Arc::new(Inbox::default());
    let w = worker(&r, sink.clone());
    let c = ctx(r.clock.clone());
    let (a, b) = tokio::join!(w.run(&c, dm(1)), w.run(&c, dm(1)));
    a.unwrap();
    b.unwrap();
    let messages = sink.calls.lock().unwrap().clone();
    assert_eq!(messages.len(), 1);
    assert_eq!(messages[0].nonce.as_deref(), Some("eve:1"));
    assert_eq!(messages[0].actions.len(), 3);
    assert_eq!(
        r.service.list(user(1)).await.unwrap()[0]
            .last_trigger
            .unwrap()
            .1,
        crate::Delivery::Sent
    );
    for action in &messages[0].actions {
        assert_eq!(
            r.service.notification_action(user(2), &action.id).await,
            Err(AlertError::NotFound)
        );
    }
    assert!(r
        .service
        .notification_action(user(1), "market:info:1")
        .await
        .unwrap()
        .contains("Tritanium"));
    assert!(r
        .service
        .notification_action(user(1), "market:manage:1")
        .await
        .unwrap()
        .contains("/eve-list-alerts"));
    assert!(r
        .service
        .notification_action(user(1), "market:pause:bad")
        .await
        .is_err());
    r.service
        .notification_action(user(1), "market:pause:1")
        .await
        .unwrap();
    assert_eq!(status(&r, AlertId(1)).await, "paused");
    assert!(r
        .service
        .notification_action(user(1), "market:pause:1")
        .await
        .is_err());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_rechecks_consent_and_handles_permanent_failures() {
    for failure in [
        kernel::DeliveryFailure::Blocked,
        kernel::DeliveryFailure::AppUninstalled,
    ] {
        let r = firing().await;
        let sink = Arc::new(Inbox {
            error: Some(failure),
            ..Default::default()
        });
        let w = worker(&r, sink.clone());
        for _ in 0..2 {
            w.run(&ctx(r.clock.clone()), dm(1)).await.unwrap();
        }
        assert_eq!(sink.calls.lock().unwrap().len(), 1);
        assert_eq!(
            r.service.permission(user(1)).await.unwrap(),
            NotificationPermission::Blocked
        );
        assert_eq!(
            count(
                &r,
                "SELECT COUNT(*) FROM market_alerts_notifications WHERE state='failed'"
            )
            .await,
            1
        );
    }
    for p in [
        NotificationPermission::NoConsent,
        NotificationPermission::Blocked,
    ] {
        let r = firing().await;
        r.policy.0.lock().unwrap().insert(1, p);
        let sink = Arc::new(Inbox::default());
        let w = worker(&r, sink.clone());
        w.run(&ctx(r.clock.clone()), dm(1)).await.unwrap();
        r.policy.0.lock().unwrap().clear();
        w.run(&ctx(r.clock.clone()), dm(1)).await.unwrap();
        assert!(sink.calls.lock().unwrap().is_empty());
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_rate_limit_is_durable_and_bounded() {
    let r = firing().await;
    let sink = Arc::new(Inbox {
        error: Some(kernel::DeliveryFailure::RateLimited {
            retry_after: Some(Duration::from_secs(90)),
        }),
        ..Default::default()
    });
    for n in 1..=4 {
        let w = worker(&r, sink.clone());
        w.run(&ctx(r.clock.clone()), dm(n)).await.unwrap();
        let early = w.run(&ctx(r.clock.clone()), dm(n + 1)).await;
        if n < 4 {
            early.unwrap();
        } else {
            assert!(matches!(early, Err(AlertError::Validation(_))));
        }
        assert_eq!(sink.calls.lock().unwrap().len(), n as usize);
        r.clock.advance(Duration::from_secs(90));
    }
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state='failed' AND attempts=4"
        )
        .await,
        1
    );
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM outbox WHERE queue='jobs:notifications'"
        )
        .await,
        4
    );
    assert_eq!(count(&r,"SELECT MIN(available_at) FROM outbox WHERE queue='jobs:notifications' AND idempotency_key LIKE '%:2'").await,START+90_000);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_backfill_and_one_time_action() {
    let r = rig().await;
    r.service
        .create(user(1), price_spec(100, Direction::Above, false))
        .await
        .unwrap();
    r.service
        .create(user(2), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    r.policy
        .0
        .lock()
        .unwrap()
        .insert(2, NotificationPermission::NoConsent);
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    evaluate(&r).await;
    sqlx::query("DELETE FROM market_alerts_notifications")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    sqlx::query("DELETE FROM outbox WHERE queue='jobs:notifications'")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    for _ in 0..2 {
        crate::backfill(&r.t.db, UnixMillis(START)).await.unwrap();
    }
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM outbox WHERE queue='jobs:notifications'"
        )
        .await,
        1
    );
    let sink = Arc::new(Inbox::default());
    worker(&r, sink.clone())
        .run(&ctx(r.clock.clone()), dm(1))
        .await
        .unwrap();
    assert_eq!(sink.calls.lock().unwrap()[0].actions.len(), 2);
    assert!(r
        .service
        .notification_action(user(1), "market:pause:1")
        .await
        .is_err());
    r.service.delete(user(1), AlertId(1)).await.unwrap();
    assert!(r
        .service
        .notification_action(user(1), "market:info:1")
        .await
        .is_err());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_transient_retry_survives_restart_and_pause_invalidates_button() {
    let r = firing().await;
    let sink = Arc::new(Inbox {
        error: Some(kernel::DeliveryFailure::Transient("offline".into())),
        ..Default::default()
    });
    worker(&r, sink.clone())
        .run(&ctx(r.clock.clone()), dm(1))
        .await
        .unwrap();
    r.clock.advance(Duration::from_secs(60));
    let good = Arc::new(Inbox::default());
    worker(&r, good.clone())
        .run(&ctx(r.clock.clone()), dm(2))
        .await
        .unwrap();
    assert_eq!(
        good.calls.lock().unwrap()[0].nonce,
        sink.calls.lock().unwrap()[0].nonce
    );
    r.service.pause(user(1), AlertId(1)).await.unwrap();
    r.service.resume(user(1), AlertId(1)).await.unwrap();
    assert!(r
        .service
        .notification_action(user(1), "market:pause:1")
        .await
        .is_err());
    assert_eq!(status(&r, AlertId(1)).await, "active");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_backfill_skips_deleted_and_paused_alerts() {
    let r = firing().await;
    sqlx::query("DELETE FROM market_alerts_notifications")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    r.service.pause(user(1), AlertId(1)).await.unwrap();
    crate::backfill(&r.t.db, UnixMillis(START)).await.unwrap();
    let sink = Arc::new(Inbox::default());
    worker(&r, sink.clone())
        .run(&ctx(r.clock.clone()), dm(1))
        .await
        .unwrap();
    assert!(sink.calls.lock().unwrap().is_empty());
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state='cancelled'"
        )
        .await,
        1
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_replay_after_unknown_outcome_does_not_resend() {
    let r = firing().await;
    sqlx::query("UPDATE market_alerts_notifications SET state='sending',attempts=1")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    r.clock.advance(Duration::from_secs(120));
    let sink = Arc::new(Inbox::default());
    worker(&r, sink.clone())
        .run(&ctx(r.clock.clone()), dm(1))
        .await
        .unwrap();
    assert!(sink.calls.lock().unwrap().is_empty());
    assert_eq!(count(&r,"SELECT COUNT(*) FROM market_alerts_notifications WHERE state='failed' AND last_error='unconfirmed'").await,1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_block_repair_never_resends_and_does_not_leak_errors() {
    let r = firing().await;
    sqlx::query(
        "UPDATE market_alerts_notifications SET state='blocking',attempts=1,last_error='50007'",
    )
    .execute(r.t.db.pool())
    .await
    .unwrap();
    let sink = Arc::new(Inbox::default());
    worker(&r, sink.clone())
        .run(&ctx(r.clock.clone()), dm(1))
        .await
        .unwrap();
    assert!(sink.calls.lock().unwrap().is_empty());
    assert_eq!(
        r.service.permission(user(1)).await.unwrap(),
        NotificationPermission::Blocked
    );
    let r = firing().await;
    let sink = Arc::new(Inbox {
        error: Some(kernel::DeliveryFailure::Permanent(
            "sensitive upstream message".into(),
        )),
        ..Default::default()
    });
    worker(&r, sink)
        .run(&ctx(r.clock.clone()), dm(1))
        .await
        .unwrap();
    assert_eq!(count(&r,"SELECT COUNT(*) FROM market_alerts_notifications WHERE state='failed' AND last_error='unknown'").await,1);
    assert_eq!(
        r.service.permission(user(1)).await.unwrap(),
        NotificationPermission::Allowed
    );
}

struct HangingSink;
impl kernel::NotificationSink for HangingSink {
    fn send_direct(
        &self,
        _: kernel::DiscordUserId,
        _: &kernel::DirectMessage,
    ) -> futures_util::future::BoxFuture<'_, Result<(), kernel::DeliveryFailure>> {
        Box::pin(std::future::pending())
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_timeout_retries_and_records_metrics() {
    let r = firing().await;
    let mut w = crate::NotificationWorker::new(
        r.t.db.clone(),
        Arc::new(crate::testkit::FakeCatalog),
        r.policy.clone(),
        Arc::new(HangingSink),
    );
    w.send_timeout = Duration::ZERO;
    w.run(&ctx(r.clock.clone()), dm(1)).await.unwrap();
    assert_eq!(w.metrics().retried, 1);
    assert_eq!(count(&r,"SELECT COUNT(*) FROM market_alerts_notifications WHERE state='pending' AND attempts=1 AND last_error='timeout'").await,1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_manage_shows_current_alert_and_valid_commands() {
    let r = firing().await;
    let w = worker(&r, Arc::new(Inbox::default()));
    w.run(&ctx(r.clock.clone()), dm(1)).await.unwrap();
    assert_eq!(w.metrics().sent, 1);
    r.service.pause(user(1), AlertId(1)).await.unwrap();
    let text = r
        .service
        .notification_action(user(1), "market:manage:1")
        .await
        .unwrap();
    assert!(
        text.contains("paused")
            && text.contains("/eve-resume-alert")
            && !text.contains("/eve-pause-alert")
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_retry_keeps_creation_time_and_correlation() {
    let r = firing().await;
    let c = ctx(r.clock.clone());
    let sink = Arc::new(Inbox {
        error: Some(kernel::DeliveryFailure::Transient("offline".into())),
        ..Default::default()
    });
    worker(&r, sink).run(&c, dm(1)).await.unwrap();
    let (created, due, envelope): (i64, i64, String) = sqlx::query_as(
        "SELECT created_at,available_at,envelope FROM outbox WHERE idempotency_key='market-dm:1:2'",
    )
    .fetch_one(r.t.db.pool())
    .await
    .unwrap();
    assert_eq!((created, due), (START, START + 2000));
    let env: kernel::JobEnvelope = serde_json::from_str(&envelope).unwrap();
    assert_eq!(env.correlation_id, c.correlation_id);
    assert_eq!(env.scheduled_for, UnixMillis(due));
    assert_eq!(env.decode::<crate::SendNotification>().unwrap().attempt, 2);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_rejects_mismatched_event_owner() {
    let r = firing().await;
    sqlx::query("UPDATE market_alerts_events SET owner_id=2")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    let sink = Arc::new(Inbox::default());
    let w = worker(&r, sink.clone());
    assert_eq!(
        w.run(&ctx(r.clock.clone()), dm(1)).await,
        Err(AlertError::NotFound)
    );
    assert!(sink.calls.lock().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_result_save_retries_before_giving_up() {
    let calls = std::sync::atomic::AtomicUsize::new(0);
    let value = crate::delivery::retry_save(|| async {
        if calls.fetch_add(1, std::sync::atomic::Ordering::SeqCst) < 2 {
            Err(AlertError::Storage("busy".into()))
        } else {
            Ok("sent")
        }
    })
    .await
    .unwrap();
    assert_eq!(
        (value, calls.load(std::sync::atomic::Ordering::SeqCst)),
        ("sent", 3)
    );
    let calls = std::sync::atomic::AtomicUsize::new(0);
    let failed: Result<(), _> = crate::delivery::retry_save(|| async {
        calls.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
        Err(AlertError::Storage("busy".into()))
    })
    .await;
    assert!(failed.is_err());
    assert_eq!(calls.load(std::sync::atomic::Ordering::SeqCst), 3);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_unsaved_result_is_an_error_and_never_resent() {
    let r = firing().await;
    // Ignore every save of the result, as if the database kept failing.
    crate::testkit::trigger(
        &r.t.db,
        "fail_save",
        "market_alerts_notifications",
        "UPDATE",
        Some("NEW.state='blocking'"),
        true,
    )
    .await;
    let sink = Arc::new(Inbox {
        error: Some(kernel::DeliveryFailure::Blocked),
        ..Default::default()
    });
    assert!(worker(&r, sink.clone())
        .run(&ctx(r.clock.clone()), dm(1))
        .await
        .is_err());
    assert_eq!(sink.calls.lock().unwrap().len(), 1);
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state='sending'"
        )
        .await,
        1
    );
}

#[derive(Default)]
struct StampPolicy(std::sync::Mutex<Vec<i64>>);
impl kernel::NotificationPolicy for StampPolicy {
    fn block(
        &self,
        _: kernel::DiscordUserId,
        _: kernel::DeliveryBlock,
        at: UnixMillis,
    ) -> futures_util::future::BoxFuture<'_, Result<(), kernel::PortError>> {
        self.0.lock().unwrap().push(at.0);
        Box::pin(async { Ok(()) })
    }
    fn permission(
        &self,
        _: kernel::DiscordUserId,
    ) -> futures_util::future::BoxFuture<
        '_,
        Result<kernel::NotificationPermission, kernel::PortError>,
    > {
        Box::pin(async { Ok(kernel::NotificationPermission::Allowed) })
    }
}

struct SlowRejection(Arc<kernel::ManualClock>);
impl kernel::NotificationSink for SlowRejection {
    fn send_direct(
        &self,
        _: kernel::DiscordUserId,
        _: &kernel::DirectMessage,
    ) -> futures_util::future::BoxFuture<'_, Result<(), kernel::DeliveryFailure>> {
        // The rejection arrives long after the request started.
        self.0.advance(Duration::from_secs(30));
        Box::pin(async { Err(kernel::DeliveryFailure::Blocked) })
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn notification_block_is_stamped_with_request_start_not_completion() {
    let r = firing().await;
    let policy = Arc::new(StampPolicy::default());
    let w = crate::NotificationWorker::new(
        r.t.db.clone(),
        Arc::new(crate::testkit::FakeCatalog),
        policy.clone(),
        Arc::new(SlowRejection(r.clock.clone())),
    );
    let started = kernel::Clock::now(r.clock.as_ref()).0;
    w.run(&ctx(r.clock.clone()), dm(1)).await.unwrap();
    assert_eq!(*policy.0.lock().unwrap(), vec![started]);
}

// ---- account deletion (ADR 0025) ----

fn eraser(r: &Rig) -> crate::AlertEraser {
    crate::AlertEraser::new(r.t.db.clone(), r.demand.clone(), r.clock.clone())
}

async fn owned_rows(r: &Rig, owner: u64) -> (i64, i64, i64) {
    let owner = i64::try_from(owner).unwrap();
    let alerts =
        sqlx::query_scalar("SELECT COUNT(*) FROM market_alerts_alerts WHERE owner_id = $1")
            .bind(owner)
            .fetch_one(r.t.db.pool())
            .await
            .unwrap();
    let events =
        sqlx::query_scalar("SELECT COUNT(*) FROM market_alerts_events WHERE owner_id = $1")
            .bind(owner)
            .fetch_one(r.t.db.pool())
            .await
            .unwrap();
    let notifications = sqlx::query_scalar(
        "SELECT COUNT(*) FROM market_alerts_notifications n
         JOIN market_alerts_events e USING (event_id) WHERE e.owner_id = $1",
    )
    .bind(owner)
    .fetch_one(r.t.db.pool())
    .await
    .unwrap();
    (alerts, events, notifications)
}

/// Users 1 and 2 each hold one firing alert on the shared market; user 1 has a second alert.
async fn two_users_firing() -> Rig {
    let r = rig().await;
    for owner in [1, 1, 2] {
        r.service
            .create(user(owner), price_spec(100, Direction::Above, true))
            .await
            .unwrap();
    }
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    evaluate(&r).await;
    r
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erase_user_removes_alerts_events_and_notifications_of_only_that_user() {
    let r = two_users_firing().await;
    assert_eq!(owned_rows(&r, 1).await, (2, 2, 2));
    assert_eq!(owned_rows(&r, 2).await, (1, 1, 1));
    let removed = kernel::UserDataEraser::erase_user(&eraser(&r), user(1))
        .await
        .unwrap();
    assert_eq!(removed, 6);
    assert_eq!(owned_rows(&r, 1).await, (0, 0, 0));
    assert_eq!(owned_rows(&r, 2).await, (1, 1, 1));
    assert_eq!(kernel::UserDataEraser::module(&eraser(&r)), "market-alerts");
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erase_user_is_idempotent() {
    let r = two_users_firing().await;
    let e = eraser(&r);
    kernel::UserDataEraser::erase_user(&e, user(1))
        .await
        .unwrap();
    assert_eq!(
        kernel::UserDataEraser::erase_user(&e, user(1))
            .await
            .unwrap(),
        0
    );
    assert_eq!(
        kernel::UserDataEraser::erase_user(&e, user(9))
            .await
            .unwrap(),
        0
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erase_user_releases_holds_but_shared_market_stays_held() {
    let r = two_users_firing().await;
    assert_eq!(r.demand.holders().len(), 3);
    let keep: String =
        sqlx::query_scalar("SELECT demand_key FROM market_alerts_alerts WHERE owner_id = 2")
            .fetch_one(r.t.db.pool())
            .await
            .unwrap();
    kernel::UserDataEraser::erase_user(&eraser(&r), user(1))
        .await
        .unwrap();
    let holders = r.demand.holders();
    assert_eq!(holders.len(), 1);
    assert_eq!(
        holders.get(&crate::model::holder_key(&keep)),
        Some(&market())
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erase_user_keeps_rows_when_a_release_fails_and_a_retry_finishes() {
    let r = two_users_firing().await;
    *r.demand.fail_next_release.lock().unwrap() = true;
    assert!(kernel::UserDataEraser::erase_user(&eraser(&r), user(1))
        .await
        .is_err());
    let (alerts, _, _) = owned_rows(&r, 1).await;
    assert_eq!(
        alerts, 2,
        "rows stay so the retry finds the holders to release"
    );
    assert_eq!(r.service.active_count(user(1)).await.unwrap(), 0);
    kernel::UserDataEraser::erase_user(&eraser(&r), user(1))
        .await
        .unwrap();
    assert_eq!(owned_rows(&r, 1).await, (0, 0, 0));
    assert_eq!(r.demand.holders().len(), 1);
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn evaluation_started_before_erase_leaves_no_orphan_event() {
    let r = rig().await;
    let id = r
        .service
        .create(user(1), price_spec(100, Direction::Above, true))
        .await
        .unwrap();
    let read = {
        let mut conn = r.t.db.pool().acquire().await.unwrap();
        crate::store::get(&mut conn, id).await.unwrap().unwrap()
    };
    // Between the two erase transactions the alert is already out of evaluation.
    crate::erase::mark_owner_deleted(&r.t.db, user(1), r.clock.now())
        .await
        .unwrap();
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    evaluate(&r).await;
    assert!(events(&r).await.is_empty());
    let mut conn = r.t.db.pool().acquire().await.unwrap();
    let state = crate::EvalState {
        phase: Phase::Met,
        last_trigger_ms: Some(START),
        completed: false,
    };
    assert!(!crate::store::write_evaluation(
        &mut conn,
        id,
        read.version,
        state,
        UnixMillis(START),
        None,
        r.clock.now()
    )
    .await
    .unwrap());
    drop(conn);
    kernel::UserDataEraser::erase_user(&eraser(&r), user(1))
        .await
        .unwrap();
    assert_eq!(owned_rows(&r, 1).await, (0, 0, 0));
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn delivery_of_an_erased_event_ends_without_retry() {
    for state in ["pending", "sending"] {
        let r = firing().await;
        sqlx::query("UPDATE market_alerts_notifications SET state = $1")
            .bind(state)
            .execute(r.t.db.pool())
            .await
            .unwrap();
        kernel::UserDataEraser::erase_user(&eraser(&r), user(1))
            .await
            .unwrap();
        let sink = Arc::new(Inbox::default());
        worker(&r, sink.clone())
            .run(&ctx(r.clock.clone()), dm(1))
            .await
            .unwrap();
        assert!(sink.calls.lock().unwrap().is_empty(), "{state}");
    }
}

/// Erases the recipient while their message is being sent.
struct ErasingSink {
    eraser: crate::AlertEraser,
    sends: std::sync::atomic::AtomicU32,
}

impl kernel::NotificationSink for ErasingSink {
    fn send_direct(
        &self,
        user: kernel::DiscordUserId,
        _message: &kernel::DirectMessage,
    ) -> futures_util::future::BoxFuture<'_, Result<(), kernel::DeliveryFailure>> {
        Box::pin(async move {
            kernel::UserDataEraser::erase_user(&self.eraser, user)
                .await
                .unwrap();
            self.sends.fetch_add(1, std::sync::atomic::Ordering::SeqCst);
            Ok(())
        })
    }
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn erasing_during_a_send_ends_the_job_without_error() {
    let r = firing().await;
    let sink = Arc::new(ErasingSink {
        eraser: eraser(&r),
        sends: std::sync::atomic::AtomicU32::new(0),
    });
    let w = crate::NotificationWorker::new(
        r.t.db.clone(),
        Arc::new(crate::testkit::FakeCatalog),
        r.policy.clone(),
        sink.clone(),
    );
    w.run(&ctx(r.clock.clone()), dm(1)).await.unwrap();
    assert_eq!(sink.sends.load(std::sync::atomic::Ordering::SeqCst), 1);
    assert_eq!(owned_rows(&r, 1).await, (0, 0, 0));
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM outbox WHERE queue='jobs:notifications'"
        )
        .await,
        1,
        "no retry was queued"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn an_alert_erased_between_the_two_reads_of_load_ends_the_job() {
    let r = firing().await;
    // The erase deletes the alert with its crossing in one transaction; simulate the reader
    // seeing the crossing first by removing only the alert. The test database is private, so
    // dropping the foreign key here affects nothing else.
    sqlx::query(
        "ALTER TABLE market_alerts_events DROP CONSTRAINT market_alerts_events_alert_id_fkey",
    )
    .execute(r.t.db.pool())
    .await
    .unwrap();
    sqlx::query("DELETE FROM market_alerts_alerts")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    let sink = Arc::new(Inbox::default());
    worker(&r, sink.clone())
        .run(&ctx(r.clock.clone()), dm(1))
        .await
        .unwrap();
    assert!(sink.calls.lock().unwrap().is_empty());
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn simultaneous_crossings_queue_one_notification_each() {
    let r = Arc::new(rig().await);
    for n in 0..5 {
        r.service
            .create(user(n), price_spec(100 + n as i64, Direction::Above, true))
            .await
            .unwrap();
    }
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    let tasks: Vec<_> = (0..8)
        .map(|_| {
            let r = Arc::clone(&r);
            tokio::spawn(async move {
                r.evaluator
                    .evaluate_market(market(), &ctx(r.clock.clone()))
                    .await
            })
        })
        .collect();
    for t in tasks {
        t.await.unwrap().unwrap();
    }
    assert_eq!(events(&r).await.len(), 5);
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM market_alerts_notifications WHERE state='pending'"
        )
        .await,
        5
    );
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM outbox WHERE queue='jobs:notifications'"
        )
        .await,
        5,
        "one send job per crossing, however many evaluators raced"
    );
}

#[tokio::test]
#[ignore = "needs TEST_POSTGRES_URL"]
async fn concurrent_backfills_queue_each_crossing_once_and_do_not_fail() {
    let r = Arc::new(rig().await);
    for n in 0..4 {
        r.service
            .create(user(n), price_spec(100, Direction::Above, false))
            .await
            .unwrap();
    }
    r.view.set_price(PriceSide::Sell, Some(150), START, true);
    evaluate(&r).await;
    sqlx::query("DELETE FROM market_alerts_notifications")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    sqlx::query("DELETE FROM outbox WHERE queue='jobs:notifications'")
        .execute(r.t.db.pool())
        .await
        .unwrap();
    let tasks: Vec<_> = (0..4)
        .map(|_| {
            let r = Arc::clone(&r);
            tokio::spawn(async move { crate::backfill(&r.t.db, UnixMillis(START)).await })
        })
        .collect();
    for t in tasks {
        t.await.unwrap().unwrap();
    }
    assert_eq!(
        count(&r, "SELECT COUNT(*) FROM market_alerts_notifications").await,
        4
    );
    assert_eq!(
        count(
            &r,
            "SELECT COUNT(*) FROM outbox WHERE queue='jobs:notifications'"
        )
        .await,
        4
    );
}
