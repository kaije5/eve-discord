# EVE Companion Phase 2 (Persistence and Workers) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `kernel`, `platform-storage` and `platform-jobs` crates that give modules a SQLite store with migrations and a transactional outbox, and a Redis Streams job system (typed jobs, consumers, retries, dead letters, leases, scheduler, bounded supervisor), wired into `apps/companion` and proven by failure-injection tests.

**Architecture:** `kernel` holds dependency-light primitives (ids, `Clock`, error categories, `JobEnvelope`, `Job`, `Queue`, `Module`). `platform-storage` owns the SQLx pool, the single shared migration history and the SQLite repositories (outbox, job executions, scheduled jobs). `platform-jobs` owns Redis (streams, delayed-retry set, leases) and the long-running services (consumers, supervisor, outbox dispatcher, scheduler). Schedule due-times live in SQLite and reach Redis through the outbox, so Redis loss never loses the schedule (ADR 0017).

**Tech Stack:** sqlx 0.9.1 (`sqlite`, `runtime-tokio`, `migrate`; runtime `sqlx::query`, never the `query!` macros), redis 1.8.5 (`tokio-comp`, `connection-manager`, `streams`, `script`), serde, serde_json, uuid 1.29.3 (`v4`, `serde`), rand 0.10.5, futures-util, tokio-util, thiserror. Dev: proptest 1.12.0. Versions: `docs/research/rust-dependencies.md`.

**Spec:** `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md` §5, §5.1, §6 (Redis, Migrations). Source requirements: `docs/product/master-prompt.md` §4.3, §4.4, §11, §11.8, §12, §13, §14, §15, §24, §28 Phase 2, §30 (Worker functionality, Persistence).

## Global Constraints
- Phase 1 Global Constraints still hold (stable `1.99.1`, `--locked`, no `unwrap`/`expect` in production paths, secrets via `secrecy`, no wall clock in domain logic).
- Modules never depend on each other; `kernel` depends on no platform crate; domain code sees no SQLx or Redis types. Only `platform-storage` imports `sqlx`; only `platform-jobs` imports `redis`.
- SQLite: WAL, `foreign_keys = ON`, busy timeout from config, no transaction spans a network call, parameterized SQL only. Timestamps are UTC unix milliseconds in `INTEGER` columns (`kernel::UnixMillis`). Discord and EVE ids are `u64` in code and stored as `INTEGER` through a checked conversion to `i64` (error on overflow, never wrap).
- Redis: every key and stream starts with `{key_namespace}:`; temporary data has a TTL; AOF is a deployment requirement (Phase 7); Pub/Sub is never used for jobs. Retry backoff uses the delayed sorted set, never a sleeping task.
- Stream names (§13): `jobs:market:orders`, `jobs:market:history`, `jobs:alerts:evaluate`, `jobs:notifications`, `jobs:auth:refresh`, `jobs:static-data`, `jobs:maintenance`, `jobs:dead-letter`. Consumer group `workers`.
- Delivery is at-least-once; the supervisor never runs a job whose `idempotency_key` already succeeded.
- Worker defaults come from `WorkersSection` (global concurrency 16, timeout 60 s, 5 attempts, scheduler interval 5 s) and `RedisSection` (`stream_max_len` 10,000, `lease_ttl` 60 s).
- One task per spawned job; never a task per user or alert. Long-running services: consumers, reclaimer, promoter, dispatcher, scheduler.
- Tests inject `Clock`; no `sleep` in tests. Redis integration tests read `REDIS_URL` and **fail** (not skip) when it is unset or unreachable; each test uses a random key namespace and deletes its keys. Local run: `podman run --rm -d -p 6379:6379 redis:7.4`, then `REDIS_URL=redis://127.0.0.1:6379 cargo test --workspace --all-features`.
- Behavior changes update the owning doc in the same task; `bash scripts/check-docs.sh` stays green.

## Review Focus
1. Redis unreachable or restarted while services run: consumers, promoter and dispatcher keep running and reconnect; pending outbox rows stay pending and publish after recovery (Tasks 10, 13).
2. Crash after publish but before `mark_published`: the job is published twice, and the second delivery causes no second business effect (Tasks 9, 10, 13).
3. Worker dies holding an unacked message: the message is reclaimed after the idle time, its delivery count rises, and it ends in the dead-letter stream after the redelivery limit (Tasks 6, 9, 13).
4. A lease expires while its holder still runs: the old holder's `release` and `renew` never touch the new owner's lease (Tasks 8, 13).
5. Poison messages (invalid JSON, unknown `job_type`, `schema_version` newer than the handler supports): dead-lettered once with a reason, never redelivered forever, never crashing the consumer (Tasks 9, 13).
6. Redis data loss (empty Redis after restart): outbox rows already marked published whose job did not succeed are republished; the schedule is intact because it lives in SQLite (Tasks 10, 11, 13).

---

### Task 1: Kernel primitives (ids, clock, errors)

**Files:**
- Create: `crates/kernel/{Cargo.toml,src/lib.rs,src/ids.rs,src/clock.rs,src/error.rs}`
- Modify: `Cargo.toml` (members; workspace deps `serde`, `serde_json`, `uuid`, `rand`, `proptest`)

**Interfaces:**
- Produces:
  - `pub struct UnixMillis(pub i64)` (`Copy, Ord, Serialize, Deserialize`; `fn plus(self, Duration) -> UnixMillis` saturating; `fn as_i64(self) -> i64`).
  - `pub trait Clock: Send + Sync { fn now(&self) -> UnixMillis; }`, `pub struct SystemClock`, `pub struct ManualClock` (`new(UnixMillis)`, `advance(Duration)`, `set(UnixMillis)`); `ManualClock` is public because other crates' tests use it.
  - `pub struct DiscordUserId(u64)`, `EveCharacterId(u64)`, `RegionId(u32)`, `TypeId(u32)`; each has `new` and `get`. The two `u64` ids also have `to_db(self) -> Result<i64, IdError>` and `from_db(i64) -> Result<Self, IdError>` (negative or above `i64::MAX` is `IdError`).
  - `pub enum ErrorCategory { Validation, Authentication, Authorization, Configuration, TransientInfra, PermanentInfra, RateLimited, UpstreamProtocol, MissingData, StaleData }` and `pub enum RetryClass { Transient, RateLimited { retry_after: Option<Duration> }, Permanent }`, with `ErrorCategory::retry_class(self, retry_after: Option<Duration>) -> RetryClass` (TransientInfra and StaleData give Transient; RateLimited gives RateLimited; everything else Permanent).

- [ ] **Step 1: Write failing tests**: `unix_millis_plus_saturates_at_i64_max`, `manual_clock_advances_without_sleeping`, `discord_id_round_trips_through_i64`, `discord_id_above_i64_max_is_rejected` (`u64::MAX` and `1<<63` give `IdError::Overflow`), `from_db_rejects_negative`, `retry_class_mapping_is_total` (all ten categories asserted), proptest `id_db_round_trip` for every `u64 < 1<<63`.
- [ ] **Step 2: Run** `cargo test -p kernel`. Expected: FAIL (items not defined).
- [ ] **Step 3: Implement** the types in the named files.
- [ ] **Step 4: Run** `cargo test -p kernel`, then the four CI commands. Expected: pass.
- [ ] **Step 5: Commit** `add kernel primitives`.

### Task 2: Kernel jobs, events and the Module contract

**Files:**
- Create: `crates/kernel/src/job.rs`, `src/queue.rs`, `src/event.rs`, `src/module.rs`
- Modify: `crates/kernel/src/lib.rs`, `crates/kernel/Cargo.toml` (`futures-util`, `tokio-util`)

**Interfaces:**
- Consumes: Task 1 `UnixMillis`, `Clock`, `ErrorCategory`.
- Produces:
  - `pub enum Queue { MarketOrders, MarketHistory, AlertsEvaluate, Notifications, AuthRefresh, StaticData, Maintenance }` with `fn stream_suffix(self) -> &'static str` (the §13 names without namespace, for example `"jobs:market:orders"`), `Queue::ALL: [Queue; 7]` and `Queue::from_suffix(&str) -> Option<Queue>`.
  - `pub trait Job: Serialize + DeserializeOwned + Send + 'static { const JOB_TYPE: &'static str; const SCHEMA_VERSION: u16; const MIN_SCHEMA_VERSION: u16 = Self::SCHEMA_VERSION; const QUEUE: Queue; }`
  - `pub struct JobEnvelope { job_id: Uuid, job_type: String, schema_version: u16, created_at: UnixMillis, scheduled_for: UnixMillis, attempt: u32, correlation_id: Uuid, idempotency_key: String, payload: serde_json::Value }` (all `pub`, serde; unknown fields are ignored so older consumers tolerate additions). `JobEnvelope::new<J: Job>(job: &J, idempotency_key: impl Into<String>, correlation_id: Uuid, now: UnixMillis, scheduled_for: UnixMillis) -> Result<JobEnvelope, serde_json::Error>` (attempt 0, random `job_id`) and `fn decode<J: Job>(&self) -> Result<J, DecodeError>` with `DecodeError::{WrongType, UnsupportedSchema { got: u16, supported: RangeInclusive<u16> }, Payload(String)}`; `decode` checks type, then schema range, then payload.
  - `pub struct DomainEvent { event_type: String, schema_version: u16, idempotency_key: String, correlation_id: Uuid, payload: serde_json::Value }` (serde).
  - `pub struct WorkerOptions { timeout: Option<Duration>, max_attempts: Option<u32>, concurrency: u32 }`, `pub struct JobContext { job_id: Uuid, correlation_id: Uuid, attempt: u32, idempotency_key: String, clock: Arc<dyn Clock>, cancel: CancellationToken }`, `pub struct JobError { category: ErrorCategory, retry_after: Option<Duration>, message: String }` (message is for logs and never reaches Discord users; no secrets).
  - `pub struct BoxedJobRegistration { job_type: &'static str, min_schema: u16, max_schema: u16, queue: Queue, options: WorkerOptions, handler: Arc<dyn Fn(JobContext, JobEnvelope) -> BoxFuture<'static, Result<(), JobError>> + Send + Sync> }`, `pub trait JobRegistrar { fn register_boxed(&mut self, registration: BoxedJobRegistration); }` and the free generic `pub fn register<J: Job, F, Fut>(registrar: &mut dyn JobRegistrar, options: WorkerOptions, handler: F) where F: Fn(JobContext, J) -> Fut + Send + Sync + 'static, Fut: Future<Output = Result<(), JobError>> + Send + 'static` that decodes the envelope (a `DecodeError` becomes `JobError` with `ErrorCategory::Validation`).
  - `pub trait Module: Send + Sync { fn name(&self) -> &'static str; fn register_jobs(&self, registrar: &mut dyn JobRegistrar); }`. Commands, event subscriptions, schedules and migrations are not in the trait yet; the phase that first needs each adds it. Migrations stay in the shared `migrations/` directory (ADR 0017). `NotificationSink` and other ports arrive in Phase 6.

- [ ] **Step 1: Write failing tests**: `queue_names_match_spec` (all seven suffixes and `from_suffix` round trip), `envelope_json_round_trip`, `decode_rejects_wrong_job_type`, `decode_rejects_newer_schema` (`UnsupportedSchema`), `decode_accepts_older_schema_within_min` (an old payload lacking a new `#[serde(default)]` field decodes), `envelope_ignores_unknown_fields`, `register_wraps_typed_handler` (a test `Job` registered on a fake `JobRegistrar`; the boxed handler runs the typed handler for a valid envelope and returns a `Validation` `JobError` for a bad payload).
- [ ] **Step 2: Run** `cargo test -p kernel`. Expected: FAIL.
- [ ] **Step 3: Implement** as specified.
- [ ] **Step 4: Run** `cargo test -p kernel` and clippy. Expected: pass.
- [ ] **Step 5: Commit** `add job envelope, queues and module contract to kernel`.

### Task 3: Storage pool, migration runner, first migration

**Files:**
- Create: `crates/platform-storage/{Cargo.toml,src/lib.rs,src/pool.rs,src/error.rs,tests/pool.rs,tests/migrate.rs}`, `migrations/0001_platform_core.sql`
- Modify: `Cargo.toml` (members, `sqlx`), `docs/architecture/database.md`, `docs/operations/backup-restore.md` (WAL note only)

**Interfaces:**
- Consumes: `kernel::ErrorCategory`.
- Produces:
  - `pub struct StorageConfig { pub path: PathBuf, pub max_connections: u32, pub busy_timeout: Duration }`.
  - `pub struct Database` wrapping `sqlx::SqlitePool`: `async fn connect(&StorageConfig) -> Result<Database, StorageError>` (creates the file and missing parent directory; WAL, `foreign_keys=ON`, `synchronous=NORMAL`, busy timeout), `fn pool(&self) -> &SqlitePool`, `async fn migrate(&self) -> Result<(), StorageError>` (embedded `sqlx::migrate!("../../migrations")`), `async fn close(&self)`.
  - `pub enum StorageError { Open(String), Migrate(String), Query(String), Conflict, NotFound }` with `From<sqlx::Error>` (unique violation maps to `Conflict`) and `category() -> ErrorCategory` (busy, locked, I/O: `TransientInfra`; others `PermanentInfra`). Messages never contain SQL parameters.
  - Migration `0001_platform_core.sql` creates, for Tasks 4, 5 and 11:
    - `outbox(id INTEGER PRIMARY KEY AUTOINCREMENT, event_id TEXT NOT NULL UNIQUE, event_type TEXT NOT NULL, queue TEXT NOT NULL, envelope TEXT NOT NULL, idempotency_key TEXT NOT NULL, status TEXT NOT NULL CHECK (status IN ('pending','published','failed')), attempts INTEGER NOT NULL DEFAULT 0, available_at INTEGER NOT NULL, created_at INTEGER NOT NULL, published_at INTEGER, last_error TEXT)`; indexes `(status, available_at)` and `(idempotency_key)`.
    - `job_executions(job_id TEXT NOT NULL, attempt INTEGER NOT NULL, job_type TEXT NOT NULL, idempotency_key TEXT NOT NULL, correlation_id TEXT NOT NULL, status TEXT NOT NULL CHECK (status IN ('running','succeeded','retry','failed','dead_lettered','skipped_duplicate')), started_at INTEGER NOT NULL, finished_at INTEGER, error_category TEXT, error_message TEXT, PRIMARY KEY (job_id, attempt))`; **unique partial index** `ux_job_executions_success ON job_executions(idempotency_key) WHERE status = 'succeeded'`; index `(finished_at)`.
    - `scheduled_jobs(schedule_key TEXT PRIMARY KEY, queue TEXT NOT NULL, job_type TEXT NOT NULL, schema_version INTEGER NOT NULL, payload TEXT NOT NULL, interval_ms INTEGER CHECK (interval_ms IS NULL OR interval_ms > 0), next_run_at INTEGER NOT NULL, enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)), updated_at INTEGER NOT NULL)`; index `(enabled, next_run_at)`.

- [ ] **Step 1: Write failing tests** (temp-dir database): `connect_enables_wal_and_foreign_keys` (`PRAGMA journal_mode` is `wal`, `foreign_keys` is 1), `connect_creates_missing_parent_directory`, `migrate_on_fresh_database_creates_all_tables`, `migrate_twice_is_a_no_op`, `success_unique_index_rejects_second_success_for_same_key` (raw inserts; second gives `StorageError::Conflict`), `outbox_status_check_rejects_unknown_value`.
- [ ] **Step 2: Run** `cargo test -p platform-storage`. Expected: FAIL.
- [ ] **Step 3: Implement** with `SqliteConnectOptions` (`create_if_missing`, `journal_mode(Wal)`, `foreign_keys(true)`, `busy_timeout`) and `SqlitePoolOptions::max_connections`.
- [ ] **Step 4: Fill `docs/architecture/database.md`** (status Phase 2: pragmas, timestamp and id conventions, table purposes, shared migration history, naming: platform tables unprefixed, module tables `<module>_*`). Run crate tests, the CI commands and `bash scripts/check-docs.sh`. Expected: pass.
- [ ] **Step 5: Commit** `add sqlite storage crate, migrations and core tables`.

### Task 4: Outbox repository

**Files:**
- Create: `crates/platform-storage/src/outbox.rs`, `crates/platform-storage/tests/outbox.rs`
- Modify: `crates/platform-storage/src/lib.rs`, `crates/platform-storage/Cargo.toml` (depend on `kernel`)

**Interfaces:**
- Consumes: `Database`, `kernel::{JobEnvelope, Queue, UnixMillis}`.
- Produces (free functions on `pub mod outbox`; producers pass their own transaction so the outbox row commits with their result):
  - `pub async fn enqueue(tx: &mut sqlx::SqliteConnection, event_type: &str, queue: Queue, envelope: &JobEnvelope, now: UnixMillis) -> Result<i64, StorageError>`; `event_id` is the envelope `job_id`; a second enqueue with the same `queue` and `idempotency_key` returns the existing id and writes nothing.
  - `pub async fn claim_batch(db: &Database, now: UnixMillis, limit: u32) -> Result<Vec<OutboxRow>, StorageError>`: pending rows with `available_at <= now`, ordered by `id`. No cross-call locking; exactly one dispatcher runs (documented).
  - `pub async fn mark_published(db: &Database, id: i64, now: UnixMillis)`; `pub async fn mark_attempt_failed(db: &Database, id: i64, retry_at: UnixMillis, error: &str, max_attempts: u32)` (increments `attempts`, sets `available_at = retry_at`, status `failed` when `attempts >= max_attempts`, error truncated to 500 chars).
  - `pub async fn reset_unfinished_published(db: &Database, since: UnixMillis) -> Result<u64, StorageError>`: sets rows `published` since `since` back to `pending` unless a `job_executions` row with the same `idempotency_key` has status `succeeded` (Redis-loss reconcile, Task 10).
  - `pub async fn pending_count(db) -> Result<u64, StorageError>`, `pub async fn delete_published_before(db, cutoff: UnixMillis, batch: u32) -> Result<u64, StorageError>`.
  - `pub struct OutboxRow { id: i64, event_type: String, queue: Queue, envelope: JobEnvelope, idempotency_key: String, attempts: u32 }`.

- [ ] **Step 1: Write failing tests**: `enqueue_is_visible_only_after_commit` (rolled-back tx leaves no row), `enqueue_same_idempotency_key_twice_returns_one_row`, `claim_batch_skips_rows_not_yet_available`, `claim_batch_orders_by_id_and_respects_limit`, `mark_published_removes_from_claims`, `mark_attempt_failed_sets_failed_after_max_attempts`, `reset_unfinished_published_skips_rows_whose_job_succeeded`, `delete_published_before_deletes_in_bounded_batches`.
- [ ] **Step 2: Run** `cargo test -p platform-storage --test outbox`. Expected: FAIL.
- [ ] **Step 3: Implement** with parameterized `sqlx::query`; an unknown queue name in a row maps to `StorageError::Query`.
- [ ] **Step 4: Run** crate tests and clippy. Expected: pass.
- [ ] **Step 5: Commit** `add transactional outbox repository`.

### Task 5: Job execution and scheduled-job repositories

**Files:**
- Create: `crates/platform-storage/src/executions.rs`, `src/schedule.rs`, `tests/executions.rs`, `tests/schedule.rs`
- Modify: `crates/platform-storage/src/lib.rs`

**Interfaces:**
- Consumes: Task 3 schema, `JobEnvelope`, `Queue`.
- Produces:
  - `pub mod executions`: `start(db, envelope: &JobEnvelope, now) -> Result<(), StorageError>` (status `running`; the same `(job_id, attempt)` twice is a no-op), `finish(db, job_id: Uuid, attempt: u32, outcome: ExecutionOutcome, now)` with `ExecutionOutcome::{Succeeded, Retry{category, message}, Failed{category, message}, DeadLettered{category, message}, SkippedDuplicate}` (a second `Succeeded` for an `idempotency_key` returns `StorageError::Conflict`), `has_succeeded(db, idempotency_key: &str) -> Result<bool, _>`, `delete_finished_before(db, cutoff, batch) -> Result<u64, _>`. Messages truncated to 500 chars.
  - `pub mod schedule`: `ScheduleSpec { schedule_key: String, queue: Queue, job_type: String, schema_version: u16, payload: serde_json::Value, interval: Option<Duration>, first_run_at: UnixMillis }`, `upsert(db, &ScheduleSpec, now)`, `set_enabled(db, key, enabled, now)`, `remove(db, key)`, `due(tx: &mut SqliteConnection, now, limit: u32) -> Result<Vec<ScheduledJob>, _>`, `advance(tx, key, next_run_at: UnixMillis)`, `remove_in_tx(tx, key)`, `count_enabled(db)`. `due` and `advance` run inside the caller's transaction so the scheduler can enqueue outbox rows atomically (Task 11).

- [ ] **Step 1: Write failing tests**: `start_then_finish_succeeded_records_times`, `second_success_for_same_key_conflicts`, `retry_and_failed_rows_do_not_block_a_later_success`, `has_succeeded_false_before_and_true_after`, `delete_finished_before_keeps_running_rows`, `upsert_replaces_payload_and_interval`, `due_returns_only_enabled_rows_at_or_before_now`, `one_shot_removed_in_tx_after_firing`, `disabled_schedule_is_never_due`.
- [ ] **Step 2: Run** `cargo test -p platform-storage`. Expected: FAIL.
- [ ] **Step 3: Implement** with parameterized queries.
- [ ] **Step 4: Run** crate tests and clippy. Expected: pass.
- [ ] **Step 5: Commit** `add job execution and schedule repositories`.

### Task 6: Redis connection, key namespace and stream queues

**Files:**
- Create: `crates/platform-jobs/{Cargo.toml,src/lib.rs,src/config.rs,src/keys.rs,src/redis_conn.rs,src/streams.rs,src/error.rs,tests/common/mod.rs,tests/streams.rs}`
- Modify: `Cargo.toml` (members, `redis`), `docs/architecture/redis.md`

**Interfaces:**
- Consumes: `kernel::{JobEnvelope, Queue, ErrorCategory}`, `platform_storage::StorageError`.
- Produces:
  - `pub struct JobsConfig { redis_url: SecretString, key_namespace: String, stream_max_len: u64, lease_ttl: Duration, reclaim_idle: Duration, global_concurrency: u32, default_timeout: Duration, default_max_attempts: u32, retry_base: Duration, retry_max: Duration, outbox_batch: u32, outbox_poll_interval: Duration, scheduler_interval: Duration, backpressure_limit: u64, job_retention: Duration }`; `Debug` redacts the URL.
  - `pub struct Keys` (`Keys::new(namespace) -> Result<Keys, JobsError>` rejects empty): `stream(Queue) -> String`, `dead_letter() -> String`, `delayed() -> String` (`jobs:delayed`), `lease(&str) -> String`, `epoch() -> String`; each is `{ns}:{name}`.
  - `pub struct RedisPool` wrapping `redis::aio::ConnectionManager`; `connect(&JobsConfig) -> Result<RedisPool, JobsError>`; the error text never contains the URL.
  - `pub enum JobsError { Redis(String), Codec(String), Storage(StorageError), Config(String) }` with `category()` (`Redis`: `TransientInfra`).
  - `pub struct Streams` (associated fns): `ensure_groups(&RedisPool, &Keys)` (XGROUP CREATE with MKSTREAM, tolerates BUSYGROUP), `publish(pool, keys, queue, &JobEnvelope, max_len) -> Result<String, JobsError>` (XADD with `MAXLEN ~`), `read(pool, keys, queue, consumer: &str, count: usize, block: Duration) -> Result<Vec<Delivery>, _>` (XREADGROUP `>`), `ack(pool, keys, queue, entry_id)`, `reclaim(pool, keys, queue, consumer, min_idle: Duration, count) -> Result<Vec<Delivery>, _>` (XAUTOCLAIM), `dead_letter(pool, keys, queue, entry_id, raw: &str, reason: &str, max_len)` (XADD to the dead-letter stream with fields `queue`, `reason`, `raw`, then XACK), `depth(pool, keys, queue) -> Result<u64, _>` (XLEN).
  - `pub struct Delivery { entry_id: String, queue: Queue, raw: String, delivery_count: u64 }`; `delivery_count` comes from `XPENDING` so poison handling does not trust the payload.

- [ ] **Step 1: Write `tests/common/mod.rs`**: `async fn test_redis() -> TestRedis` reads `REDIS_URL` (panics with "REDIS_URL must be set; see docs/development/testing.md" when missing), builds a `JobsConfig` with random namespace `test-<uuid>`, exposes `keys`, `pool`, and `async fn cleanup(self)` that SCANs and DELs `{ns}:*`.
- [ ] **Step 2: Write failing tests** in `tests/streams.rs`: `keys_are_namespaced`, `empty_namespace_is_rejected`, `publish_then_read_delivers_envelope_to_exactly_one_consumer`, `ack_removes_entry_from_pending`, `unacked_delivery_is_reclaimed_by_another_consumer` (`min_idle = Duration::ZERO`; `delivery_count` is 2 after reclaim), `dead_letter_acks_and_records_reason`, `publish_trims_stream_to_approximate_max_len`, `ensure_groups_is_idempotent`, `connect_error_does_not_contain_password` (URL with password to a closed port; the error string lacks the password).
- [ ] **Step 3: Run** `cargo test -p platform-jobs --test streams` with Redis up. Expected: FAIL.
- [ ] **Step 4: Implement** `Streams` with `redis::cmd`; `XAUTOCLAIM` parsing handles the Redis 7.4 three-element reply.
- [ ] **Step 5: Fill `docs/architecture/redis.md`** (key table with TTLs, streams, group, delayed set, epoch key, behavior when Redis is unreachable, restarts or loses data). Run crate tests, the CI commands and the docs check. Expected: pass.
- [ ] **Step 6: Commit** `add redis streams queue layer`.

### Task 7: Retry policy and delayed-retry set

**Files:**
- Create: `crates/platform-jobs/src/retry.rs`, `src/delayed.rs`, `tests/retry.rs`, `tests/delayed.rs`

**Interfaces:**
- Consumes: `Keys`, `RedisPool`, `kernel::{RetryClass, UnixMillis}`.
- Produces:
  - `pub trait Jitter: Send + Sync { fn fraction(&self) -> f64 }` (value in `[0,1)`), `OsJitter`, `FixedJitter(pub f64)`.
  - `pub struct RetryPolicy { base: Duration, max: Duration, max_attempts: u32 }`; `decide(&self, attempts_made: u32 /* at least 1 */, class: RetryClass, jitter: &dyn Jitter) -> RetryDecision` with `RetryDecision::{RetryAfter(Duration), DeadLetter}`. Rule: `Permanent`, or `attempts_made >= max_attempts`, gives `DeadLetter`; otherwise delay `min(max, base * 2^(attempts_made-1))` scaled by `0.5 + 0.5 * jitter` (equal jitter); `RateLimited{retry_after: Some(d)}` uses `min(max, max(d, computed))`.
  - `pub struct DelayedSet`: `schedule(pool, keys, &JobEnvelope, queue: Queue, due_at: UnixMillis)` (ZADD; member is JSON `{queue, envelope}`), `promote_due(pool, keys, now: UnixMillis, limit: u32, max_len: u64) -> Result<u64, _>` using one **Lua script** that reads up to `limit` due members, XADDs each to its stream and ZREMs it atomically, `len(pool, keys)`.

- [ ] **Step 1: Write failing tests**: unit `permanent_goes_straight_to_dead_letter`, `delay_doubles_per_attempt_until_cap` (`FixedJitter(1.0)` gives exactly base·2^(n-1), capped), `jitter_stays_within_half_to_full`, `rate_limit_retry_after_is_respected_but_capped`, `exhausted_attempts_dead_letter`, proptest `delay_never_exceeds_max_and_never_zero`; Redis `promote_due_moves_only_due_members_to_their_stream`, `promote_due_is_atomic_under_two_concurrent_callers` (two joined calls; each member delivered exactly once), `promote_due_respects_limit`, `member_survives_until_promoted`.
- [ ] **Step 2: Run** `cargo test -p platform-jobs`. Expected: FAIL.
- [ ] **Step 3: Implement** `RetryPolicy` as pure code and `DelayedSet` with `redis::Script`.
- [ ] **Step 4: Run** tests and clippy. Expected: pass.
- [ ] **Step 5: Commit** `add retry policy and delayed retry set`.

### Task 8: Ownership-aware leases

**Files:**
- Create: `crates/platform-jobs/src/lease.rs`, `tests/lease.rs`

**Interfaces:**
- Consumes: `Keys::lease`, `RedisPool`.
- Produces: `Leases::acquire(pool, keys, name: &str, ttl: Duration) -> Result<Option<Lease>, JobsError>` (`SET key token NX PX ttl`, token is a random uuid); `pub struct Lease { name: String, token: String }` with `renew(&self, pool, keys, ttl) -> Result<bool, JobsError>` and `release(self, pool, keys) -> Result<bool, JobsError>`, both Lua compare-token-then-act, so a stale holder gets `false` and changes nothing. No release on drop (async); callers release explicitly.

- [ ] **Step 1: Write failing tests**: `second_acquire_while_held_returns_none`, `release_then_acquire_succeeds`, `release_with_wrong_token_does_not_free_lease`, `stale_holder_cannot_renew_or_release_new_owners_lease` (delete the key to simulate expiry, acquire as B, assert A's `renew` and `release` return false and B still holds), `renew_extends_ttl` (`PTTL` increases), `lease_has_ttl_set`.
- [ ] **Step 2: Run** `cargo test -p platform-jobs --test lease`. Expected: FAIL.
- [ ] **Step 3: Implement** with two `redis::Script`s.
- [ ] **Step 4: Run** tests and clippy. Expected: pass.
- [ ] **Step 5: Commit** `add ownership-aware redis leases`.

### Task 9: Handler registry, consumers and supervisor

**Files:**
- Create: `crates/platform-jobs/src/registry.rs`, `src/supervisor.rs`, `src/metrics.rs`, `tests/supervisor.rs`
- Modify: `crates/platform-jobs/src/lib.rs`, `crates/platform-jobs/Cargo.toml` (`tracing`)

**Interfaces:**
- Consumes: Tasks 2, 5, 6, 7, 8.
- Produces:
  - `pub struct Registry` implementing `kernel::JobRegistrar`; `Registry::new()`; `register_boxed` records a duplicate `job_type` as an error (no panic); `finish(self) -> Result<RegistryReady, JobsError>` surfaces it.
  - `pub struct Supervisor::new(db: Database, redis: RedisPool, keys: Keys, cfg: JobsConfig, registry: RegistryReady, clock: Arc<dyn Clock>, jitter: Arc<dyn Jitter>)` and `pub async fn run(self, shutdown: CancellationToken, grace: Duration) -> Result<(), JobsError>`; `pub fn metrics(&self) -> Arc<JobMetrics>`.
  - Runs, per queue that has a handler: one consumer loop (`Streams::read` with a block time), a reclaimer tick every `reclaim_idle / 2`, and one promoter loop (`DelayedSet::promote_due`). Per delivery it spawns **one** task into a `JoinSet`, bounded by a global `Semaphore(global_concurrency)` and a per-`job_type` semaphore (`WorkerOptions.concurrency`); permits are acquired **before** more messages are read (backpressure).
  - Per-delivery pipeline, in this order: (1) decode raw JSON to `JobEnvelope`, failure dead-letters with reason `invalid_envelope`; (2) find the handler, missing gives `unknown_job_type`; (3) schema outside the handler range gives `unsupported_schema`; (4) `delivery_count > 2 * max_attempts` gives `redelivery_limit` (crash-loop guard); (5) `has_succeeded(idempotency_key)` true records `SkippedDuplicate` and acks; (6) acquire lease `job:{idempotency_key}` for `lease_ttl`; none means another worker is running it: do not ack, leave pending for later reclaim; (7) `executions::start`, run the handler under `tokio::time::timeout` and the shutdown-linked `cancel` token, renewing the lease every `lease_ttl / 3`; (8) `Ok`: finish `Succeeded`, ack, release lease; (9) `Err` or timeout (category `TransientInfra`): `RetryPolicy::decide(attempt + 1, class, jitter)`; `RetryAfter` writes the envelope with `attempt + 1` to the delayed set **then** acks (a crash between the two yields a duplicate, tolerated) and finishes `Retry`; `DeadLetter` dead-letters, finishes `DeadLettered` and logs `tracing::error!` with job id, type, correlation id and category (never the payload). The lease is released in every branch.
  - `JobMetrics` (atomics) with `started`, `succeeded`, `retried`, `dead_lettered`, `skipped_duplicate`, `in_flight`, `max_in_flight` and `snapshot()`; Prometheus export is Phase 7.
  - Shutdown: stop reading on cancel, wait for in-flight tasks up to `grace`, then cancel their tokens; unacked messages stay pending for reclaim.

- [ ] **Step 1: Write failing tests** (real Redis, temp SQLite, `ManualClock`, `FixedJitter`, a test `Job` `Echo`, handlers controlled by channels): `successful_job_runs_once_and_records_succeeded`, `duplicate_delivery_of_succeeded_key_is_skipped_without_running_handler`, `concurrent_duplicates_run_handler_once`, `transient_error_schedules_retry_with_attempt_plus_one_and_acks`, `permanent_error_dead_letters_immediately`, `exhausted_attempts_dead_letter_with_reason`, `handler_timeout_is_retried_as_transient` (use `tokio::time::pause`), `invalid_json_is_dead_lettered_once_with_reason_invalid_envelope`, `unknown_job_type_is_dead_lettered`, `newer_schema_version_is_dead_lettered_as_unsupported_schema`, `global_concurrency_is_never_exceeded` (limit 2, ten jobs, `max_in_flight` is 2), `per_type_concurrency_is_never_exceeded`, `unacked_message_from_dead_consumer_is_reclaimed_and_delivery_count_rises`, `crash_looping_message_is_dead_lettered_by_redelivery_limit`, `shutdown_stops_reading_and_leaves_inflight_unacked_when_grace_expires`, `duplicate_registration_is_an_error`.
- [ ] **Step 2: Run** `cargo test -p platform-jobs --test supervisor`. Expected: FAIL.
- [ ] **Step 3: Implement** `Registry`, `Supervisor` and `JobMetrics`; handlers receive `kernel::JobContext`.
- [ ] **Step 4: Run** `cargo test -p platform-jobs` and clippy. Expected: pass.
- [ ] **Step 5: Commit** `add job registry, consumers and bounded supervisor`.

### Task 10: Outbox dispatcher and Redis-loss reconcile

**Files:**
- Create: `crates/platform-jobs/src/dispatcher.rs`, `tests/dispatcher.rs`

**Interfaces:**
- Consumes: `outbox`, `Streams`, `Keys`, `Clock`, `RetryPolicy`.
- Produces: `Dispatcher::new(db, redis, keys, cfg, clock, jitter)`; `pub async fn run(self, shutdown: CancellationToken) -> Result<(), JobsError>`; `pub async fn tick(&self) -> Result<TickReport, JobsError>` with `TickReport { published: u32, failed: u32, held_back: u32 }`; `pub async fn reconcile_after_redis_loss(&self) -> Result<u64, JobsError>`.
- Behavior: `tick` claims a batch, holds back rows whose queue `depth >= backpressure_limit` (they stay pending), and for each other row publishes then `mark_published`; a publish error calls `mark_attempt_failed` with `retry_at = now + RetryPolicy delay`. A Redis outage never ends `run`: it logs once per outage and keeps polling every `outbox_poll_interval`. `reconcile_after_redis_loss` runs at startup: when `Keys::epoch()` is absent (then `SETNX` it, no TTL) it calls `reset_unfinished_published(since = now - job_retention)`; when present it does nothing.

- [ ] **Step 1: Write failing tests**: `tick_publishes_pending_rows_and_marks_them_published`, `publish_failure_keeps_row_pending_with_backoff` (point at a closed port), `redis_outage_does_not_stop_run_loop_and_rows_publish_after_recovery`, `crash_between_publish_and_mark_causes_duplicate_publish_not_loss` (publish manually, leave the row pending, run `tick`: two stream entries with the same `idempotency_key`), `backpressure_leaves_rows_pending_when_stream_is_deep`, `reconcile_republishes_published_rows_whose_job_never_succeeded_after_flush`, `reconcile_is_a_no_op_when_epoch_key_exists`, `reconcile_skips_rows_whose_job_already_succeeded`.
- [ ] **Step 2: Run** `cargo test -p platform-jobs --test dispatcher`. Expected: FAIL.
- [ ] **Step 3: Implement** `Dispatcher`.
- [ ] **Step 4: Run** tests and clippy. Expected: pass.
- [ ] **Step 5: Commit** `add outbox dispatcher with redis-loss reconcile`.

### Task 11: Scheduler

**Files:**
- Create: `crates/platform-jobs/src/scheduler.rs`, `tests/scheduler.rs`
- Modify: `docs/architecture/scheduling.md`

**Interfaces:**
- Consumes: `schedule`, `outbox`, `Clock`, `Jitter`, `Streams::depth`.
- Produces: `Scheduler::new(db, redis, keys, cfg, clock, jitter)`; `pub async fn tick(&self) -> Result<u32, JobsError>` (jobs created); `pub async fn run(self, shutdown)` ticking every `scheduler_interval`.
- Behavior of one `tick`: for due rows (limit 100) whose queue depth is below `backpressure_limit`, in **one SQLite transaction**: build the envelope with `idempotency_key = "{schedule_key}@{next_run_at}"` and a fresh correlation id, `outbox::enqueue(event_type = "ScheduledJobDue")`, then advance. Recurring rows advance to the first slot after `now` (never a burst of missed runs) plus up to 10% of the interval from `Jitter`; one-shot rows are removed. Rows whose queue is deep stay due.
- `docs/architecture/scheduling.md`: why due-times live in SQLite and flow through the outbox, restart recovery, backpressure, and a note that the polling-scales-with-unique-markets calculation is owned by Phase 4.

- [ ] **Step 1: Write failing tests** (`ManualClock`, `FixedJitter`): `due_schedule_creates_one_outbox_row_and_advances`, `not_yet_due_creates_nothing`, `recurring_schedule_after_long_downtime_emits_one_job_not_a_burst`, `one_shot_schedule_is_removed_after_firing`, `tick_is_atomic_when_enqueue_fails` (force a failure; `next_run_at` unchanged), `restart_resumes_from_sqlite_state` (a new `Scheduler` on the same database creates no duplicate for the same slot), `disabled_schedule_does_not_fire`, `backpressure_keeps_row_due_and_creates_nothing`, `same_slot_idempotency_key_is_stable`.
- [ ] **Step 2: Run** `cargo test -p platform-jobs --test scheduler`. Expected: FAIL.
- [ ] **Step 3: Implement** `Scheduler`.
- [ ] **Step 4: Run** tests, clippy and the docs check. Expected: pass.
- [ ] **Step 5: Commit** `add sqlite-backed scheduler`.

### Task 12: Composition root wiring and configuration

**Files:**
- Create: `apps/companion/src/runtime.rs`, `apps/companion/tests/runtime.rs`
- Modify: `apps/companion/Cargo.toml`, `apps/companion/src/{lib.rs,error.rs}`, `src/config/{workers.rs,mod.rs}`, `apps/companion/tests/config.rs`, `.env.example`, `docs/operations/configuration.md`, `docs/architecture/{overview,worker-architecture,dependency-graph}.md`

**Interfaces:**
- Consumes: all platform crates.
- Produces:
  - New config keys, each in `KNOWN_KEYS`, `.env.example` and `docs/operations/configuration.md`, all with defaults: `WORKERS__RETRY_BASE_SECS` (5), `WORKERS__RETRY_MAX_SECS` (600), `WORKERS__RECLAIM_IDLE_SECS` (120; must exceed `EXECUTION_TIMEOUT_SECS`, otherwise a config error naming the key), `WORKERS__OUTBOX_BATCH_SIZE` (100), `WORKERS__OUTBOX_POLL_INTERVAL_MS` (500), `WORKERS__BACKPRESSURE_LIMIT` (5000).
  - `pub fn jobs_config(&AppConfig) -> JobsConfig`, `pub fn storage_config(&AppConfig) -> StorageConfig`, `pub fn modules() -> Vec<Box<dyn kernel::Module>>` (empty in Phase 2; the single place a use case is added).
  - `runtime::start(config: &AppConfig, shutdown: CancellationToken) -> Result<Running, RunError>`: connect SQLite, `migrate`, connect Redis, `ensure_groups`, `reconcile_after_redis_loss`, collect job registrations from `modules()`, then spawn Supervisor, Dispatcher, Scheduler and the HTTP server sharing the token; `Running::wait(self) -> Result<(), RunError>`. `RunError` gains `Storage` and `Jobs` variants whose messages name the dependency and contain no URL or secret.
  - Shutdown order: cancel the token, stop HTTP, drain the Supervisor within `shutdown_timeout`, stop Dispatcher and Scheduler, close SQLite. `lib.rs::run` delegates to `runtime::start`.

- [ ] **Step 1: Write failing tests**: config `reclaim_idle_must_exceed_execution_timeout`, `new_worker_keys_have_documented_defaults`, and the existing "every known key is documented" test covering the new keys; runtime (`REDIS_URL`, temp DB) `start_runs_migrations_and_serves_healthz`, `start_fails_naming_redis_when_unreachable` (message has "redis", not the URL or password), `shutdown_cancels_all_services_and_returns`, `unwritable_database_path_fails_with_storage_error`.
- [ ] **Step 2: Run** `cargo test -p companion`. Expected: FAIL.
- [ ] **Step 3: Implement** `runtime.rs` and the config changes.
- [ ] **Step 4: Update docs**: overview (runtime shape, startup sequence with storage and Redis, shutdown order), worker-architecture (lifecycle per §4.3, limits, retry classification table, supervision, shutdown), dependency-graph (Mermaid of the new crates; `kernel` has no platform dependency). Run the CI commands and `bash scripts/check-docs.sh`. Expected: pass.
- [ ] **Step 5: Commit** `wire storage and job services into the companion app`.

### Task 13: Failure-injection acceptance tests, ADR 0017 and status

**Files:**
- Create: `crates/platform-jobs/tests/acceptance.rs`, `docs/adr/0017-scheduling-in-sqlite-and-shared-migrations.md`
- Modify: `docs/adr/0004-sqlite-source-of-truth.md`, `0005-…`, `0006-…`, `0007-…` (Status line), `docs/architecture/event-model.md`, `docs/development/testing.md`, `docs/project-status.md`, `.github/workflows/ci.yml` (comment on `REDIS_URL`), `docs/superpowers/plans/2026-12-14-phase-1-foundation.md` (roadmap row 2 marked done)

**Interfaces:**
- Consumes: Tasks 3 to 12 through public APIs only.

- [ ] **Step 1: Write failing end-to-end tests** with a test job `Counted` whose handler inserts a row keyed by `idempotency_key` into a test table (the business effect): `outbox_to_handler_end_to_end` (one tx writes result and outbox row; dispatcher and supervisor run; exactly one effect), `duplicate_outbox_publish_yields_one_business_effect` (Focus 2), `redis_flush_mid_flight_recovers_via_reconcile_and_schedule` (Focus 6: the schedule fires again, unfinished published rows rerun, no double effect), `redis_connections_killed_during_run_do_not_stop_services` (Focus 1: `CLIENT KILL TYPE normal` from a second connection; services recover and the pending outbox row publishes), `killed_worker_message_is_reclaimed_and_eventually_dead_lettered` (Focus 3), `poison_messages_are_dead_lettered_once` (Focus 5), `stale_lease_holder_cannot_clobber_new_owner` (Focus 4, through the supervisor), `workers_terminate_after_each_job` (in-flight gauge returns to 0; spawned task count equals jobs run).
- [ ] **Step 2: Run** `cargo test -p platform-jobs --test acceptance`. Expected: FAIL; fix any real defect in the owning crate with a regression test in that crate's test file before continuing.
- [ ] **Step 3: Write ADR 0017** (all required headings; Decision: schedule state in SQLite flowing through the outbox, Redis sorted set only for delayed retries, so the `market:schedule` key of §13 is not created; one shared `migrations/` directory and no migration hook on `Module` yet; Lua scripts for atomic promote and lease operations; unix-millisecond integer timestamps; Alternatives: Redis ZSET as the primary schedule, per-module migration directories). Set ADRs 0004 to 0007 to `Accepted, implemented in Phase 2`. Update `event-model.md`: outbox rows hold the target queue and envelope, and the producer decides the event-to-job mapping at write time.
- [ ] **Step 4: Update `docs/development/testing.md`** (Redis requirement, podman command, `REDIS_URL`, namespacing) and `docs/project-status.md` (Phase 2 state; real test counts from the run; **Not verified**: CI not yet run for these jobs on GitHub, performance not measured, `testcontainers` still untried, AOF untested until Phase 7).
- [ ] **Step 5: Run the full gate with Redis up**: `cargo fmt --all -- --check`; `cargo clippy --workspace --all-targets --all-features -- -D warnings`; `cargo test --workspace --all-features`; `cargo build --workspace --release --locked`; `bash scripts/check-docs.sh`; `cargo tree -d --workspace` (record any new duplicate TLS or HTTP stack in `docs/research/rust-dependencies.md`). Expected: all pass; paste real counts in `project-status.md`.
- [ ] **Step 6: Commit** `add phase 2 acceptance tests, ADR 0017 and status`.

---

## Self-review notes
- Spec coverage (§28 Phase 2): migrations (T3), repositories (T4, T5), Redis configuration (T6, T12), typed jobs (T2), Streams consumers (T6, T9), scheduler (T11), retries (T7, T9), leases (T8, T9), outbox (T4, T10), supervision (T9, T12). §30 Worker and Persistence bullets map to T9, T10, T13. "Backups documented and tested" is Phase 7; Phase 2 documents WAL backup (T3) and proves restart durability for the schedule (T11).
- Deliberate deviation, recorded in ADR 0017: no Redis `market:schedule` sorted set; SQLite plus outbox replaces it (§12 allows an equivalent justified mechanism).
- Deferred: `Isk` and market ids beyond the id newtypes (Phase 4), `NotificationSink` (Phase 6), Prometheus export and `/readyz` (Phase 7), module command and migration hooks (Phase 3).
