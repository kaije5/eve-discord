#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use kernel::{Queue, UnixMillis};
use platform_jobs::{DelayedSet, Streams};

async fn ready() -> common::TestRedis {
    let t = common::test_redis().await;
    Streams::ensure_groups(&t.pool, &t.keys).await.unwrap();
    t
}

#[tokio::test]
async fn promote_due_moves_only_due_members_to_their_stream() {
    let t = ready().await;
    DelayedSet::schedule(
        &t.pool,
        &t.keys,
        &common::envelope("due"),
        Queue::Notifications,
        UnixMillis(100),
    )
    .await
    .unwrap();
    DelayedSet::schedule(
        &t.pool,
        &t.keys,
        &common::envelope("later"),
        Queue::Maintenance,
        UnixMillis(200),
    )
    .await
    .unwrap();
    let n = DelayedSet::promote_due(&t.pool, &t.keys, UnixMillis(150), 100, 1_000)
        .await
        .unwrap();
    assert_eq!(n, 1);
    assert_eq!(
        Streams::depth(&t.pool, &t.keys, Queue::Notifications)
            .await
            .unwrap(),
        1
    );
    assert_eq!(
        Streams::depth(&t.pool, &t.keys, Queue::Maintenance)
            .await
            .unwrap(),
        0
    );
    let d = Streams::read(&t.pool, &t.keys, Queue::Notifications, "c", 10)
        .await
        .unwrap();
    let env: kernel::JobEnvelope = serde_json::from_str(&d[0].raw).unwrap();
    assert_eq!(env.idempotency_key, "due");
    assert_eq!(DelayedSet::len(&t.pool, &t.keys).await.unwrap(), 1);
    t.cleanup().await;
}

#[tokio::test]
async fn promote_due_is_atomic_under_two_concurrent_callers() {
    let t = ready().await;
    for i in 0..20 {
        DelayedSet::schedule(
            &t.pool,
            &t.keys,
            &common::envelope(&format!("k{i}")),
            Queue::Maintenance,
            UnixMillis(1),
        )
        .await
        .unwrap();
    }
    let (a, b) = tokio::join!(
        DelayedSet::promote_due(&t.pool, &t.keys, UnixMillis(10), 100, 1_000),
        DelayedSet::promote_due(&t.pool, &t.keys, UnixMillis(10), 100, 1_000),
    );
    assert_eq!(a.unwrap() + b.unwrap(), 20);
    assert_eq!(
        Streams::depth(&t.pool, &t.keys, Queue::Maintenance)
            .await
            .unwrap(),
        20
    );
    t.cleanup().await;
}

#[tokio::test]
async fn promote_due_respects_limit() {
    let t = ready().await;
    for i in 0..5 {
        DelayedSet::schedule(
            &t.pool,
            &t.keys,
            &common::envelope(&format!("k{i}")),
            Queue::Maintenance,
            UnixMillis(1),
        )
        .await
        .unwrap();
    }
    assert_eq!(
        DelayedSet::promote_due(&t.pool, &t.keys, UnixMillis(10), 2, 1_000)
            .await
            .unwrap(),
        2
    );
    assert_eq!(DelayedSet::len(&t.pool, &t.keys).await.unwrap(), 3);
    t.cleanup().await;
}

#[tokio::test]
async fn member_survives_until_promoted() {
    let t = ready().await;
    DelayedSet::schedule(
        &t.pool,
        &t.keys,
        &common::envelope("k"),
        Queue::Maintenance,
        UnixMillis(500),
    )
    .await
    .unwrap();
    assert_eq!(
        DelayedSet::promote_due(&t.pool, &t.keys, UnixMillis(499), 10, 1_000)
            .await
            .unwrap(),
        0
    );
    assert_eq!(DelayedSet::len(&t.pool, &t.keys).await.unwrap(), 1);
    assert_eq!(
        DelayedSet::promote_due(&t.pool, &t.keys, UnixMillis(500), 10, 1_000)
            .await
            .unwrap(),
        1
    );
    t.cleanup().await;
}
