#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use kernel::WindowCounter;
use platform_jobs::RedisWindowCounter;

fn counter(t: &common::TestRedis) -> RedisWindowCounter {
    RedisWindowCounter::new(t.pool.clone(), t.keys.clone())
}

#[tokio::test]
async fn increment_counts_up_per_key() {
    let t = common::test_redis().await;
    let c = counter(&t);
    let ttl = Duration::from_secs(60);
    assert_eq!(c.increment("a", ttl).await.unwrap(), 1);
    assert_eq!(c.increment("a", ttl).await.unwrap(), 2);
    assert_eq!(c.increment("b", ttl).await.unwrap(), 1);
    t.cleanup().await;
}

#[tokio::test]
async fn a_counter_expires_and_a_later_increment_does_not_extend_it() {
    let t = common::test_redis().await;
    let c = counter(&t);
    c.increment("a", Duration::from_secs(30)).await.unwrap();
    c.increment("a", Duration::from_secs(3000)).await.unwrap();
    let mut conn = t.pool.connection();
    let ttl: i64 = redis::cmd("PTTL")
        .arg(t.keys.counter("a"))
        .query_async(&mut conn)
        .await
        .unwrap();
    assert!(ttl > 0 && ttl <= 30_000, "ttl was {ttl}");
    t.cleanup().await;
}

#[tokio::test]
async fn concurrent_increments_never_lose_a_count() {
    let t = common::test_redis().await;
    let c = std::sync::Arc::new(counter(&t));
    let mut tasks = Vec::new();
    for _ in 0..20 {
        let c = c.clone();
        tasks.push(tokio::spawn(async move {
            c.increment("a", Duration::from_secs(60)).await.unwrap()
        }));
    }
    let mut seen = Vec::new();
    for task in tasks {
        seen.push(task.await.unwrap());
    }
    seen.sort_unstable();
    assert_eq!(seen, (1..=20).collect::<Vec<u64>>());
    t.cleanup().await;
}
