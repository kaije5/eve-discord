//! Redis implementation of the kernel's session store. A session is one key holding its
//! absolute end and workspace, with a TTL; a per-workspace sorted set of digests (scored by end time, pruned on sign-in, trimmed on sign-out) lets account deletion
//! sign every browser out. Losing Redis signs everyone out and loses nothing else.

use std::time::Duration;

use futures_util::future::BoxFuture;
use kernel::{PortError, SessionRecord, SessionStore, UnixMillis, WorkspaceId};

use crate::{JobsError, Keys, RedisPool};

/// Creates the session unless the digest exists, and indexes it under its workspace in a sorted
/// set scored by the session's end (Redis time, milliseconds). Entries that have already ended are
/// pruned on every create, so the index holds only live sessions plus the few that ended since the
/// last sign-in. The index lives at least as long as its longest session.
const CREATE: &str = r"
if redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then
  local t = redis.call('TIME')
  local now = t[1] * 1000 + math.floor(t[2] / 1000)
  redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now)
  redis.call('ZADD', KEYS[2], now + tonumber(ARGV[2]), ARGV[3])
  if redis.call('PTTL', KEYS[2]) < tonumber(ARGV[2]) then
    redis.call('PEXPIRE', KEYS[2], ARGV[2])
  end
  return 1
end
return 0
";

/// Deletes one session and removes it from its workspace's index (the workspace is read from the
/// stored value). Idempotent.
const REVOKE: &str = r"
local value = redis.call('GET', KEYS[1])
if value then
  local workspace = string.match(value, '^%d+:(.+)$')
  if workspace then
    redis.call('ZREM', ARGV[2] .. workspace, ARGV[1])
  end
  redis.call('DEL', KEYS[1])
end
return 1
";

/// Deletes every session in the workspace's index and the index; returns how many existed.
const REVOKE_WORKSPACE: &str = r"
local removed = 0
for _, digest in ipairs(redis.call('ZRANGE', KEYS[1], 0, -1)) do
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
        let prefix = self.keys.session_workspace_prefix();
        let digest = digest.to_owned();
        Box::pin(async move {
            let mut conn = self.pool.connection();
            let _: i64 = redis::Script::new(REVOKE)
                .key(key)
                .arg(digest)
                .arg(prefix)
                .invoke_async(&mut conn)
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
