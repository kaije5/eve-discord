#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use platform_jobs::Leases;

const TTL: Duration = Duration::from_secs(30);

#[tokio::test]
async fn second_acquire_while_held_returns_none() {
    let t = common::test_redis().await;
    let first = Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap();
    assert!(first.is_some());
    assert!(Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap()
        .is_none());
    assert!(Leases::acquire(&t.pool, &t.keys, "job:other", TTL)
        .await
        .unwrap()
        .is_some());
    t.cleanup().await;
}

#[tokio::test]
async fn release_then_acquire_succeeds() {
    let t = common::test_redis().await;
    let lease = Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap()
        .unwrap();
    assert!(lease.release(&t.pool, &t.keys).await.unwrap());
    assert!(Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap()
        .is_some());
    t.cleanup().await;
}

#[tokio::test]
async fn release_with_wrong_token_does_not_free_lease() {
    let t = common::test_redis().await;
    let owner = Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap()
        .unwrap();
    let mut conn = t.pool.connection();
    let _: () = redis::cmd("SET")
        .arg(t.keys.lease("job:a"))
        .arg("someone-else")
        .query_async(&mut conn)
        .await
        .unwrap();
    assert!(!owner.release(&t.pool, &t.keys).await.unwrap());
    let value: String = redis::cmd("GET")
        .arg(t.keys.lease("job:a"))
        .query_async(&mut conn)
        .await
        .unwrap();
    assert_eq!(value, "someone-else");
    t.cleanup().await;
}

#[tokio::test]
async fn stale_holder_cannot_renew_or_release_new_owners_lease() {
    let t = common::test_redis().await;
    let a = Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap()
        .unwrap();
    // Simulate A's lease expiring while A is still running.
    let mut conn = t.pool.connection();
    let _: i64 = redis::cmd("DEL")
        .arg(t.keys.lease("job:a"))
        .query_async(&mut conn)
        .await
        .unwrap();
    let b = Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap()
        .unwrap();
    assert!(!a.renew(&t.pool, &t.keys, TTL).await.unwrap());
    assert!(!a.clone().release(&t.pool, &t.keys).await.unwrap());
    // B still holds it.
    assert!(Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap()
        .is_none());
    assert!(b.renew(&t.pool, &t.keys, TTL).await.unwrap());
    t.cleanup().await;
}

#[tokio::test]
async fn renew_extends_ttl() {
    let t = common::test_redis().await;
    let lease = Leases::acquire(&t.pool, &t.keys, "job:a", Duration::from_secs(5))
        .await
        .unwrap()
        .unwrap();
    assert!(lease
        .renew(&t.pool, &t.keys, Duration::from_secs(100))
        .await
        .unwrap());
    let mut conn = t.pool.connection();
    let ttl: i64 = redis::cmd("PTTL")
        .arg(t.keys.lease("job:a"))
        .query_async(&mut conn)
        .await
        .unwrap();
    assert!(ttl > 5_000, "ttl {ttl}");
    t.cleanup().await;
}

#[tokio::test]
async fn lease_has_ttl_set() {
    let t = common::test_redis().await;
    let _lease = Leases::acquire(&t.pool, &t.keys, "job:a", TTL)
        .await
        .unwrap()
        .unwrap();
    let mut conn = t.pool.connection();
    let ttl: i64 = redis::cmd("PTTL")
        .arg(t.keys.lease("job:a"))
        .query_async(&mut conn)
        .await
        .unwrap();
    assert!(ttl > 0 && ttl <= 30_000, "ttl {ttl}");
    t.cleanup().await;
}
