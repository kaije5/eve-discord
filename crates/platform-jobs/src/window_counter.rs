//! Redis implementation of the kernel's window counter, used for rate limits.

use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{PortError, WindowCounter};

use crate::{JobsError, Keys, RedisPool};

/// Increments and, only when the key was just created, sets its expiry, in one step so a crash
/// cannot leave a counter that never expires.
const INCREMENT: &str = r"
local n = redis.call('INCR', KEYS[1])
if n == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
return n
";

pub struct RedisWindowCounter {
    pool: RedisPool,
    keys: Keys,
}

impl RedisWindowCounter {
    #[must_use]
    pub fn new(pool: RedisPool, keys: Keys) -> Self {
        Self { pool, keys }
    }
}

impl WindowCounter for RedisWindowCounter {
    fn increment(&self, key: &str, ttl: Duration) -> BoxFuture<'_, Result<u64, PortError>> {
        let key = self.keys.counter(key);
        // A zero TTL would be rejected by Redis; round up to one millisecond.
        let millis = u64::try_from(ttl.as_millis()).unwrap_or(u64::MAX).max(1);
        Box::pin(async move {
            let mut conn = self.pool.connection();
            redis::Script::new(INCREMENT)
                .key(key)
                .arg(millis)
                .invoke_async(&mut conn)
                .await
                .map_err(|e| {
                    let error = JobsError::from(e);
                    PortError::new(error.category(), error.to_string())
                })
        })
    }
}
