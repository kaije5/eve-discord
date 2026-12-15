//! Redis implementation of the kernel's one-time store: values that live briefly and are read
//! once, such as OAuth login state.

use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{OneTimeStore, PortError};

use crate::{JobsError, Keys, RedisPool};

pub struct RedisOneTimeStore {
    pool: RedisPool,
    keys: Keys,
}

impl RedisOneTimeStore {
    #[must_use]
    pub fn new(pool: RedisPool, keys: Keys) -> Self {
        Self { pool, keys }
    }
}

fn port_error(error: redis::RedisError) -> PortError {
    let error = JobsError::from(error);
    PortError::new(error.category(), error.to_string())
}

impl OneTimeStore for RedisOneTimeStore {
    fn put(&self, key: &str, value: &str, ttl: Duration) -> BoxFuture<'_, Result<bool, PortError>> {
        let key = self.keys.ephemeral(key);
        let value = value.to_owned();
        // A zero TTL would be rejected by Redis; round up to one millisecond.
        let millis = u64::try_from(ttl.as_millis()).unwrap_or(u64::MAX).max(1);
        Box::pin(async move {
            let mut conn = self.pool.connection();
            let reply: Option<String> = redis::cmd("SET")
                .arg(key)
                .arg(value)
                .arg("NX")
                .arg("PX")
                .arg(millis)
                .query_async(&mut conn)
                .await
                .map_err(port_error)?;
            Ok(reply.is_some())
        })
    }

    fn take(&self, key: &str) -> BoxFuture<'_, Result<Option<String>, PortError>> {
        let key = self.keys.ephemeral(key);
        Box::pin(async move {
            let mut conn = self.pool.connection();
            redis::cmd("GETDEL")
                .arg(key)
                .query_async(&mut conn)
                .await
                .map_err(port_error)
        })
    }
}
