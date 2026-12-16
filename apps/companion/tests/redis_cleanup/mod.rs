use platform_jobs::{Keys, RedisPool};

/// Called after joining the supervisor, including before each simulated restart.
pub async fn remove_namespace(pool: &RedisPool, keys: &Keys) {
    let prefix = keys.stream_prefix();
    let namespace = prefix
        .strip_prefix("test-")
        .unwrap()
        .strip_suffix(':')
        .unwrap();
    uuid::Uuid::parse_str(namespace).unwrap();
    let mut conn = pool.connection();
    let pattern = format!("{prefix}*");
    let names: Vec<String> = redis::cmd("KEYS")
        .arg(&pattern)
        .query_async(&mut conn)
        .await
        .unwrap();
    if !names.is_empty() {
        let _: i64 = redis::cmd("DEL")
            .arg(names)
            .query_async(&mut conn)
            .await
            .unwrap();
    }
    let remaining: Vec<String> = redis::cmd("KEYS")
        .arg(pattern)
        .query_async(&mut conn)
        .await
        .unwrap();
    assert!(
        remaining.is_empty(),
        "test Redis namespace survived cleanup"
    );
}
