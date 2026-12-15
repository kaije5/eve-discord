#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use kernel::Queue;
use platform_jobs::{Keys, RedisPool, Streams};
use secrecy::SecretString;

const Q: Queue = Queue::Maintenance;

async fn ready() -> common::TestRedis {
    let t = common::test_redis().await;
    Streams::ensure_groups(&t.pool, &t.keys).await.unwrap();
    t
}

#[test]
fn keys_are_namespaced() {
    let k = Keys::new("prod").unwrap();
    assert_eq!(k.stream(Queue::MarketOrders), "prod:jobs:market:orders");
    assert_eq!(k.dead_letter(), "prod:jobs:dead-letter");
    assert_eq!(k.delayed(), "prod:jobs:delayed");
    assert_eq!(k.lease("job:abc"), "prod:lock:job:abc");
    assert_eq!(k.epoch(), "prod:epoch");
}

#[test]
fn empty_namespace_is_rejected() {
    assert!(Keys::new("").is_err());
}

#[tokio::test]
async fn publish_then_read_delivers_envelope_to_exactly_one_consumer() {
    let t = ready().await;
    let env = common::envelope("k1");
    Streams::publish(&t.pool, &t.keys, Q, &env).await.unwrap();
    let a = Streams::read(&t.pool, &t.keys, Q, "c1", 10).await.unwrap();
    let b = Streams::read(&t.pool, &t.keys, Q, "c2", 10).await.unwrap();
    assert_eq!(a.len(), 1);
    assert!(b.is_empty());
    assert_eq!(a[0].delivery_count, 1);
    let back: kernel::JobEnvelope = serde_json::from_str(&a[0].raw).unwrap();
    assert_eq!(back, env);
    t.cleanup().await;
}

#[tokio::test]
async fn ack_removes_entry_from_pending() {
    let t = ready().await;
    Streams::publish(&t.pool, &t.keys, Q, &common::envelope("k"))
        .await
        .unwrap();
    let d = Streams::read(&t.pool, &t.keys, Q, "c1", 10).await.unwrap();
    assert_eq!(Streams::depth(&t.pool, &t.keys, Q).await.unwrap(), 1);
    Streams::ack(&t.pool, &t.keys, Q, &d[0].entry_id)
        .await
        .unwrap();
    assert_eq!(Streams::depth(&t.pool, &t.keys, Q).await.unwrap(), 0);
    let again = Streams::reclaim(&t.pool, &t.keys, Q, "c2", Duration::ZERO, 10)
        .await
        .unwrap();
    assert!(again.is_empty());
    t.cleanup().await;
}

#[tokio::test]
async fn unacked_delivery_is_reclaimed_by_another_consumer() {
    let t = ready().await;
    Streams::publish(&t.pool, &t.keys, Q, &common::envelope("k"))
        .await
        .unwrap();
    let first = Streams::read(&t.pool, &t.keys, Q, "dead", 10)
        .await
        .unwrap();
    let reclaimed = Streams::reclaim(&t.pool, &t.keys, Q, "alive", Duration::ZERO, 10)
        .await
        .unwrap();
    assert_eq!(reclaimed.len(), 1);
    assert_eq!(reclaimed[0].entry_id, first[0].entry_id);
    assert_eq!(reclaimed[0].delivery_count, 2);
    t.cleanup().await;
}

#[tokio::test]
async fn dead_letter_acks_and_records_reason() {
    let t = ready().await;
    Streams::publish(&t.pool, &t.keys, Q, &common::envelope("k"))
        .await
        .unwrap();
    let d = Streams::read(&t.pool, &t.keys, Q, "c1", 10).await.unwrap();
    Streams::dead_letter(
        &t.pool,
        &t.keys,
        Q,
        &d[0].entry_id,
        &d[0].raw,
        "invalid_envelope",
        100,
    )
    .await
    .unwrap();
    assert_eq!(Streams::depth(&t.pool, &t.keys, Q).await.unwrap(), 0);
    let mut conn = t.pool.connection();
    let entries: redis::Value = redis::cmd("XRANGE")
        .arg(t.keys.dead_letter())
        .arg("-")
        .arg("+")
        .query_async(&mut conn)
        .await
        .unwrap();
    let text = format!("{entries:?}");
    assert!(text.contains("invalid_envelope") && text.contains("jobs:maintenance"));
    t.cleanup().await;
}

#[tokio::test]
async fn ensure_groups_is_idempotent() {
    let t = ready().await;
    Streams::ensure_groups(&t.pool, &t.keys).await.unwrap();
    t.cleanup().await;
}

#[tokio::test]
async fn connect_error_does_not_contain_password() {
    let mut cfg = common::test_config("redis://:hunter2secret@127.0.0.1:1");
    cfg.redis_url = SecretString::from("redis://:hunter2secret@127.0.0.1:1".to_owned());
    let err = RedisPool::connect(&cfg).await.err().expect("must fail");
    let text = format!("{err} {err:?}");
    assert!(!text.contains("hunter2secret"), "{text}");
}

#[tokio::test]
async fn reclaim_resumes_from_the_returned_cursor() {
    let t = ready().await;
    for key in ["a", "b", "c"] {
        Streams::publish(&t.pool, &t.keys, Q, &common::envelope(key))
            .await
            .unwrap();
    }
    Streams::read(&t.pool, &t.keys, Q, "dead", 10)
        .await
        .unwrap();
    let mut seen = Vec::new();
    let mut cursor = "0-0".to_owned();
    for _ in 0..3 {
        let page = Streams::reclaim_from(&t.pool, &t.keys, Q, "alive", Duration::ZERO, &cursor, 1)
            .await
            .unwrap();
        assert_eq!(page.deliveries.len(), 1);
        seen.push(page.deliveries[0].entry_id.clone());
        cursor = page.next_cursor;
    }
    seen.sort();
    seen.dedup();
    assert_eq!(seen.len(), 3, "each page must advance to a new entry");
    assert_eq!(cursor, "0-0", "the scan wraps when it reaches the end");
    t.cleanup().await;
}

#[tokio::test]
async fn delivery_counts_come_back_for_every_entry_in_one_batch() {
    let t = ready().await;
    for key in ["a", "b", "c"] {
        Streams::publish(&t.pool, &t.keys, Q, &common::envelope(key))
            .await
            .unwrap();
    }
    let first = Streams::read(&t.pool, &t.keys, Q, "c1", 10).await.unwrap();
    assert_eq!(first.len(), 3);
    assert!(first.iter().all(|d| d.delivery_count == 1));
    let again = Streams::reclaim(&t.pool, &t.keys, Q, "c2", Duration::ZERO, 10)
        .await
        .unwrap();
    assert_eq!(again.len(), 3);
    assert!(again.iter().all(|d| d.delivery_count == 2));
    t.cleanup().await;
}

#[tokio::test]
async fn publishing_never_trims_unfinished_entries() {
    let t = ready().await;
    for i in 0..250 {
        Streams::publish(&t.pool, &t.keys, Q, &common::envelope(&format!("k{i}")))
            .await
            .unwrap();
    }
    assert_eq!(Streams::depth(&t.pool, &t.keys, Q).await.unwrap(), 250);
    t.cleanup().await;
}

#[tokio::test]
async fn a_failed_dead_letter_copy_keeps_the_message_pending() {
    let t = ready().await;
    Streams::publish(&t.pool, &t.keys, Q, &common::envelope("k"))
        .await
        .unwrap();
    let d = Streams::read(&t.pool, &t.keys, Q, "c1", 10).await.unwrap();
    // The dead-letter key holds the wrong type, so the copy fails when it runs.
    let mut conn = t.pool.connection();
    let _: () = redis::cmd("SET")
        .arg(t.keys.dead_letter())
        .arg("not-a-stream")
        .query_async(&mut conn)
        .await
        .unwrap();
    let result =
        Streams::dead_letter(&t.pool, &t.keys, Q, &d[0].entry_id, &d[0].raw, "why", 100).await;
    assert!(result.is_err());
    assert_eq!(
        Streams::depth(&t.pool, &t.keys, Q).await.unwrap(),
        1,
        "a message that could not be copied must not be acknowledged"
    );
    t.cleanup().await;
}
