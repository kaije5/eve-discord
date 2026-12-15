# Redis architecture

Authoritative source for Redis key names, streams, TTLs and the recovery process.

Status: streams, keys and the connection are implemented in Phase 2. Delayed retries, leases and recovery are added by the following Phase 2 tasks and documented here as they land.

## Keys
Every key starts with `{key_namespace}:` (`REDIS__KEY_NAMESPACE`) so environments never collide.

| Key | Type | TTL | Purpose |
|---|---|---|---|
| `jobs:market:orders`, `jobs:market:history`, `jobs:alerts:evaluate`, `jobs:notifications`, `jobs:auth:refresh`, `jobs:static-data`, `jobs:maintenance` | stream | none; never trimmed (an entry is deleted when acknowledged; the dispatcher and scheduler stop adding work at `WORKERS__BACKPRESSURE_LIMIT`) | One stream per `kernel::Queue`, consumer group `workers` |
| `jobs:dead-letter` | stream | none; trimmed to about `REDIS__STREAM_MAX_LEN` | Messages that cannot or must no longer run, with `queue`, `reason`, `raw` |
| `jobs:delayed` | sorted set | none | Retries waiting for their due time (score is unix ms) |
| `lock:{name}` | string | `REDIS__LEASE_TTL_SECS` | Ownership-aware lease; the value is the owner token |
| `tmp:{key}` | string | caller's TTL (OAuth login state: `SECURITY__OAUTH_STATE_TTL_SECS`) | One-time values for modules through `kernel::OneTimeStore`: written with `SET NX PX`, read and deleted atomically with `GETDEL`. Always has a TTL |
| `epoch` | string | none | Marks that Redis has been used; its absence, at startup or while the dispatcher runs, means Redis lost its data. The dispatcher resets unfinished outbox rows first and sets the marker after; the supervisor recreates the consumer groups when it sees `NOGROUP` |

## Streams
- Publishing uses `XADD ... MAXLEN ~`. Entries carry one field, `data`, holding the JSON job envelope.
- Consumers use `XREADGROUP` without `BLOCK` (a blocking read would stall the shared connection) and idle-poll.
- Acknowledging runs `XACK` and `XDEL`, so a stream's length is its outstanding work. Backpressure reads it.
- Abandoned messages are taken over with `XAUTOCLAIM` after `WORKERS__RECLAIM_IDLE_SECS`. The delivery count comes from `XPENDING` (one pipelined call per batch), not from the payload. The scan resumes from the cursor of the previous pass. One consumer name, `worker`, is used for every run, so restarts add no consumers. Entries this process already holds (running or waiting for a slot) are skipped when a reclaim pass returns them.
- Pub/Sub is never used for jobs.

## Failure behavior
- Connections reconnect automatically. Errors name the failure kind and never the URL, which may hold a password.
- AOF persistence is a production requirement ([ADR 0005](../adr/0005-redis-cache-and-jobs.md)); the Compose file arrives in Phase 7.
