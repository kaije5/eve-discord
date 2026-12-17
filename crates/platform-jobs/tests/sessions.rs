#![allow(clippy::unwrap_used, clippy::expect_used)]
mod common;

use std::time::Duration;

use kernel::{SessionRecord, SessionStore, UnixMillis, WorkspaceId};
use platform_jobs::RedisSessionStore;

const TTL: Duration = Duration::from_secs(60);

fn store(t: &common::TestRedis) -> RedisSessionStore {
    RedisSessionStore::new(t.pool.clone(), t.keys.clone())
}

fn workspace(n: u8) -> WorkspaceId {
    format!("{n:032x}").parse().unwrap()
}

fn record(n: u8) -> SessionRecord {
    SessionRecord {
        workspace: workspace(n),
        expires_at: UnixMillis(1_700_000_000_000),
    }
}

#[tokio::test]
async fn create_is_set_if_absent_and_get_returns_the_record() {
    let t = common::test_redis().await;
    let s = store(&t);
    assert!(s.create("d1", &record(1), TTL).await.unwrap());
    assert!(!s.create("d1", &record(2), TTL).await.unwrap());
    assert_eq!(s.get("d1").await.unwrap(), Some(record(1)));
    assert_eq!(s.get("unknown").await.unwrap(), None);
    t.cleanup().await;
}

#[tokio::test]
async fn a_session_has_a_ttl_and_so_does_the_workspace_index() {
    let t = common::test_redis().await;
    let s = store(&t);
    s.create("d1", &record(1), Duration::from_secs(30))
        .await
        .unwrap();
    let mut conn = t.pool.connection();
    for key in [
        t.keys.session("d1"),
        t.keys.session_workspace(&workspace(1)),
    ] {
        let ttl: i64 = redis::cmd("PTTL")
            .arg(&key)
            .query_async(&mut conn)
            .await
            .unwrap();
        assert!(ttl > 0 && ttl <= 30_000, "{key}: ttl was {ttl}");
    }
    t.cleanup().await;
}

#[tokio::test]
async fn revoke_removes_one_session_and_is_idempotent() {
    let t = common::test_redis().await;
    let s = store(&t);
    s.create("d1", &record(1), TTL).await.unwrap();
    s.create("d2", &record(1), TTL).await.unwrap();
    s.revoke("d1").await.unwrap();
    s.revoke("d1").await.unwrap();
    assert_eq!(s.get("d1").await.unwrap(), None);
    assert_eq!(s.get("d2").await.unwrap(), Some(record(1)));
    t.cleanup().await;
}

#[tokio::test]
async fn revoke_workspace_removes_only_that_workspaces_sessions() {
    let t = common::test_redis().await;
    let s = store(&t);
    s.create("a1", &record(1), TTL).await.unwrap();
    s.create("a2", &record(1), TTL).await.unwrap();
    s.create("a3", &record(1), TTL).await.unwrap();
    s.create("b1", &record(2), TTL).await.unwrap();
    s.revoke("a3").await.unwrap();
    assert_eq!(s.revoke_workspace(&workspace(1)).await.unwrap(), 2);
    assert_eq!(s.get("a1").await.unwrap(), None);
    assert_eq!(s.get("a2").await.unwrap(), None);
    assert_eq!(s.get("b1").await.unwrap(), Some(record(2)));
    assert_eq!(s.revoke_workspace(&workspace(1)).await.unwrap(), 0);
    t.cleanup().await;
}

#[tokio::test]
async fn sessions_vanish_when_redis_loses_its_data() {
    let t = common::test_redis().await;
    let s = store(&t);
    s.create("d1", &record(1), TTL).await.unwrap();
    let mut conn = t.pool.connection();
    let _: i64 = redis::cmd("DEL")
        .arg(t.keys.session("d1"))
        .query_async(&mut conn)
        .await
        .unwrap();
    assert_eq!(s.get("d1").await.unwrap(), None);
    t.cleanup().await;
}
