//! Redis Streams queues with one consumer group. Acknowledging also deletes the entry, so a
//! stream's length is the outstanding work and backpressure can read it directly.

use kernel::{JobEnvelope, Queue};
use redis::{Script, Value};
use std::time::Duration;

use crate::{JobsError, Keys, RedisPool};

pub const CONSUMER_GROUP: &str = "workers";
const FIELD: &str = "data";

/// One message delivered to a consumer.
#[derive(Debug, Clone)]
pub struct Delivery {
    pub entry_id: String,
    pub queue: Queue,
    pub raw: String,
    /// Times Redis has delivered this entry; read from the pending list, not the payload.
    pub delivery_count: u64,
}

/// One page of reclaimed deliveries and where the next page starts.
#[derive(Debug)]
pub struct Reclaimed {
    pub deliveries: Vec<Delivery>,
    /// Pass this to the next call. `0-0` means the scan reached the end and starts over.
    pub next_cursor: String,
}

/// Copies a message to the dead-letter stream, then acknowledges and deletes it.
const DEAD_LETTER: &str = r"
redis.call('XADD', KEYS[1], 'MAXLEN', '~', ARGV[1], '*', 'queue', ARGV[2], 'reason', ARGV[3], 'raw', ARGV[4])
redis.call('XACK', KEYS[2], ARGV[5], ARGV[6])
return redis.call('XDEL', KEYS[2], ARGV[6])
";

pub struct Streams;

fn text(value: &Value) -> Option<String> {
    match value {
        Value::BulkString(bytes) => Some(String::from_utf8_lossy(bytes).into_owned()),
        Value::SimpleString(s) => Some(s.clone()),
        _ => None,
    }
}

/// Parses `[[id, [field, value, ...]], ...]` into `(id, data)` pairs.
fn parse_entries(value: &Value) -> Vec<(String, String)> {
    let Value::Array(entries) = value else {
        return Vec::new();
    };
    entries
        .iter()
        .filter_map(|entry| {
            let Value::Array(parts) = entry else {
                return None;
            };
            let id = text(parts.first()?)?;
            let Value::Array(fields) = parts.get(1)? else {
                // Entry deleted while pending: Redis returns Nil fields.
                return Some((id, String::new()));
            };
            let data = fields
                .chunks(2)
                .find(|pair| pair.first().and_then(text).as_deref() == Some(FIELD))
                .and_then(|pair| pair.get(1))
                .and_then(text)
                .unwrap_or_default();
            Some((id, data))
        })
        .collect()
}

impl Streams {
    /// Creates the consumer group (and stream) for every queue. Safe to call repeatedly.
    pub async fn ensure_groups(pool: &RedisPool, keys: &Keys) -> Result<(), JobsError> {
        let mut conn = pool.connection();
        for queue in Queue::ALL {
            let result: redis::RedisResult<()> = redis::cmd("XGROUP")
                .arg("CREATE")
                .arg(keys.stream(queue))
                .arg(CONSUMER_GROUP)
                .arg("0")
                .arg("MKSTREAM")
                .query_async(&mut conn)
                .await;
            match result {
                Ok(()) => {}
                Err(e) if e.code() == Some("BUSYGROUP") => {}
                Err(e) => return Err(e.into()),
            }
        }
        Ok(())
    }

    pub async fn publish(
        pool: &RedisPool,
        keys: &Keys,
        queue: Queue,
        envelope: &JobEnvelope,
    ) -> Result<String, JobsError> {
        let json = serde_json::to_string(envelope).map_err(|e| JobsError::Codec(e.to_string()))?;
        Self::publish_raw(pool, &keys.stream(queue), &json).await
    }

    pub(crate) async fn publish_raw(
        pool: &RedisPool,
        stream: &str,
        json: &str,
    ) -> Result<String, JobsError> {
        let mut conn = pool.connection();
        // No MAXLEN: trimming would delete jobs nobody has finished. Capacity is enforced
        // before publishing (backpressure), and acknowledged entries are deleted.
        Ok(redis::cmd("XADD")
            .arg(stream)
            .arg("*")
            .arg(FIELD)
            .arg(json)
            .query_async(&mut conn)
            .await?)
    }

    /// Reads up to `count` new messages for `consumer`. Never blocks: a blocking read would
    /// stall every other command on the shared connection.
    pub async fn read(
        pool: &RedisPool,
        keys: &Keys,
        queue: Queue,
        consumer: &str,
        count: usize,
    ) -> Result<Vec<Delivery>, JobsError> {
        let mut conn = pool.connection();
        let reply: Value = redis::cmd("XREADGROUP")
            .arg("GROUP")
            .arg(CONSUMER_GROUP)
            .arg(consumer)
            .arg("COUNT")
            .arg(count)
            .arg("STREAMS")
            .arg(keys.stream(queue))
            .arg(">")
            .query_async(&mut conn)
            .await?;
        // Reply: [[stream, [[id, fields], ...]]] (RESP2) or {stream: [...]} (RESP3).
        let entries = match &reply {
            Value::Array(streams) => streams.first().and_then(|s| match s {
                Value::Array(parts) => parts.get(1).cloned(),
                _ => None,
            }),
            Value::Map(pairs) => pairs.first().map(|(_, v)| v.clone()),
            _ => None,
        };
        let parsed = entries.map(|e| parse_entries(&e)).unwrap_or_default();
        Self::with_counts(pool, keys, queue, parsed).await
    }

    /// Takes over messages idle for at least `min_idle`, from any consumer. Scans from the start.
    pub async fn reclaim(
        pool: &RedisPool,
        keys: &Keys,
        queue: Queue,
        consumer: &str,
        min_idle: Duration,
        count: usize,
    ) -> Result<Vec<Delivery>, JobsError> {
        Ok(
            Self::reclaim_from(pool, keys, queue, consumer, min_idle, "0-0", count)
                .await?
                .deliveries,
        )
    }

    /// Like [`Streams::reclaim`], starting at `cursor` (from the previous page, or `0-0`).
    pub async fn reclaim_from(
        pool: &RedisPool,
        keys: &Keys,
        queue: Queue,
        consumer: &str,
        min_idle: Duration,
        cursor: &str,
        count: usize,
    ) -> Result<Reclaimed, JobsError> {
        let mut conn = pool.connection();
        let idle_ms = u64::try_from(min_idle.as_millis()).unwrap_or(u64::MAX);
        let reply: Value = redis::cmd("XAUTOCLAIM")
            .arg(keys.stream(queue))
            .arg(CONSUMER_GROUP)
            .arg(consumer)
            .arg(idle_ms)
            .arg(cursor)
            .arg("COUNT")
            .arg(count)
            .query_async(&mut conn)
            .await?;
        // Reply: [next-cursor, [[id, fields], ...], [deleted ids]].
        let (next_cursor, parsed) = match &reply {
            Value::Array(parts) => (
                parts
                    .first()
                    .and_then(text)
                    .unwrap_or_else(|| "0-0".to_owned()),
                parts.get(1).map(parse_entries).unwrap_or_default(),
            ),
            _ => ("0-0".to_owned(), Vec::new()),
        };
        Ok(Reclaimed {
            deliveries: Self::with_counts(pool, keys, queue, parsed).await?,
            next_cursor,
        })
    }

    /// Attaches Redis's delivery count to each entry with one pipelined round trip. An entry
    /// that is no longer pending (acknowledged or deleted meanwhile) is dropped.
    async fn with_counts(
        pool: &RedisPool,
        keys: &Keys,
        queue: Queue,
        entries: Vec<(String, String)>,
    ) -> Result<Vec<Delivery>, JobsError> {
        if entries.is_empty() {
            return Ok(Vec::new());
        }
        let mut conn = pool.connection();
        let mut pipe = redis::pipe();
        for (entry_id, _) in &entries {
            // XPENDING key group id id 1 -> [[id, consumer, idle, deliveries]]
            pipe.cmd("XPENDING")
                .arg(keys.stream(queue))
                .arg(CONSUMER_GROUP)
                .arg(entry_id)
                .arg(entry_id)
                .arg(1);
        }
        let replies: Vec<Value> = pipe.query_async(&mut conn).await?;
        let mut out = Vec::with_capacity(entries.len());
        for ((entry_id, raw), pending) in entries.into_iter().zip(replies) {
            let count = match &pending {
                Value::Array(rows) => rows.first().and_then(|row| match row {
                    Value::Array(cols) => match cols.get(3) {
                        Some(Value::Int(n)) => u64::try_from(*n).ok(),
                        _ => None,
                    },
                    _ => None,
                }),
                _ => None,
            };
            let Some(delivery_count) = count else {
                continue;
            };
            out.push(Delivery {
                entry_id,
                queue,
                raw,
                delivery_count,
            });
        }
        Ok(out)
    }

    /// Acknowledges and deletes the entry.
    pub async fn ack(
        pool: &RedisPool,
        keys: &Keys,
        queue: Queue,
        entry_id: &str,
    ) -> Result<(), JobsError> {
        let mut conn = pool.connection();
        let stream = keys.stream(queue);
        redis::pipe()
            .atomic()
            .cmd("XACK")
            .arg(&stream)
            .arg(CONSUMER_GROUP)
            .arg(entry_id)
            .ignore()
            .cmd("XDEL")
            .arg(&stream)
            .arg(entry_id)
            .ignore()
            .query_async::<()>(&mut conn)
            .await?;
        Ok(())
    }

    /// Copies the raw message to the dead-letter stream with a reason and acknowledges it, in one
    /// atomic step.
    pub async fn dead_letter(
        pool: &RedisPool,
        keys: &Keys,
        queue: Queue,
        entry_id: &str,
        raw: &str,
        reason: &str,
        max_len: u64,
    ) -> Result<(), JobsError> {
        let mut conn = pool.connection();
        // A script, not MULTI: when the copy fails (wrong key type, memory limit) Redis stops
        // the script before the acknowledgement, so the message stays pending. A MULTI would
        // still run the XACK and XDEL and lose the job.
        let _: i64 = Script::new(DEAD_LETTER)
            .key(keys.dead_letter())
            .key(keys.stream(queue))
            .arg(max_len)
            .arg(queue.stream_suffix())
            .arg(reason)
            .arg(raw)
            .arg(CONSUMER_GROUP)
            .arg(entry_id)
            .invoke_async(&mut conn)
            .await?;
        Ok(())
    }

    /// Outstanding entries (undelivered plus pending).
    pub async fn depth(pool: &RedisPool, keys: &Keys, queue: Queue) -> Result<u64, JobsError> {
        let mut conn = pool.connection();
        Ok(redis::cmd("XLEN")
            .arg(keys.stream(queue))
            .query_async(&mut conn)
            .await?)
    }
}
