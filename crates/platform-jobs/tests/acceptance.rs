//! Failure-injection tests for the Phase 2 acceptance criteria (worker functionality and
//! persistence). Each test names the Review Focus item it covers.
#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::Duration;

use common::harness::{wait_until, Echo, Harness, START};
use kernel::{register, JobEnvelope, Queue, UnixMillis, WorkerOptions};
use platform_jobs::{Dispatcher, FixedJitter, Leases, Registry, Scheduler, Streams};
use platform_storage::schedule::{self, ScheduleSpec};
use platform_storage::{outbox, Database};
use tokio::sync::Semaphore;
use tokio_util::sync::CancellationToken;
use uuid::Uuid;

const GRACE: Duration = Duration::from_secs(2);

async fn effects_table(db: &Database) {
    sqlx::query("CREATE TABLE effects (id INTEGER PRIMARY KEY AUTOINCREMENT, key TEXT NOT NULL)")
        .execute(db.pool())
        .await
        .unwrap();
}

async fn effects(db: &Database, key: &str) -> i64 {
    let row: (i64,) = sqlx::query_as("SELECT count(*) FROM effects WHERE key = ?")
        .bind(key)
        .fetch_one(db.pool())
        .await
        .unwrap();
    row.0
}

async fn all_effects(db: &Database) -> i64 {
    let row: (i64,) = sqlx::query_as("SELECT count(*) FROM effects")
        .fetch_one(db.pool())
        .await
        .unwrap();
    row.0
}

/// A handler whose business effect is one `effects` row per run.
fn effect_registry(db: Database, options: WorkerOptions) -> Registry {
    let mut registry = Registry::new();
    register::<Echo, _, _>(&mut registry, options, move |ctx, _job| {
        let db = db.clone();
        async move {
            sqlx::query("INSERT INTO effects (key) VALUES (?)")
                .bind(ctx.idempotency_key)
                .execute(db.pool())
                .await
                .map_err(|e| {
                    kernel::JobError::new(kernel::ErrorCategory::TransientInfra, e.to_string())
                })?;
            Ok(())
        }
    });
    registry
}

fn dispatcher(h: &Harness) -> Dispatcher {
    Dispatcher::new(
        h.db.clone(),
        h.t.pool.clone(),
        h.t.keys.clone(),
        h.t.cfg.clone(),
        h.clock.clone(),
        Arc::new(FixedJitter(1.0)),
    )
}

fn echo(key: &str) -> JobEnvelope {
    JobEnvelope::new(
        &Echo { n: 1 },
        key,
        Uuid::new_v4(),
        UnixMillis(START),
        UnixMillis(START),
    )
    .unwrap()
}

async fn enqueue(h: &Harness, env: &JobEnvelope) {
    let mut tx = h.db.begin().await.unwrap();
    outbox::enqueue(&mut tx, "Evt", Queue::Maintenance, env, UnixMillis(START))
        .await
        .unwrap();
    tx.commit().await.unwrap();
}

async fn stop_supervisor(h: &mut Harness) {
    h.shutdown.cancel();
    if let Some(handle) = h.handle.take() {
        tokio::time::timeout(Duration::from_secs(10), handle)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
    }
    h.shutdown = CancellationToken::new();
}

#[tokio::test]
async fn outbox_to_handler_end_to_end() {
    let mut h = Harness::new(|_| {}).await;
    effects_table(&h.db).await;
    h.start(
        effect_registry(h.db.clone(), WorkerOptions::default()),
        GRACE,
    );
    let d = dispatcher(&h);
    let token = h.shutdown.clone();
    let dispatcher_task = tokio::spawn(async move { d.run(token).await });

    // The producer writes its result and the outbox row in one transaction.
    let env = echo("e2e");
    let mut tx = h.db.begin().await.unwrap();
    sqlx::query("CREATE TABLE IF NOT EXISTS results (v INTEGER)")
        .execute(&mut *tx)
        .await
        .unwrap();
    sqlx::query("INSERT INTO results (v) VALUES (1)")
        .execute(&mut *tx)
        .await
        .unwrap();
    outbox::enqueue(&mut tx, "Evt", Queue::Maintenance, &env, UnixMillis(START))
        .await
        .unwrap();
    tx.commit().await.unwrap();

    wait_until("effect recorded", || async {
        effects(&h.db, "e2e").await == 1
    })
    .await;
    wait_until("outbox drained", || async {
        outbox::pending_count(&h.db).await.unwrap() == 0
    })
    .await;
    h.shutdown.cancel();
    dispatcher_task.await.unwrap().unwrap();
    h.stop().await;
}

#[tokio::test]
async fn duplicate_outbox_publish_yields_one_business_effect() {
    // Review Focus 2.
    let mut h = Harness::new(|_| {}).await;
    effects_table(&h.db).await;
    let env = echo("twice");
    enqueue(&h, &env).await;
    // The first publish happened but the row was never marked (dispatcher crash).
    Streams::publish(&h.t.pool, &h.t.keys, Queue::Maintenance, &env, 1_000)
        .await
        .unwrap();
    dispatcher(&h).tick().await.unwrap();
    assert_eq!(h.depth().await, 2);
    h.start(
        effect_registry(h.db.clone(), WorkerOptions::default()),
        GRACE,
    );
    wait_until("both deliveries handled", || async { h.depth().await == 0 }).await;
    assert_eq!(effects(&h.db, "twice").await, 1);
    h.stop().await;
}

#[tokio::test]
async fn redis_flush_mid_flight_recovers_via_reconcile_and_schedule() {
    // Review Focus 6.
    let mut h = Harness::new(|_| {}).await;
    effects_table(&h.db).await;
    let spec = ScheduleSpec {
        schedule_key: "every-minute".into(),
        queue: Queue::Maintenance,
        job_type: "Echo".into(),
        schema_version: 1,
        payload: serde_json::json!({"n": 1}),
        interval: Some(Duration::from_secs(60)),
        first_run_at: UnixMillis(START + 60_000),
    };
    schedule::upsert(&h.db, &spec, UnixMillis(START))
        .await
        .unwrap();
    enqueue(&h, &echo("in-flight")).await;
    let d = dispatcher(&h);
    d.reconcile_after_redis_loss().await.unwrap(); // First use: sets the epoch marker.
    assert_eq!(d.tick().await.unwrap().published, 1);

    // Redis loses everything: streams, groups, epoch marker.
    // Only this test's namespace: other tests share the Redis server.
    let mut conn = h.t.pool.connection();
    let pattern = format!("{}:*", h.t.cfg.key_namespace);
    let doomed: Vec<String> = redis::cmd("KEYS")
        .arg(pattern)
        .query_async(&mut conn)
        .await
        .unwrap();
    let _: i64 = redis::cmd("DEL")
        .arg(doomed)
        .query_async(&mut conn)
        .await
        .unwrap();
    Streams::ensure_groups(&h.t.pool, &h.t.keys).await.unwrap();

    assert_eq!(d.reconcile_after_redis_loss().await.unwrap(), 1);
    assert_eq!(d.tick().await.unwrap().published, 1);
    h.start(
        effect_registry(h.db.clone(), WorkerOptions::default()),
        GRACE,
    );
    wait_until("lost job ran", || async {
        effects(&h.db, "in-flight").await == 1
    })
    .await;

    // The schedule survived in SQLite and fires without any Redis state.
    h.clock.advance(Duration::from_secs(120));
    let scheduler = Scheduler::new(
        h.db.clone(),
        h.t.pool.clone(),
        h.t.keys.clone(),
        h.t.cfg.clone(),
        h.clock.clone(),
        Arc::new(FixedJitter(0.0)),
    );
    assert_eq!(scheduler.tick().await.unwrap(), 1);
    d.tick().await.unwrap();
    wait_until("scheduled job ran", || async {
        all_effects(&h.db).await == 2
    })
    .await;
    h.stop().await;
}

#[tokio::test]
async fn redis_connections_killed_during_run_do_not_stop_services() {
    // Review Focus 1.
    let mut h = Harness::new(|_| {}).await;
    effects_table(&h.db).await;
    h.start(
        effect_registry(h.db.clone(), WorkerOptions::default()),
        GRACE,
    );
    let d = dispatcher(&h);
    let token = h.shutdown.clone();
    let dispatcher_task = tokio::spawn(async move { d.run(token).await });

    // Kill this test's own Redis connection (other tests share the server) from a second one.
    let mut own = h.t.pool.connection();
    let own_id: i64 = redis::cmd("CLIENT")
        .arg("ID")
        .query_async(&mut own)
        .await
        .unwrap();
    let client = redis::Client::open(common::redis_url()).unwrap();
    let mut other = client.get_multiplexed_async_connection().await.unwrap();
    let _: i64 = redis::cmd("CLIENT")
        .arg("KILL")
        .arg("ID")
        .arg(own_id)
        .query_async(&mut other)
        .await
        .unwrap();

    enqueue(&h, &echo("after-kill")).await;
    // The manual clock stands still, so step past any backoff the outage caused.
    wait_until("job ran after reconnect", || async {
        h.clock.advance(Duration::from_secs(10));
        effects(&h.db, "after-kill").await == 1
    })
    .await;
    assert!(!dispatcher_task.is_finished());
    h.shutdown.cancel();
    dispatcher_task.await.unwrap().unwrap();
    h.stop().await;
}

#[tokio::test]
async fn killed_worker_message_is_reclaimed_and_eventually_dead_lettered() {
    // Review Focus 3: every worker that takes the message dies before acknowledging.
    let mut h = Harness::new(|_| {}).await;
    effects_table(&h.db).await;
    h.publish(1, "doomed").await;
    let started = Arc::new(AtomicUsize::new(0));
    for _ in 0..12 {
        let gate = Arc::new(Semaphore::new(0));
        let mut registry = Registry::new();
        {
            let (started, gate) = (started.clone(), gate.clone());
            register::<Echo, _, _>(
                &mut registry,
                WorkerOptions::default(),
                move |_ctx, _job| {
                    let (started, gate) = (started.clone(), gate.clone());
                    async move {
                        started.fetch_add(1, Ordering::SeqCst);
                        let _permit = gate.acquire().await.unwrap();
                        Ok(())
                    }
                },
            );
        }
        let before = started.load(Ordering::SeqCst);
        h.start(registry, Duration::from_millis(50));
        wait_until(
            "worker took the message or it was dead-lettered",
            || async {
                started.load(Ordering::SeqCst) > before || !h.dead_letters().await.is_empty()
            },
        )
        .await;
        stop_supervisor(&mut h).await;
        if !h.dead_letters().await.is_empty() {
            break;
        }
    }
    let letters = h.dead_letters().await;
    assert_eq!(letters.len(), 1, "{letters:?}");
    assert!(letters[0].contains("redelivery_limit"));
    assert_eq!(all_effects(&h.db).await, 0);
    h.t.cleanup().await;
}

#[tokio::test]
async fn poison_messages_are_dead_lettered_once() {
    // Review Focus 5.
    let mut h = Harness::new(|_| {}).await;
    effects_table(&h.db).await;
    h.start(
        effect_registry(h.db.clone(), WorkerOptions::default()),
        GRACE,
    );
    let mut conn = h.t.pool.connection();
    let _: String = redis::cmd("XADD")
        .arg(h.t.keys.stream(Queue::Maintenance))
        .arg("*")
        .arg("data")
        .arg("{broken")
        .query_async(&mut conn)
        .await
        .unwrap();
    let mut unknown = echo("unknown");
    unknown.job_type = "Nope".into();
    h.publish_envelope(&unknown).await;
    let mut future = echo("future");
    future.schema_version = 99;
    h.publish_envelope(&future).await;
    h.publish(1, "good").await;
    wait_until("good job ran", || async {
        effects(&h.db, "good").await == 1
    })
    .await;
    wait_until("all poison handled", || async { h.depth().await == 0 }).await;
    assert_eq!(h.dead_letters().await.len(), 3);
    assert_eq!(all_effects(&h.db).await, 1);
    h.stop().await;
}

#[tokio::test]
async fn stale_lease_holder_cannot_clobber_new_owner() {
    // Review Focus 4, through the supervisor.
    let mut h = Harness::new(|_| {}).await;
    let gate = Arc::new(Semaphore::new(0));
    let started = Arc::new(AtomicUsize::new(0));
    let mut registry = Registry::new();
    {
        let (gate, started) = (gate.clone(), started.clone());
        register::<Echo, _, _>(
            &mut registry,
            WorkerOptions::default(),
            move |_ctx, _job| {
                let (gate, started) = (gate.clone(), started.clone());
                async move {
                    started.fetch_add(1, Ordering::SeqCst);
                    let _permit = gate.acquire().await.unwrap();
                    Ok(())
                }
            },
        );
    }
    h.start(registry, GRACE);
    h.publish(1, "leased").await;
    wait_until("handler running", || async {
        started.load(Ordering::SeqCst) == 1
    })
    .await;

    // The running job's lease expires and another worker takes the key.
    let mut conn = h.t.pool.connection();
    let _: i64 = redis::cmd("DEL")
        .arg(h.t.keys.lease("job:leased"))
        .query_async(&mut conn)
        .await
        .unwrap();
    let new_owner = Leases::acquire(&h.t.pool, &h.t.keys, "job:leased", Duration::from_secs(30))
        .await
        .unwrap();
    assert!(new_owner.is_some());

    gate.add_permits(1);
    wait_until("job finished", || async { h.depth().await == 0 }).await;
    // The old holder's release must not have freed the new owner's lease.
    assert!(
        Leases::acquire(&h.t.pool, &h.t.keys, "job:leased", Duration::from_secs(30))
            .await
            .unwrap()
            .is_none()
    );
    h.stop().await;
}

#[tokio::test]
async fn workers_terminate_after_each_job() {
    let mut h = Harness::new(|cfg| cfg.global_concurrency = 4).await;
    effects_table(&h.db).await;
    h.start(
        effect_registry(h.db.clone(), WorkerOptions::default()),
        GRACE,
    );
    for i in 0..20 {
        h.publish(i, &format!("k{i}")).await;
    }
    wait_until("all ran", || async {
        all_effects(&h.db).await == 20 && h.depth().await == 0
    })
    .await;
    let m = h.metrics.snapshot();
    assert_eq!(m.started, 20);
    assert_eq!(m.succeeded, 20);
    assert_eq!(m.in_flight, 0);
    assert!(m.max_in_flight <= 4);
    h.stop().await;
}

#[tokio::test]
async fn redis_data_loss_while_running_recovers_without_a_restart() {
    let mut h = Harness::new(|_| {}).await;
    effects_table(&h.db).await;
    let d = dispatcher(&h);
    d.reconcile_after_redis_loss().await.unwrap();
    h.start(
        effect_registry(h.db.clone(), WorkerOptions::default()),
        GRACE,
    );
    let service = tokio::spawn(d.run(h.shutdown.clone()));
    enqueue(&h, &echo("before-loss")).await;
    wait_until("first job ran", || async {
        effects(&h.db, "before-loss").await == 1
    })
    .await;

    // Redis loses everything while the services run. Nobody calls ensure_groups or reconcile.
    let mut conn = h.t.pool.connection();
    let pattern = format!("{}:*", h.t.cfg.key_namespace);
    let doomed: Vec<String> = redis::cmd("KEYS")
        .arg(pattern)
        .query_async(&mut conn)
        .await
        .unwrap();
    let _: i64 = redis::cmd("DEL")
        .arg(doomed)
        .query_async(&mut conn)
        .await
        .unwrap();

    enqueue(&h, &echo("after-loss")).await;
    wait_until("job after the loss ran", || async {
        effects(&h.db, "after-loss").await == 1
    })
    .await;
    assert_eq!(effects(&h.db, "before-loss").await, 1);
    let shutdown = h.shutdown.clone();
    shutdown.cancel();
    service.await.unwrap().unwrap();
    h.stop().await;
}
