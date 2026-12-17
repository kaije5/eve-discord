//! Redis implementation of the kernel's session store. A session is one key holding its
//! absolute end and workspace, with a TTL; a per-workspace set of digests lets account deletion
//! sign every browser out. Losing Redis signs everyone out and loses nothing else.

use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{PortError, SessionRecord, SessionStore, UnixMillis, WorkspaceId};

use crate::{JobsError, Keys, RedisPool};

/// Creates the session unless the digest exists, and indexes it under its workspace. The index
/// lives at least as long as its longest session.
const CREATE: &str = r"
if redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then
  redis.call('SADD', KEYS[2], ARGV[3])
  if redis.call('PTTL', KEYS[2]) < tonumber(ARGV[2]) then
    redis.call('PEXPIRE', KEYS[2], ARGV[2])
  end
  return 1
end
return 0
";

/// Deletes every session in the workspace's index and the index; returns how many existed.
const REVOKE_WORKSPACE: &str = r"
local removed = 0
for _, digest in ipairs(redis.call('SMEMBERS', KEYS[1])) do
  removed = removed + redis.call('DEL', ARGV[1] .. digest)
end
redis.call('DEL', KEYS[1])
return removed
";

pub struct RedisSessionStore {
    pool: RedisPool,
    keys: Keys,
}

impl RedisSessionStore {
    #[must_use]
    pub fn new(pool: RedisPool, keys: Keys) -> Self {
        Self { pool, keys }
    }
}

fn port_error(error: redis::RedisError) -> PortError {
    let error = JobsError::from(error);
    PortError::new(error.category(), error.to_string())
}

/// `{expires_at_millis}:{workspace}`.
fn encode(record: &SessionRecord) -> String {
    format!("{}:{}", record.expires_at.as_i64(), record.workspace)
}

/// A value that cannot be read is treated as no session: access is denied, never granted.
fn decode(raw: &str) -> Option<SessionRecord> {
    let (expires, workspace) = raw.split_once(':')?;
    Some(SessionRecord {
        workspace: workspace.parse::<WorkspaceId>().ok()?,
        expires_at: UnixMillis(expires.parse().ok()?),
    })
}

impl SessionStore for RedisSessionStore {
    fn create(
        &self,
        digest: &str,
        record: &SessionRecord,
        ttl: Duration,
    ) -> BoxFuture<'_, Result<bool, PortError>> {
        let key = self.keys.session(digest);
        let index = self.keys.session_workspace(&record.workspace);
        let value = encode(record);
        let digest = digest.to_owned();
        let millis = u64::try_from(ttl.as_millis()).unwrap_or(u64::MAX).max(1);
        Box::pin(async move {
            let mut conn = self.pool.connection();
            let created: i64 = redis::Script::new(CREATE)
                .key(key)
                .key(index)
                .arg(value)
                .arg(millis)
                .arg(digest)
                .invoke_async(&mut conn)
                .await
                .map_err(port_error)?;
            Ok(created == 1)
        })
    }

    fn get(&self, digest: &str) -> BoxFuture<'_, Result<Option<SessionRecord>, PortError>> {
        let key = self.keys.session(digest);
        Box::pin(async move {
            let mut conn = self.pool.connection();
            let raw: Option<String> = redis::cmd("GET")
                .arg(key)
                .query_async(&mut conn)
                .await
                .map_err(port_error)?;
            Ok(raw.as_deref().and_then(decode))
        })
    }

    fn revoke(&self, digest: &str) -> BoxFuture<'_, Result<(), PortError>> {
        let key = self.keys.session(digest);
        Box::pin(async move {
            let mut conn = self.pool.connection();
            let _: i64 = redis::cmd("DEL")
                .arg(key)
                .query_async(&mut conn)
                .await
                .map_err(port_error)?;
            Ok(())
        })
    }

    fn revoke_workspace(&self, workspace: &WorkspaceId) -> BoxFuture<'_, Result<u64, PortError>> {
        let index = self.keys.session_workspace(workspace);
        let prefix = self.keys.session("");
        Box::pin(async move {
            let mut conn = self.pool.connection();
            redis::Script::new(REVOKE_WORKSPACE)
                .key(index)
                .arg(prefix)
                .invoke_async(&mut conn)
                .await
                .map_err(port_error)
        })
    }
}
