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
| `session:{digest}` | string | the session lifetime (12 hours, absolute) | A browser session through `kernel::SessionStore` ([ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md)). `{digest}` is the SHA-256 of the cookie token, so a Redis dump holds no usable token. The value is `{expires_at_ms}:{workspace_id}`; a value that cannot be read counts as no session |
| `session-ws:{workspace_id}` | sorted set (score: session end, ms) | at least the longest session in it | Digests of a workspace's sessions, so account deletion can sign every browser out (one script deletes the sessions and the set). Ended entries are pruned on the next sign-in of that workspace and an entry is removed on sign-out, so the set does not collect login history |
| `epoch` | string | none | Marks that Redis has been used; its absence, at startup or while the dispatcher runs, means Redis lost its data. The dispatcher resets unfinished outbox rows first and sets the marker after; the supervisor recreates the consumer groups when it sees `NOGROUP` |

Losing Redis signs every browser out and loses nothing else: sessions, login state and the temporary values above are the only user-visible Redis state, and SQLite holds the accounts.

## Streams
- Publishing uses `XADD ... MAXLEN ~`. Entries carry one field, `data`, holding the JSON job envelope.
- Consumers use `XREADGROUP` without `BLOCK` (a blocking read would stall the shared connection) and idle-poll.
- Acknowledging runs `XACK` and `XDEL`, so a stream's length is its outstanding work. Backpressure reads it.
- Abandoned messages are taken over with `XAUTOCLAIM` after `WORKERS__RECLAIM_IDLE_SECS`. The delivery count comes from `XPENDING` (one pipelined call per batch), not from the payload. The scan resumes from the cursor of the previous pass. One consumer name, `worker`, is used for every run, so restarts add no consumers. Entries this process already holds (running or waiting for a slot) are skipped when a reclaim pass returns them.
- Pub/Sub is never used for jobs.

## Failure behavior
- Connections reconnect automatically. Errors name the failure kind and never the URL, which may hold a password.
- AOF persistence is a production requirement ([ADR 0005](../adr/0005-redis-cache-and-jobs.md)); the Compose file arrives in Phase 7.

## Recovery after a Redis loss
When `epoch` is missing, the dispatcher calls `outbox::recover_unfinished` in batches of 500 until it returns 0, and only then sets the marker. A crash halfway leaves the marker unset, so the next start continues; rows already reset are `pending` and are not touched again.

The rule uses durable records, not a time window (Phase 7 changed this: before, only rows published within the job retention window were recovered, and a dead-lettered job could be published again). A published row is recovered unless an execution row for its idempotency key is `succeeded`, `dead_lettered`, or `failed` for a reason other than `Abandoned`.

| State when Redis was lost | Result |
|---|---|
| Published, never started | Published again |
| Running when the process died (`running`, or `failed`/`Abandoned`) | Published again at the same attempt |
| Waiting for a retry (`retry`) | Published again with the next attempt number, available at the stored `retry_at`; the attempt limit and backoff survive |
| `succeeded` | Not recovered |
| `dead_lettered`, other `failed` | Not recovered. The dead-letter stream itself is lost with Redis; the execution row remains the record |

Duplicate stream entries are possible (a crash between publish and mark, or a second recovery) and the success guard absorbs them. Notification retry deadlines are not in this path: they live in `market_alerts_notifications` (ADR 0023) and are rebuilt by the module at startup.

Retention removes final outbox and execution details together. Unacknowledged messages have no maximum age. A compact [completion guard](../adr/0024-durable-completion-guards.md) continues to suppress late deliveries. After restoring SQLite always start with a fresh namespace so the previous epoch cannot suppress recovery.
