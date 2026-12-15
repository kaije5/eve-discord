//! Ownership-aware leases: `SET NX PX` with a random token; renew and release compare the
//! token first, so a holder whose lease expired can never touch the new owner's lease.

use std::time::Duration;

use redis::Script;
use uuid::Uuid;

use crate::{JobsError, Keys, RedisPool};

const RELEASE: &str = r"
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) else return 0 end
";

const RENEW: &str = r"
if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('PEXPIRE', KEYS[1], ARGV[2]) else return 0 end
";

fn millis(ttl: Duration) -> u64 {
    u64::try_from(ttl.as_millis()).unwrap_or(u64::MAX).max(1)
}

/// A held lease. Release explicitly; there is no release on drop because release is async.
#[derive(Debug, Clone)]
pub struct Lease {
    name: String,
    token: String,
}

pub struct Leases;

impl Leases {
    /// Takes the lease `name` for `ttl`, or returns `None` when someone else holds it.
    pub async fn acquire(
        pool: &RedisPool,
        keys: &Keys,
        name: &str,
        ttl: Duration,
    ) -> Result<Option<Lease>, JobsError> {
        let token = Uuid::new_v4().to_string();
        let mut conn = pool.connection();
        let reply: Option<String> = redis::cmd("SET")
            .arg(keys.lease(name))
            .arg(&token)
            .arg("NX")
            .arg("PX")
            .arg(millis(ttl))
            .query_async(&mut conn)
            .await?;
        Ok(reply.map(|_| Lease {
            name: name.to_owned(),
            token,
        }))
    }
}

impl Lease {
    /// Extends the lease. `false` means it is no longer ours.
    pub async fn renew(
        &self,
        pool: &RedisPool,
        keys: &Keys,
        ttl: Duration,
    ) -> Result<bool, JobsError> {
        let mut conn = pool.connection();
        let n: i64 = Script::new(RENEW)
            .key(keys.lease(&self.name))
            .arg(&self.token)
            .arg(millis(ttl))
            .invoke_async(&mut conn)
            .await?;
        Ok(n == 1)
    }

    /// Frees the lease. `false` means it was already gone or owned by someone else.
    pub async fn release(self, pool: &RedisPool, keys: &Keys) -> Result<bool, JobsError> {
        let mut conn = pool.connection();
        let n: i64 = Script::new(RELEASE)
            .key(keys.lease(&self.name))
            .arg(&self.token)
            .invoke_async(&mut conn)
            .await?;
        Ok(n == 1)
    }
}
