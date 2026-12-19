#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use common::harness::{captured_logs, wait_until, wait_until_for, Echo, Harness};
use kernel::{register, ErrorCategory, JobError, Queue, UnixMillis, WorkerOptions};
use platform_jobs::{DelayedSet, Registry, Streams};
use platform_storage::executions;
use tokio::sync::Semaphore;

const GRACE: Duration = Duration::from_secs(2);

fn counting_registry(count: Arc<AtomicUsize>, options: WorkerOptions) -> Registry {
    let mut registry = Registry::new();
    register::<Echo, _, _>(&mut registry, options, move |_ctx, _job| {
        let count = count.clone();
        async move {
            count.fetch_add(1, Ordering::SeqCst);
            Ok(())
        }
    });
    registry
}

fn failing_registry(
    count: Arc<AtomicUsize>,
    category: ErrorCategory,
    fail_times: usize,
    attempts_seen: Arc<Mutex<Vec<u32>>>,
    options: WorkerOptions,
) -> Registry {
    let mut registry = Registry::new();
    register::<Echo, _, _>(&mut registry, options, move |ctx, _job| {
        let count = count.clone();
        let attempts_seen = attempts_seen.clone();
        async move {
            attempts_seen.lock().unwrap().push(ctx.attempt);
            let n = count.fetch_add(1, Ordering::SeqCst);
            if n < fail_times {
                Err(JobError::new(category, "boom"))
            } else {
                Ok(())
            }
        }
    });
    registry
}

#[tokio::test]
async fn successful_job_runs_once_and_records_succeeded() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    h.start(
        counting_registry(count.clone(), WorkerOptions::default()),
        GRACE,
    );
    h.publish(1, "k1").await;
    wait_until("job succeeded", || async {
        executions::has_succeeded(&h.db, "k1").await.unwrap()
    })
    .await;
    wait_until("acked", || async { h.depth().await == 0 }).await;
    assert_eq!(count.load(Ordering::SeqCst), 1);
    assert_eq!(h.metrics.snapshot().succeeded, 1);
    wait_until("duration recorded", || async {
        h.metrics.duration().count() == 1
    })
    .await;
    h.stop().await;
}

#[tokio::test]
async fn duplicate_delivery_of_succeeded_key_is_skipped_without_running_handler() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    h.start(
        counting_registry(count.clone(), WorkerOptions::default()),
        GRACE,
    );
    h.publish(1, "dup").await;
    wait_until("first success", || async {
        executions::has_succeeded(&h.db, "dup").await.unwrap()
    })
    .await;
    h.publish(1, "dup").await;
    wait_until("duplicate acked", || async {
        h.metrics.snapshot().skipped_duplicate == 1 && h.depth().await == 0
    })
    .await;
    assert_eq!(count.load(Ordering::SeqCst), 1);
    h.stop().await;
}

#[tokio::test]
async fn redelivering_the_same_envelope_never_erases_the_recorded_success() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    h.start(
        counting_registry(count.clone(), WorkerOptions::default()),
        GRACE,
    );
    let env = h.publish(1, "tri").await;
    wait_until("first success", || async {
        executions::has_succeeded(&h.db, "tri").await.unwrap()
    })
    .await;
    for round in 1..=2u64 {
        if round == 2 {
            // Redis still has a copy after the detailed success has aged out.
            assert!(
                platform_storage::retention::prune_jobs(&h.db, UnixMillis(i64::MAX), 10)
                    .await
                    .unwrap()
                    > 0
            );
        }
        h.publish_envelope(&env).await;
        wait_until("redelivery skipped", || async {
            h.metrics.snapshot().skipped_duplicate == round && h.depth().await == 0
        })
        .await;
        assert!(executions::has_succeeded(&h.db, "tri").await.unwrap());
    }
    assert_eq!(count.load(Ordering::SeqCst), 1, "handler must run once");
    h.stop().await;
}

#[tokio::test]
async fn concurrent_duplicates_run_handler_once() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    let gate = Arc::new(Semaphore::new(0));
    let mut registry = Registry::new();
    {
        let (count, gate) = (count.clone(), gate.clone());
        register::<Echo, _, _>(
            &mut registry,
            WorkerOptions::default(),
            move |_ctx, _job| {
                let (count, gate) = (count.clone(), gate.clone());
                async move {
                    count.fetch_add(1, Ordering::SeqCst);
                    let _permit = gate.acquire().await.unwrap();
                    Ok(())
                }
            },
        );
    }
    h.start(registry, GRACE);
    h.publish(1, "same").await;
    h.publish(2, "same").await;
    wait_until("handler started", || async {
        count.load(Ordering::SeqCst) == 1
    })
    .await;
    gate.add_permits(10);
    wait_until("both acked", || async { h.depth().await == 0 }).await;
    assert_eq!(count.load(Ordering::SeqCst), 1);
    h.stop().await;
}

#[tokio::test]
async fn transient_error_schedules_retry_with_attempt_plus_one_and_acks() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    let seen = Arc::new(Mutex::new(Vec::new()));
    h.start(
        failing_registry(
            count.clone(),
            ErrorCategory::TransientInfra,
            1,
            seen.clone(),
            WorkerOptions::default(),
        ),
        GRACE,
    );
    h.publish(1, "retry").await;
    wait_until("retry scheduled", || async {
        DelayedSet::len(&h.t.pool, &h.t.keys).await.unwrap() == 1
    })
    .await;
    wait_until("acked", || async { h.depth().await == 0 }).await;
    assert_eq!(h.metrics.snapshot().retried, 1);
    h.clock.advance(Duration::from_secs(60));
    wait_until("second attempt succeeded", || async {
        executions::has_succeeded(&h.db, "retry").await.unwrap()
    })
    .await;
    assert_eq!(*seen.lock().unwrap(), vec![0, 1]);
    h.stop().await;
}

#[tokio::test]
async fn permanent_error_dead_letters_immediately() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    h.start(
        failing_registry(
            count.clone(),
            ErrorCategory::PermanentInfra,
            99,
            Arc::default(),
            WorkerOptions::default(),
        ),
        GRACE,
    );
    h.publish(1, "perm").await;
    wait_until("dead lettered", || async {
        h.dead_letters().await.len() == 1
    })
    .await;
    assert!(h.dead_letters().await[0].contains("permanent_failure"));
    wait_until("acked", || async { h.depth().await == 0 }).await;
    assert_eq!(count.load(Ordering::SeqCst), 1);
    assert_eq!(h.metrics.snapshot().dead_lettered, 1);
    h.stop().await;
}

#[tokio::test]
async fn exhausted_attempts_dead_letter_with_reason() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    let options = WorkerOptions {
        max_attempts: Some(2),
        ..WorkerOptions::default()
    };
    h.start(
        failing_registry(
            count.clone(),
            ErrorCategory::TransientInfra,
            99,
            Arc::default(),
            options,
        ),
        GRACE,
    );
    h.publish(1, "exhaust").await;
    wait_until("retry scheduled", || async {
        DelayedSet::len(&h.t.pool, &h.t.keys).await.unwrap() == 1
    })
    .await;
    h.clock.advance(Duration::from_secs(60));
    wait_until("dead lettered", || async {
        h.dead_letters().await.len() == 1
    })
    .await;
    assert!(h.dead_letters().await[0].contains("attempts_exhausted"));
    assert_eq!(count.load(Ordering::SeqCst), 2);
    h.stop().await;
}

#[tokio::test]
async fn handler_timeout_is_retried_as_transient() {
    let mut h = Harness::new(|_| {}).await;
    let mut registry = Registry::new();
    let options = WorkerOptions {
        timeout: Some(Duration::from_millis(100)),
        ..WorkerOptions::default()
    };
    register::<Echo, _, _>(&mut registry, options, |_ctx, _job| async {
        std::future::pending::<()>().await;
        Ok(())
    });
    h.start(registry, GRACE);
    h.publish(1, "slow").await;
    wait_until("timeout retried", || async {
        h.metrics.snapshot().retried == 1
    })
    .await;
    assert_eq!(DelayedSet::len(&h.t.pool, &h.t.keys).await.unwrap(), 1);
    h.stop().await;
}

async fn raw_xadd(h: &Harness, raw: &str) {
    let mut conn = h.t.pool.connection();
    let _: String = redis::cmd("XADD")
        .arg(h.t.keys.stream(Queue::Maintenance))
        .arg("*")
        .arg("data")
        .arg(raw)
        .query_async(&mut conn)
        .await
        .unwrap();
}

#[tokio::test]
async fn invalid_json_is_dead_lettered_once_with_reason_invalid_envelope() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    h.start(
        counting_registry(count.clone(), WorkerOptions::default()),
        GRACE,
    );
    raw_xadd(&h, "{not json").await;
    wait_until("dead lettered", || async {
        h.dead_letters().await.len() == 1
    })
    .await;
    wait_until("acked", || async { h.depth().await == 0 }).await;
    assert!(h.dead_letters().await[0].contains("invalid_envelope"));
    // A good job still flows after the poison message.
    h.publish(1, "after").await;
    wait_until("later job runs", || async {
        count.load(Ordering::SeqCst) == 1
    })
    .await;
    assert_eq!(h.dead_letters().await.len(), 1);
    h.stop().await;
}

#[tokio::test]
async fn unknown_job_type_is_dead_lettered() {
    let mut h = Harness::new(|_| {}).await;
    h.start(
        counting_registry(Arc::default(), WorkerOptions::default()),
        GRACE,
    );
    let mut env = h.publish(1, "unknown").await;
    // The published copy is valid; publish a second one with a different type.
    env.job_id = uuid::Uuid::new_v4();
    env.job_type = "Nope".into();
    env.idempotency_key = "unknown-2".into();
    h.publish_envelope(&env).await;
    wait_until("dead lettered", || async {
        h.dead_letters().await.len() == 1
    })
    .await;
    assert!(h.dead_letters().await[0].contains("unknown_job_type"));
    h.stop().await;
}

#[tokio::test]
async fn newer_schema_version_is_dead_lettered_as_unsupported_schema() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    h.start(
        counting_registry(count.clone(), WorkerOptions::default()),
        GRACE,
    );
    let mut env = h.publish(1, "ignored").await;
    wait_until("first ran", || async { count.load(Ordering::SeqCst) == 1 }).await;
    env.job_id = uuid::Uuid::new_v4();
    env.schema_version = 9;
    env.idempotency_key = "future".into();
    h.publish_envelope(&env).await;
    wait_until("dead lettered", || async {
        h.dead_letters().await.len() == 1
    })
    .await;
    assert!(h.dead_letters().await[0].contains("unsupported_schema"));
    assert_eq!(count.load(Ordering::SeqCst), 1);
    h.stop().await;
}

struct Gauge {
    current: AtomicUsize,
    max: AtomicUsize,
    started: AtomicUsize,
}

fn gated_registry(gauge: Arc<Gauge>, gate: Arc<Semaphore>, options: WorkerOptions) -> Registry {
    let mut registry = Registry::new();
    register::<Echo, _, _>(&mut registry, options, move |_ctx, _job| {
        let (gauge, gate) = (gauge.clone(), gate.clone());
        async move {
            let now = gauge.current.fetch_add(1, Ordering::SeqCst) + 1;
            gauge.max.fetch_max(now, Ordering::SeqCst);
            gauge.started.fetch_add(1, Ordering::SeqCst);
            let _permit = gate.acquire().await.unwrap();
            gauge.current.fetch_sub(1, Ordering::SeqCst);
            Ok(())
        }
    });
    registry
}

fn gauge() -> Arc<Gauge> {
    Arc::new(Gauge {
        current: AtomicUsize::new(0),
        max: AtomicUsize::new(0),
        started: AtomicUsize::new(0),
    })
}

#[tokio::test]
async fn global_concurrency_is_never_exceeded() {
    let mut h = Harness::new(|cfg| cfg.global_concurrency = 2).await;
    let (g, gate) = (gauge(), Arc::new(Semaphore::new(0)));
    h.start(
        gated_registry(
            g.clone(),
            gate.clone(),
            WorkerOptions {
                concurrency: 10,
                ..WorkerOptions::default()
            },
        ),
        GRACE,
    );
    for i in 0..10 {
        h.publish(i, &format!("k{i}")).await;
    }
    wait_until("two running", || async {
        g.started.load(Ordering::SeqCst) == 2
    })
    .await;
    gate.add_permits(100);
    wait_until("all done", || async {
        g.started.load(Ordering::SeqCst) == 10 && h.depth().await == 0
    })
    .await;
    assert_eq!(g.max.load(Ordering::SeqCst), 2);
    h.stop().await;
}

#[tokio::test]
async fn per_type_concurrency_is_never_exceeded() {
    let mut h = Harness::new(|cfg| cfg.global_concurrency = 8).await;
    let (g, gate) = (gauge(), Arc::new(Semaphore::new(0)));
    h.start(
        gated_registry(
            g.clone(),
            gate.clone(),
            WorkerOptions {
                concurrency: 1,
                ..WorkerOptions::default()
            },
        ),
        GRACE,
    );
    for i in 0..5 {
        h.publish(i, &format!("k{i}")).await;
    }
    wait_until("one running", || async {
        g.started.load(Ordering::SeqCst) == 1
    })
    .await;
    gate.add_permits(100);
    wait_until("all done", || async {
        g.started.load(Ordering::SeqCst) == 5 && h.depth().await == 0
    })
    .await;
    assert_eq!(g.max.load(Ordering::SeqCst), 1);
    h.stop().await;
}

#[derive(Debug, serde::Serialize, serde::Deserialize)]
struct Other;

impl kernel::Job for Other {
    const JOB_TYPE: &'static str = "Other";
    const SCHEMA_VERSION: u16 = 1;
    const QUEUE: Queue = Queue::Maintenance;
}

#[tokio::test]
async fn a_saturated_job_type_does_not_starve_other_types() {
    let mut h = Harness::new(|cfg| cfg.global_concurrency = 2).await;
    let (g, gate) = (gauge(), Arc::new(Semaphore::new(0)));
    let mut registry = gated_registry(
        g.clone(),
        gate.clone(),
        WorkerOptions {
            concurrency: 1,
            ..WorkerOptions::default()
        },
    );
    let other_ran = Arc::new(AtomicUsize::new(0));
    let counter = other_ran.clone();
    register::<Other, _, _>(&mut registry, WorkerOptions::default(), move |_c, _j| {
        let counter = counter.clone();
        async move {
            counter.fetch_add(1, Ordering::SeqCst);
            Ok(())
        }
    });
    h.start(registry, GRACE);
    for i in 0..4 {
        h.publish(i, &format!("echo{i}")).await;
    }
    wait_until("one echo running", || async {
        g.started.load(Ordering::SeqCst) == 1
    })
    .await;
    let env = kernel::JobEnvelope::new(
        &Other,
        "other",
        uuid::Uuid::new_v4(),
        UnixMillis(common::harness::START),
        UnixMillis(common::harness::START),
    )
    .unwrap();
    h.publish_envelope(&env).await;
    // The gate is still shut: only a free global slot lets `Other` run.
    wait_until("other type ran while echo is saturated", || async {
        other_ran.load(Ordering::SeqCst) == 1
    })
    .await;
    gate.add_permits(100);
    wait_until("all echoes done", || async {
        g.started.load(Ordering::SeqCst) == 4
    })
    .await;
    h.stop().await;
}

#[tokio::test]
async fn unacked_message_from_dead_consumer_is_reclaimed_and_runs() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    h.publish(1, "orphan").await;
    let taken = Streams::read(
        &h.t.pool,
        &h.t.keys,
        Queue::Maintenance,
        "dead-consumer",
        10,
    )
    .await
    .unwrap();
    assert_eq!(taken.len(), 1);
    h.start(
        counting_registry(count.clone(), WorkerOptions::default()),
        GRACE,
    );
    wait_until("orphan processed", || async {
        executions::has_succeeded(&h.db, "orphan").await.unwrap()
    })
    .await;
    wait_until("acked", || async { h.depth().await == 0 }).await;
    assert_eq!(count.load(Ordering::SeqCst), 1);
    h.stop().await;
}

#[tokio::test]
async fn crash_looping_message_is_dead_lettered_by_redelivery_limit() {
    let mut h = Harness::new(|_| {}).await;
    let count = Arc::new(AtomicUsize::new(0));
    h.publish(1, "crashy").await;
    Streams::read(&h.t.pool, &h.t.keys, Queue::Maintenance, "x", 10)
        .await
        .unwrap();
    for _ in 0..8 {
        Streams::reclaim(
            &h.t.pool,
            &h.t.keys,
            Queue::Maintenance,
            "x",
            Duration::ZERO,
            10,
        )
        .await
        .unwrap();
    }
    h.start(
        counting_registry(count.clone(), WorkerOptions::default()),
        GRACE,
    );
    wait_until("dead lettered", || async {
        h.dead_letters().await.len() == 1
    })
    .await;
    assert!(h.dead_letters().await[0].contains("redelivery_limit"));
    assert_eq!(count.load(Ordering::SeqCst), 0);
    h.stop().await;
}

#[tokio::test]
async fn shutdown_stops_reading_and_leaves_inflight_unacked_when_grace_expires() {
    let mut h = Harness::new(|_| {}).await;
    let (g, gate) = (gauge(), Arc::new(Semaphore::new(0)));
    h.start(
        gated_registry(g.clone(), gate, WorkerOptions::default()),
        Duration::from_millis(100),
    );
    h.publish(1, "stuck").await;
    wait_until("handler started", || async {
        g.started.load(Ordering::SeqCst) == 1
    })
    .await;
    h.shutdown.cancel();
    let handle = h.handle.take().unwrap();
    tokio::time::timeout(Duration::from_secs(5), handle)
        .await
        .unwrap()
        .unwrap()
        .unwrap();
    assert_eq!(h.depth().await, 1);
    assert!(!executions::has_succeeded(&h.db, "stuck").await.unwrap());
    h.t.cleanup().await;
}

#[test]
fn duplicate_registration_is_an_error() {
    let mut registry = Registry::new();
    for _ in 0..2 {
        register::<Echo, _, _>(
            &mut registry,
            WorkerOptions::default(),
            |_ctx, _job| async { Ok(()) },
        );
    }
    assert!(registry.finish().is_err());
    let _ = UnixMillis(0);
}

#[tokio::test]
async fn a_panicking_handler_is_dead_lettered_and_acked() {
    let mut h = Harness::new(|_| {}).await;
    let mut registry = Registry::new();
    register::<Echo, _, _>(
        &mut registry,
        WorkerOptions::default(),
        |_ctx, _job| async {
            panic!("handler bug");
            #[allow(unreachable_code)]
            Ok(())
        },
    );
    h.start(registry, GRACE);
    h.publish(1, "boom").await;
    wait_until("dead lettered", || async {
        h.dead_letters().await.len() == 1
    })
    .await;
    assert!(h.dead_letters().await[0].contains("permanent_failure"));
    wait_until("acked", || async { h.depth().await == 0 }).await;
    assert_eq!(h.metrics.snapshot().dead_lettered, 1);
    let status: String =
        sqlx::query_scalar("SELECT status FROM job_executions WHERE idempotency_key = 'boom'")
            .fetch_one(h.db.pool())
            .await
            .unwrap();
    assert_eq!(status, "dead_lettered");
    h.stop().await;
}

#[tokio::test]
async fn startup_closes_only_running_rows_too_old_to_be_alive() {
    let mut h = Harness::new(|_| {}).await;
    let env = |key: &str| {
        kernel::JobEnvelope::new(
            &Echo { n: 1 },
            key,
            uuid::Uuid::new_v4(),
            UnixMillis(common::harness::START),
            UnixMillis(common::harness::START),
        )
        .unwrap()
    };
    // Timeout 5 s plus lease 30 s in the test config: ten minutes is long dead, one second
    // could still be a live attempt of another instance.
    executions::start(
        &h.db,
        &env("dead"),
        UnixMillis(common::harness::START - 600_000),
    )
    .await
    .unwrap();
    executions::start(
        &h.db,
        &env("maybe-live"),
        UnixMillis(common::harness::START - 1_000),
    )
    .await
    .unwrap();
    h.start(
        counting_registry(Arc::default(), WorkerOptions::default()),
        GRACE,
    );
    let status = |key: &'static str| {
        let db = h.db.clone();
        async move {
            sqlx::query_scalar::<_, String>(
                "SELECT status FROM job_executions WHERE idempotency_key = $1",
            )
            .bind(key)
            .fetch_one(db.pool())
            .await
            .unwrap()
        }
    };
    wait_until("dead row closed", || async {
        status("dead").await != "running"
    })
    .await;
    assert_eq!(status("maybe-live").await, "running");
    h.stop().await;
}

#[tokio::test]
async fn restarts_reuse_one_consumer_name() {
    let mut h = Harness::new(|_| {}).await;
    for round in 0..2 {
        h.start(
            counting_registry(Arc::default(), WorkerOptions::default()),
            GRACE,
        );
        let key = format!("restart-{round}");
        h.publish(1, &key).await;
        wait_until("job ran", || async {
            executions::has_succeeded(&h.db, &key).await.unwrap()
        })
        .await;
        h.shutdown.cancel();
        h.handle.take().unwrap().await.unwrap().unwrap();
        h.shutdown = tokio_util::sync::CancellationToken::new();
    }
    let mut conn = h.t.pool.connection();
    let consumers: redis::Value = redis::cmd("XINFO")
        .arg("CONSUMERS")
        .arg(h.t.keys.stream(Queue::Maintenance))
        .arg(platform_jobs::CONSUMER_GROUP)
        .query_async(&mut conn)
        .await
        .unwrap();
    let redis::Value::Array(list) = consumers else {
        panic!("unexpected XINFO reply");
    };
    assert_eq!(list.len(), 1, "every restart added a consumer: {list:?}");
    h.stop().await;
}

#[tokio::test]
async fn held_back_and_running_entries_are_not_redelivered_to_the_same_process() {
    let mut h = Harness::new(|_| {}).await; // reclaim_idle is 300 ms.
    let (g, gate) = (gauge(), Arc::new(Semaphore::new(0)));
    h.start(
        gated_registry(
            g.clone(),
            gate.clone(),
            WorkerOptions {
                concurrency: 1,
                ..WorkerOptions::default()
            },
        ),
        GRACE,
    );
    for i in 0..3 {
        h.publish(i, &format!("held{i}")).await;
    }
    // Let several reclaim passes go by while one job runs and two wait for the type slot.
    let until = tokio::time::Instant::now() + Duration::from_millis(1_200);
    wait_until("reclaim passes elapsed", || async {
        tokio::time::Instant::now() >= until
    })
    .await;
    gate.add_permits(100);
    wait_until("all ran", || async {
        g.started.load(Ordering::SeqCst) == 3 && h.depth().await == 0
    })
    .await;
    // Copies of the entries, if any were taken, would be processed on the next passes.
    let settle = tokio::time::Instant::now() + Duration::from_millis(800);
    wait_until("settled", || async {
        tokio::time::Instant::now() >= settle
    })
    .await;
    assert_eq!(h.metrics.snapshot().skipped_duplicate, 0);
    assert_eq!(g.started.load(Ordering::SeqCst), 3);
    h.stop().await;
}

#[tokio::test]
async fn a_handler_that_lost_its_lease_is_stopped() {
    let mut h = Harness::new(|cfg| {
        cfg.lease_ttl = Duration::from_millis(150);
        cfg.reclaim_idle = Duration::from_secs(30);
    })
    .await;
    let started = Arc::new(AtomicUsize::new(0));
    let finished = Arc::new(AtomicUsize::new(0));
    let mut registry = Registry::new();
    {
        let (started, finished) = (started.clone(), finished.clone());
        register::<Echo, _, _>(&mut registry, WorkerOptions::default(), move |_c, _j| {
            let (started, finished) = (started.clone(), finished.clone());
            async move {
                started.fetch_add(1, Ordering::SeqCst);
                tokio::time::sleep(Duration::from_secs(3)).await;
                finished.fetch_add(1, Ordering::SeqCst);
                Ok(())
            }
        });
    }
    h.start(registry, GRACE);
    h.publish(1, "lost-lease").await;
    wait_until("handler started", || async {
        started.load(Ordering::SeqCst) == 1
    })
    .await;
    // Redis loses the lease while the handler runs.
    let mut conn = h.t.pool.connection();
    let _: i64 = redis::cmd("DEL")
        .arg(h.t.keys.lease("job:lost-lease"))
        .query_async(&mut conn)
        .await
        .unwrap();
    wait_until("stopped as transient failure", || async {
        h.metrics.snapshot().retried == 1
    })
    .await;
    assert_eq!(
        finished.load(Ordering::SeqCst),
        0,
        "the old handler must not run on"
    );
    h.stop().await;
}

#[tokio::test]
async fn a_backlog_of_one_type_does_not_stop_other_types_from_being_read() {
    let mut h = Harness::new(|cfg| cfg.global_concurrency = 4).await;
    let (g, gate) = (gauge(), Arc::new(Semaphore::new(0)));
    let mut registry = gated_registry(
        g.clone(),
        gate.clone(),
        WorkerOptions {
            concurrency: 1,
            ..WorkerOptions::default()
        },
    );
    let other_ran = Arc::new(AtomicUsize::new(0));
    let counter = other_ran.clone();
    register::<Other, _, _>(&mut registry, WorkerOptions::default(), move |_c, _j| {
        let counter = counter.clone();
        async move {
            counter.fetch_add(1, Ordering::SeqCst);
            Ok(())
        }
    });
    h.start(registry, GRACE);
    for i in 0..100 {
        h.publish(i, &format!("backlog{i}")).await;
    }
    wait_until("backlog is being held", || async {
        g.started.load(Ordering::SeqCst) == 1 && h.depth().await == 100
    })
    .await;
    let env = kernel::JobEnvelope::new(
        &Other,
        "behind-the-backlog",
        uuid::Uuid::new_v4(),
        UnixMillis(common::harness::START),
        UnixMillis(common::harness::START),
    )
    .unwrap();
    h.publish_envelope(&env).await;
    wait_until("other type ran behind a 100-job backlog", || async {
        other_ran.load(Ordering::SeqCst) == 1
    })
    .await;
    gate.add_permits(1_000);
    wait_until_for("backlog drained", 30, || async {
        g.started.load(Ordering::SeqCst) == 100 && h.depth().await == 0
    })
    .await;
    h.stop().await;
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn a_timed_out_handler_has_stopped_before_its_retry_is_scheduled() {
    let mut h = Harness::new(|_| {}).await;
    let ended = Arc::new(std::sync::atomic::AtomicBool::new(false));
    let mut registry = Registry::new();
    {
        let ended = ended.clone();
        register::<Echo, _, _>(
            &mut registry,
            WorkerOptions {
                timeout: Some(Duration::from_millis(100)),
                ..WorkerOptions::default()
            },
            move |_c, _j| {
                let ended = ended.clone();
                async move {
                    // Synchronous work cannot be interrupted by abort until it returns.
                    std::thread::sleep(Duration::from_millis(600));
                    ended.store(true, Ordering::SeqCst);
                    Ok(())
                }
            },
        );
    }
    h.start(registry, GRACE);
    h.publish(1, "slow-sync").await;
    wait_until("retry scheduled", || async {
        h.metrics.snapshot().retried == 1
    })
    .await;
    assert!(
        ended.load(Ordering::SeqCst),
        "the retry must wait until the old handler has returned"
    );
    h.stop().await;
}

#[tokio::test]
async fn waiting_for_a_job_slot_does_not_count_toward_the_redelivery_limit() {
    let mut h = Harness::new(|_| {}).await; // reclaim_idle is 300 ms.
    let (g, gate) = (gauge(), Arc::new(Semaphore::new(0)));
    h.start(
        gated_registry(
            g.clone(),
            gate.clone(),
            WorkerOptions {
                concurrency: 1,
                max_attempts: Some(1), // Redelivery limit: more than 2 deliveries.
                ..WorkerOptions::default()
            },
        ),
        GRACE,
    );
    for i in 0..90 {
        h.publish(i, &format!("wait{i}")).await;
    }
    // Many reclaim passes while most jobs wait (more than the in-memory wait list holds) for the single slot.
    let until = tokio::time::Instant::now() + Duration::from_millis(2_000);
    wait_until_for("reclaim passes elapsed", 10, || async {
        tokio::time::Instant::now() >= until
    })
    .await;
    gate.add_permits(100);
    wait_until_for("all ran", 30, || async {
        g.started.load(Ordering::SeqCst) == 90 && h.depth().await == 0
    })
    .await;
    assert!(
        h.dead_letters().await.is_empty(),
        "waiting for capacity is not a failed delivery"
    );
    h.stop().await;
}

#[tokio::test]
async fn job_lifecycle_logs_carry_correlation_fields_and_no_error_text() {
    let logs = captured_logs();

    let mut h = Harness::new(|_| {}).await;
    h.start(
        failing_registry(
            Arc::default(),
            ErrorCategory::TransientInfra,
            1,
            Arc::default(),
            WorkerOptions::default(),
        ),
        GRACE,
    );
    let envelope = h.publish(1, "logged").await;
    wait_until("retry scheduled", || async {
        DelayedSet::len(&h.t.pool, &h.t.keys).await.unwrap() == 1
    })
    .await;
    h.clock.advance(Duration::from_secs(60));
    wait_until("succeeded", || async {
        executions::has_succeeded(&h.db, "logged").await.unwrap()
    })
    .await;
    wait_until("acked", || async { h.depth().await == 0 }).await;
    h.stop().await;

    let events = logs.events_for(envelope.job_id);
    let text = logs.text();
    let by_result = |result: &str| {
        events
            .iter()
            .find(|e| e["fields"]["result"] == result)
            .unwrap_or_else(|| panic!("no event with result={result}\n{text}"))
    };
    for (result, attempt) in [("retry", 0), ("ok", 1)] {
        let f = &by_result(result)["fields"];
        assert_eq!(f["correlation_id"], envelope.correlation_id.to_string());
        assert_eq!(f["worker_type"], envelope.job_type);
        assert_eq!(f["attempt"], attempt);
        assert!(f["duration_ms"].is_u64(), "{f}");
    }
    assert!(
        !text.contains("boom"),
        "handler error text must not be logged"
    );
}
