//! Delayed retries: a sorted set scored by due time (unix ms). Promotion runs in one Lua
//! script so concurrent callers never publish a member twice.

use kernel::{JobEnvelope, Queue, UnixMillis};
use redis::Script;

use crate::{JobsError, Keys, RedisPool};

/// Member format is `"{queue suffix}\n{envelope json}"`. Compact JSON never contains a raw
/// newline, so the first newline separates the two parts.
const PROMOTE: &str = r"
local due = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, ARGV[2])
for _, member in ipairs(due) do
  local split = string.find(member, '\n', 1, true)
  local queue = string.sub(member, 1, split - 1)
  local json = string.sub(member, split + 1)
  redis.call('XADD', ARGV[3] .. queue, '*', 'data', json)
  redis.call('ZREM', KEYS[1], member)
end
return #due
";

pub struct DelayedSet;

impl DelayedSet {
    pub async fn schedule(
        pool: &RedisPool,
        keys: &Keys,
        envelope: &JobEnvelope,
        queue: Queue,
        due_at: UnixMillis,
    ) -> Result<(), JobsError> {
        let json = serde_json::to_string(envelope).map_err(|e| JobsError::Codec(e.to_string()))?;
        let member = format!("{}\n{json}", queue.stream_suffix());
        let mut conn = pool.connection();
        let _: i64 = redis::cmd("ZADD")
            .arg(keys.delayed())
            .arg(due_at.as_i64())
            .arg(member)
            .query_async(&mut conn)
            .await?;
        Ok(())
    }

    /// Moves up to `limit` due members into their streams; returns how many moved. Streams are
    /// never trimmed: an entry leaves a stream only when it is acknowledged.
    pub async fn promote_due(
        pool: &RedisPool,
        keys: &Keys,
        now: UnixMillis,
        limit: u32,
    ) -> Result<u64, JobsError> {
        let mut conn = pool.connection();
        let moved: u64 = Script::new(PROMOTE)
            .key(keys.delayed())
            .arg(now.as_i64())
            .arg(limit)
            .arg(keys.stream_prefix())
            .invoke_async(&mut conn)
            .await?;
        Ok(moved)
    }

    pub async fn len(pool: &RedisPool, keys: &Keys) -> Result<u64, JobsError> {
        let mut conn = pool.connection();
        Ok(redis::cmd("ZCARD")
            .arg(keys.delayed())
            .query_async(&mut conn)
            .await?)
    }
}
