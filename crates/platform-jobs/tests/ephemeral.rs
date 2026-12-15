#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::sync::Arc;
use std::time::Duration;

use kernel::OneTimeStore;
use platform_jobs::RedisOneTimeStore;

const TTL: Duration = Duration::from_secs(60);

fn store(t: &common::TestRedis) -> RedisOneTimeStore {
    RedisOneTimeStore::new(t.pool.clone(), t.keys.clone())
}

#[tokio::test]
async fn put_is_set_if_absent() {
    let t = common::test_redis().await;
    let s = store(&t);
    assert!(s.put("k", "first", TTL).await.unwrap());
    assert!(!s.put("k", "second", TTL).await.unwrap());
    assert_eq!(s.take("k").await.unwrap().as_deref(), Some("first"));
    t.cleanup().await;
}

#[tokio::test]
async fn take_returns_value_once() {
    let t = common::test_redis().await;
    let s = store(&t);
    s.put("k", "v", TTL).await.unwrap();
    assert_eq!(s.take("k").await.unwrap().as_deref(), Some("v"));
    assert_eq!(s.take("k").await.unwrap(), None);
    assert_eq!(s.take("never-set").await.unwrap(), None);
    t.cleanup().await;
}

#[tokio::test]
async fn concurrent_takes_yield_exactly_one_winner() {
    let t = common::test_redis().await;
    let s = Arc::new(store(&t));
    s.put("race", "v", TTL).await.unwrap();
    let tasks: Vec<_> = (0..16)
        .map(|_| {
            let s = Arc::clone(&s);
            tokio::spawn(async move { s.take("race").await.unwrap() })
        })
        .collect();
    let mut winners = 0;
    for task in tasks {
        if task.await.unwrap().is_some() {
            winners += 1;
        }
    }
    assert_eq!(winners, 1);
    t.cleanup().await;
}

#[tokio::test]
async fn put_sets_a_ttl() {
    let t = common::test_redis().await;
    let s = store(&t);
    s.put("k", "v", Duration::from_secs(30)).await.unwrap();
    let mut conn = t.pool.connection();
    let ttl: i64 = redis::cmd("PTTL")
        .arg(t.keys.ephemeral("k"))
        .query_async(&mut conn)
        .await
        .unwrap();
    assert!(ttl > 0 && ttl <= 30_000, "ttl was {ttl}");
    t.cleanup().await;
}

#[tokio::test]
async fn keys_are_namespaced() {
    let t = common::test_redis().await;
    let s = store(&t);
    s.put("login:abc", "v", TTL).await.unwrap();
    assert_eq!(
        t.keys.ephemeral("login:abc"),
        format!("{}:tmp:login:abc", t.cfg.key_namespace)
    );
    let mut conn = t.pool.connection();
    let exists: i64 = redis::cmd("EXISTS")
        .arg(t.keys.ephemeral("login:abc"))
        .query_async(&mut conn)
        .await
        .unwrap();
    assert_eq!(exists, 1);
    t.cleanup().await;
}
