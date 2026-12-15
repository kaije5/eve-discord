# EVE Companion Phase 4 (Market Intelligence) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Shared, demand-driven market data: an SDE-backed catalog with autocomplete, an ESI client that respects limits, complete-or-discard order snapshots, daily history with volume-weighted baselines, exact `Isk` money, and per-`region_id + type_id` subscriptions that drive scheduling. No alert logic yet (Phase 5 consumes this).

**Architecture:** `platform-eve` gains the ESI client and the SDE reader (it already owns the SSO HTTP stack). `kernel` gains `Isk`. A new reusable module `modules/market-data` (owner decision: separate from alerts so other modules can reuse it) holds catalog, subscriptions, snapshots, history and workers with pure domain code (price rules, baseline) separated from the SQLite adapter and the job handlers. Collection is keyed by subscription; scope filtering happens locally on a compact per-location aggregate stored per snapshot, so one fetch serves every scope (ADR 0008). Other modules (Phase 5 alerts) reach it only through `kernel` ports (Task 1). Subscriptions create rows in the existing `scheduled_jobs` table (ADR 0017), so Redis loss changes nothing.

**Tech Stack:** `rust_decimal` 1.43.0 (new, money only), reqwest `gzip` feature (SDE files are served `content-encoding: gzip`; no `flate2` needed), existing reqwest, sqlx, wiremock, proptest. Versions and MSRV checks: `docs/research/rust-dependencies.md`.

**Spec:** `docs/superpowers/specs/2026-12-14-eve-companion-mvp-design.md` §3, §5.2 steps 1-3, §6 (Market scope selector, Prices, Historical average, Money). Source: `docs/product/master-prompt.md` §4.5, §8.8 (autocomplete), §9, §11.1, §11.2, §11.5, §28 Phase 4. Research: `docs/research/eve-esi.md`. ADRs 0008, 0009, 0017.

## Global Constraints
- Phase 1-3 constraints still hold (stable `1.99.1`, `--locked`, no `unwrap`/`expect` in production paths, injected `Clock`, no `sleep` in tests, docs updated in the task that changes behavior, `bash scripts/check-docs.sh` green, modules never depend on each other).
- Boundary: `reqwest` only in `platform-eve`; `sqlx` only in `platform-storage` and the module's `sqlite` folder; module domain code imports neither. `rust_decimal` only in `kernel` (`Isk`) and market-data domain code that needs `Decimal` for ratios.
- Money: `Isk` wraps integer hundredths (`i64`), checked arithmetic, no `f64` anywhere in a price decision. ESI prices parse from the JSON number text with at most 2 decimals; more precision or a negative or non-finite value rejects the order.
- ESI: every request sends `User-Agent` (from config) and `X-Compatibility-Date` (from config); orders always carry `type_id`; never fetch a whole region. Token costs: 2XX=2, 3XX=1, 4XX=5, 5XX=0; `market-order` group 12,000 per 15 min; history 100 requests per minute per IP. Stop using a bucket when `X-Ratelimit-Remaining` falls to the reserve; honor `Retry-After` on 429 and `X-ESI-Error-Limit-Remain`.
- A snapshot is written only when **every** page was fetched and `Last-Modified` was identical across pages; otherwise the fetch is discarded and the previous snapshot stays. Missing orders mean `unavailable`, never zero.
- Historical baseline: `sum(average x volume) / sum(volume)` over complete UTC days in the window (today excluded), exact decimals, zero volume or no rows gives no baseline.
- Observations carry `observed_at` (ESI `Last-Modified`) and `fetched_at`; an older `observed_at` never replaces a newer one. Freshness limit comes from `MarketSection::freshness_limit`.
- Autocomplete reads only SQLite; it never calls ESI. Item results contain only marketable, published types.
- Config additions (fail fast, no insecure defaults for the contact): `EVE__ESI_COMPATIBILITY_DATE` (`YYYY-MM-DD`, required), `EVE__ESI_CONTACT` (required, goes into the `User-Agent`, never logged at info), `MARKET__ORDERS_REFRESH_SECS` (default 300, minimum 300), `MARKET__TOKEN_RESERVE` (default 600), `MARKET__SDE_SYNC_INTERVAL_SECS` (default 86400). Check `apps/companion/src/config/eve.rs` first; add only what is missing.

## Review Focus
1. Page 2 of 3 returns 5xx, times out, or `X-Pages` changes mid-fetch: nothing is stored, old snapshot survives, error is transient with retry (Tasks 7, 10).
2. `Last-Modified` differs between pages: discard, refetch later (Task 7).
3. Orders contain 0 matching orders, only buy orders, `price` with 3 decimals, negative, `volume_remain` 0, or `min_volume` above 1: no zero price, offending orders skipped or rejected as specified (Tasks 7, 8, 10).
4. History has gaps, a single zero-volume day, only today's row, 13 months of rows, or a day with `average` 0: baseline skips gaps, never divides by zero, rejects invalid rows (Tasks 8, 11).
5. SDE download truncated, wrong gzip, schema drift, or the same `version` as stored: transaction rolls back, old catalog intact, unchanged version is a no-op (Tasks 3, 4).
6. 1,000 users acquire the same market, then all release it: one subscription, one schedule pair, schedule removed at zero, no schedule for released markets after restart (Task 9).
7. Autocomplete with `%`, `_`, quotes, empty string, 10 kB input, unicode: no SQL error, bounded results (Task 5).
8. Rate budget exhausted or 429 in flight: jobs defer with `retry_after`, no request is sent while the bucket is below reserve (Tasks 6, 10).

---

### Task 1: `Isk` money type and market ports in kernel

**Files:**
- Create: `crates/kernel/src/money.rs`
- Modify: `crates/kernel/src/lib.rs`, `crates/kernel/Cargo.toml`, root `Cargo.toml` (`rust_decimal = "1.43.0"` in `[workspace.dependencies]`), `docs/research/rust-dependencies.md`

**Interfaces:**
- Produces: `pub struct Isk(i64)` (hundredths, `Copy, Ord, Hash, Serialize, Deserialize` as the integer). `Isk::from_hundredths(i64) -> Isk`, `Isk::hundredths(self) -> i64`, `Isk::parse(&str) -> Result<Isk, MoneyError>` (accepts `"180000"`, `"180000.5"`, `"180000.50"`; rejects negatives, more than 2 decimals, exponent, empty, overflow), `Isk::checked_add(self, Isk) -> Option<Isk>`, `Isk::to_decimal(self) -> Decimal`, `Display` as `"1234567.89"` (always 2 decimals). `pub enum MoneyError { Empty, Negative, TooPrecise, Overflow, Invalid }` (`thiserror`).
- Produces in `crates/kernel/src/market.rs` (ports Phase 5 uses; implemented by `modules/market-data`, futures are `BoxFuture`): `pub struct MarketId { region: RegionId, type_id: TypeId }`; `pub enum Scope { Region, NpcStations, Location(u64) }`; `pub enum PriceSide { Sell, Buy }`; `pub enum Freshness { Fresh, Stale { age: Duration }, Unavailable }`; `pub struct PriceObservation { price: Option<Isk>, observed_at: Option<UnixMillis>, freshness: Freshness }`; `pub struct BaselineView { average: Isk, days_used: u32, total_volume: u64, window_days: u32 }`; `pub trait MarketDemand { fn acquire(&self, MarketId) -> BoxFuture<'_, Result<(), PortError>>; fn release(&self, MarketId) -> ...; }` (acquire and release are paired per caller; the module counts demand); `pub trait MarketView { fn price(&self, MarketId, Scope, PriceSide) -> BoxFuture<'_, Result<PriceObservation, PortError>>; fn baseline(&self, MarketId, window_days: u32) -> ...Option<BaselineView>; }`; `pub trait CatalogLookup { fn items(&self, prefix: &str, limit: u8) -> ...Vec<ItemHit>; fn regions(..); fn stations(..); fn item_name(&self, TypeId) -> ...Option<String>; }` with `ItemHit`, `RegionHit`, `StationHit` DTOs. The module's own `SubscriptionService`, `MarketReader` and `CatalogSearch` (Tasks 5, 8, 9) are the implementations behind these ports; `Scope`, `PriceSide`, `Freshness` are defined once in kernel and reused by Task 8.

- [ ] **Step 1: Write failing tests** in `money.rs` (plus `market.rs` compile-level test that a fake implements each port): `parses_exact_values` (`"0.1"` gives 10, `"180000"` gives 18_000_000, `"0.10"` equals `"0.1"`), `rejects_bad_input` (`"-1"`, `"1.001"`, `"1e3"`, `""`, `" 5"`, `"9223372036854775807"` overflow), `display_round_trips` (proptest over `0..=i64::MAX`), `checked_add_detects_overflow`.
- [ ] **Step 2: Run** `cargo test -p kernel money`. Expected: FAIL (module missing).
- [ ] **Step 3: Implement** `Isk` and `MoneyError`; parse by hand on the text (split at `.`), not through `f64`.
- [ ] **Step 4: Run** `cargo test -p kernel`, `cargo clippy -p kernel --all-targets -- -D warnings`. Expected: pass.
- [ ] **Step 5: Commit** `add Isk money type`.

### Task 2: Live ESI and SDE spike, price rules, ADR 0020

Resolves the open items in `docs/research/eve-esi.md` (304 behavior, `range` and `min_volume`, SDE files and license) before code depends on them. Public requests only; no credentials.

**Files:**
- Create: `crates/platform-eve/tests/live_esi.rs` (`#[ignore]`, runs with `LIVE_ESI=1`), `crates/platform-eve/tests/fixtures/esi/` (small trimmed samples: orders page, history, headers), `crates/platform-eve/tests/fixtures/sde/` (first 5 lines each of `types`, `marketGroups`, `mapRegions`, `npcStations`, plus the schemas), `docs/adr/0020-market-data-module-and-price-rules.md`
- Modify: `docs/architecture/market-data.md` (full content), `docs/research/eve-esi.md`, `docs/architecture/scheduling.md` (Polling scale), `docs/project-status.md`

**Interfaces:** none (documents and fixtures that Tasks 3, 6, 7, 8 read).

- [ ] **Step 1: Write the live tests** (ignored): `etag_returns_304_and_cost` (request orders for `type_id=34`, repeat with `If-None-Match`, record status and `x-ratelimit-used`), `min_volume_and_range_values` (log distinct `range` and `min_volume` values seen in 3 items), `sde_tables_exist` (fetch `types.jsonl.gz` head, assert fields used in Task 3 exist, record `published` and marketGroup fields), `bucket_shared_per_ip` (read `x-ratelimit-remaining` twice, note shared use).
- [ ] **Step 2: Run** `LIVE_ESI=1 cargo test -p platform-eve --test live_esi -- --ignored --nocapture`. Record results in `docs/research/eve-esi.md` with date; anything unobtainable stays listed as not verified.
- [ ] **Step 3: Write `market-data.md`** with these rules (adjust only if Step 2 contradicts them, and say so):
  - Identity `region_id + type_id`; scope `region`, `npc-stations` (`location_id` below 1e12), `location`.
  - Sell price = lowest price among sell orders in scope with `volume_remain > 0`. Buy price = highest price among buy orders in scope with `volume_remain > 0` and `min_volume <= 1` (a one-unit seller must be able to fill it).
  - `range` is ignored for `region` and `npc-stations` scope (best price in the market). For `location` scope only orders at that `location_id` count; buy orders elsewhere whose `range` reaches it are not counted (jump distances are not in the catalog) and the message discloses this.
  - Freshness, unavailable and stale definitions, historical window (complete UTC days, today excluded, up to the period length), regional baseline disclosure, never CCP averages.
  - Polling cost table: markets x pages x 2 tokens per refresh vs 12,000 per 15 min; reserve; how the scheduler widens the interval when `used` passes 80%.
- [ ] **Step 4: Write ADR 0020**: market data is its own module `modules/market-data`, reused through `kernel` ports (owner decision 2026-12-15, amending design §5 which listed one market module; alternative: put it inside the alerts module, rejected because other use cases would need alerts to read prices; cost: DTOs and ports in `kernel`); compact per-location aggregate instead of storing raw orders (alternative: raw orders, rejected for size and retention); only the latest snapshot per subscription is kept, history belongs to ESI daily rows; price rules above.
- [ ] **Step 5: Run** `bash scripts/check-docs.sh`. Expected: pass.
- [ ] **Step 6: Commit** `add market data rules, live ESI spike and ADR 0020`.

### Task 3: SDE reader in `platform-eve`

**Files:**
- Create: `crates/platform-eve/src/sde.rs`
- Modify: `crates/platform-eve/src/lib.rs`, `crates/platform-eve/Cargo.toml`, root `Cargo.toml` (reqwest `gzip` feature), `docs/research/rust-dependencies.md`

**Interfaces:**
- Produces: `pub struct SdeClient` (`SdeClient::new(SdeConfig) -> Result<_, SdeError>`; `SdeConfig { base_url: Url, timeout: Duration, max_bytes: u64, user_agent: String }`).
  - `pub async fn release(&self) -> Result<SdeRelease, SdeError>` (`SdeRelease { id: String, table_versions: BTreeMap<String, String> }`: `latest/` redirects to `/tranquility/<release>/`, whose JSON index lists `tables.<name>.version` and `tables.<name>.jsonl.url`).
  - `pub async fn fetch_catalog(&self) -> Result<SdeCatalog, SdeError>` where `SdeCatalog { release: SdeRelease, types: Vec<SdeType>, regions: Vec<SdeRegion>, stations: Vec<SdeStation> }`; `SdeType { type_id: TypeId, name: String, market_group_id: Option<u32>, published: bool }` (fields trimmed to what the fixtures show); `SdeRegion { region_id: RegionId, name: String }`; `SdeStation { station_id: u64, name: String, region_id: RegionId, system_id: u32 }`. Station `name` is built as `<system> - <corporation> <operation>` (operation omitted when `useOperationName` is false) from `mapSolarSystems`, `npcCorporations` and `stationOperations`; `region_id` comes from the system. Tables read: `types`, `mapRegions`, `mapSolarSystems`, `npcStations`, `npcCorporations`, `stationOperations`. A type is `marketable` when `published` and `marketGroupID` is present.
  - `pub enum SdeError { Http(String), Status(u16), TooLarge, Gzip, Parse { table: String, line: usize }, Missing(String) }`.
- Names are English (`en`); a type without an English name is skipped and counted.

- [ ] **Step 1: Write failing tests** against the Task 2 fixtures served by wiremock: `parses_types_regions_stations`, `skips_types_without_english_name`, `rejects_truncated_gzip_body`, `rejects_body_over_max_bytes` (streamed, no full buffer past the limit), `reports_parse_error_with_line_number`, `release_reads_redirect_target`.
- [ ] **Step 2: Run** `cargo test -p platform-eve sde`. Expected: FAIL.
- [ ] **Step 3: Implement** streaming gunzip line-by-line into typed rows; limit enforced on compressed and decompressed size.
- [ ] **Step 4: Run** `cargo test -p platform-eve`. Expected: pass.
- [ ] **Step 5: Commit** `add SDE reader`.

### Task 4: `modules/market-data` scaffold, catalog schema and SDE import job

**Files:**
- Create: `modules/market-data/Cargo.toml`, `src/lib.rs`, `src/error.rs`, `src/catalog/mod.rs` (import service), `src/sqlite/mod.rs`, `src/sqlite/catalog.rs`, `src/jobs.rs`, `migrations/0004_market_data_catalog.sql`
- Modify: root `Cargo.toml` (member), `docs/architecture/database.md`, `docs/architecture/dependency-graph.md`, `docs/architecture/worker-architecture.md` (job list)

**Interfaces:**
- Produces tables: `market_data_sde_release(id, release_id, table_versions, imported_at)` (single row), `market_data_types(type_id PK, name, name_lower, market_group_id, marketable)`, `market_data_regions(region_id PK, name, name_lower)`, `market_data_stations(station_id PK, name, name_lower, region_id)`. Indexes on `name_lower`.
- Produces job `SyncStaticData { }` (`JOB_TYPE "SyncStaticData"`, `QUEUE Queue::StaticData`, schema 1; idempotency key `sde@<release_id>`).
- Produces `pub trait CatalogSource: Send + Sync { fn fetch(&self) -> BoxFuture<'_, Result<SdeCatalog, PortError>>; }` (adapter over `SdeClient`, fake in tests) and `pub struct CatalogImporter { fn import(&self) -> Result<ImportOutcome, MarketError> }`, `ImportOutcome::{Unchanged, Imported { types: usize, regions: usize, stations: usize }}`.
- Produces `MarketDataModule` implementing `kernel::Module` (`name() == "market-data"`) and `MarketDataPorts { demand: Arc<dyn MarketDemand>, view: Arc<dyn MarketView>, catalog: Arc<dyn CatalogLookup> }` that `apps/companion` hands to later modules (Task 12 wires them; until Phase 5 nothing consumes them).

- [ ] **Step 1: Write failing tests** (tempfile SQLite, `CatalogSource` fake): `imports_catalog_and_marks_marketable` (type with `market_group_id` and `published` is marketable, others are not), `same_release_is_noop`, `failed_import_rolls_back_and_keeps_old_catalog` (source returns a catalog whose second batch violates a constraint), `reimport_replaces_rows_in_one_transaction` (readers on another connection never see a mixed state), `sync_job_is_registered_with_static_data_queue`.
- [ ] **Step 2: Run** `cargo test -p market-data`. Expected: FAIL.
- [ ] **Step 3: Implement** the migration, the importer (one transaction: delete and insert in batches of 500, then update release row), the job handler (transient errors retry, parse errors permanent), and `Module::register_jobs`.
- [ ] **Step 4: Run** the four CI commands. Expected: pass.
- [ ] **Step 5: Commit** `add market-data module with catalog import`.

### Task 5: Autocomplete queries

**Files:**
- Create: `modules/market-data/src/catalog/search.rs`, `modules/market-data/src/sqlite/search.rs`
- Modify: `modules/market-data/src/catalog/mod.rs`

**Interfaces:**
- Produces: `pub trait CatalogSearch: Send + Sync { fn items(&self, prefix: &str, limit: u8) -> BoxFuture<'_, Result<Vec<ItemHit>, MarketError>>; fn regions(&self, prefix: &str, limit: u8) -> ...; fn stations(&self, prefix: &str, region: Option<RegionId>, limit: u8) -> ...; fn item_by_id(&self, TypeId) -> ...; }`. `ItemHit { type_id: TypeId, name: String }`, similar `RegionHit`, `StationHit { station_id, name, region_id }`. `limit` is clamped to `1..=25`; input is truncated to 64 chars. Matching: lowercase, prefix first then substring, marketable items only, ordered by prefix-match then name.

- [ ] **Step 1: Write failing tests**: `prefix_matches_come_first`, `non_marketable_types_are_hidden`, `like_wildcards_are_literal` (`"%"`, `"_"`, `"\\"` return nothing, no error), `input_is_bounded` (10 kB string returns quickly with empty result), `unicode_and_empty_input`, `limit_is_clamped_to_25`, `station_filter_by_region`.
- [ ] **Step 2: Run** `cargo test -p market-data search`. Expected: FAIL.
- [ ] **Step 3: Implement** with parameterized queries and an `ESCAPE '\'` clause on `name_lower`.
- [ ] **Step 4: Run** `cargo test -p market-data`. Expected: pass.
- [ ] **Step 5: Commit** `add catalog autocomplete queries`.

### Task 6: ESI client core and rate budget

**Files:**
- Create: `crates/platform-eve/src/esi/mod.rs`, `esi/budget.rs`, `esi/error.rs`
- Modify: `crates/platform-eve/src/lib.rs`

**Interfaces:**
- Produces: `pub struct EsiConfig { base_url: Url, user_agent: String, compatibility_date: String, timeout: Duration, token_reserve: u32, max_body_bytes: u64 }`; `pub struct EsiClient` with `EsiClient::new(EsiConfig, Arc<dyn Clock>) -> Result<_, EsiError>`.
  - `pub struct RateBudget` (shared, interior-mutable): `fn record(&self, group: &str, remaining: u32, limit: u32)`, `fn block_until(&self, group: &str, until: UnixMillis)`, `fn permit(&self, group: &str) -> Permit` where `Permit::{Go, WaitUntil(UnixMillis)}`; permits `Go` only when remaining is above `token_reserve`, no 429 block is active and the error-limit remain is above 10.
  - `pub struct EsiResponse { status: u16, body: Vec<u8>, etag: Option<String>, last_modified: Option<String>, expires: Option<UnixMillis>, pages: Option<u32> }`; `EsiClient::get(&self, path_and_query: &str, group: &str, if_none_match: Option<&str>) -> Result<EsiResponse, EsiError>`.
  - `pub enum EsiError { RateLimited { retry_after: Option<Duration> }, Throttled { until: UnixMillis }, Server(u16), Client(u16), Timeout, Transport, TooLarge, Protocol(String) }` with `fn retry_class(&self) -> RetryClass`.

- [ ] **Step 1: Write failing tests** (wiremock + `ManualClock`): `sends_user_agent_and_compat_date`, `parses_cache_and_page_headers`, `304_is_returned_not_an_error`, `429_blocks_group_until_retry_after`, `budget_below_reserve_returns_wait_without_request` (mock expects zero calls), `error_limit_remain_low_blocks_all_groups`, `5xx_is_transient_4xx_is_permanent`, `oversized_body_rejected`, `path_must_be_relative` (absolute URL or `..` rejected so the client cannot be pointed elsewhere).
- [ ] **Step 2: Run** `cargo test -p platform-eve esi`. Expected: FAIL.
- [ ] **Step 3: Implement** `EsiClient::get` and `RateBudget`. The `If-None-Match` header is sent only when given.
- [ ] **Step 4: Run** `cargo test -p platform-eve`. Expected: pass.
- [ ] **Step 5: Commit** `add ESI client with rate budget`.

### Task 7: Typed market endpoints with complete-or-discard pagination

**Files:**
- Create: `crates/platform-eve/src/esi/market.rs`
- Modify: `crates/platform-eve/src/esi/mod.rs`

**Interfaces:**
- Consumes: `EsiClient::get` (Task 6), `Isk` (Task 1).
- Produces: `pub struct EsiOrder { order_id: u64, location_id: u64, is_buy_order: bool, price: Isk, volume_remain: u32, min_volume: u32, range: OrderRange }`, `pub enum OrderRange { Station, SolarSystem, Region, Jumps(u8) }`.
  - `pub struct OrdersFetch { orders: Vec<EsiOrder>, last_modified: String, etag: Option<String>, expires: Option<UnixMillis>, skipped_invalid: u32 }`.
  - `pub enum OrdersResult { Complete(OrdersFetch), NotModified { expires: Option<UnixMillis> } }`.
  - `EsiClient::market_orders(&self, region: RegionId, type_id: TypeId, if_none_match: Option<&str>) -> Result<OrdersResult, EsiError>` (page 1, then pages `2..=X-Pages` sequentially; `Err(EsiError::Protocol)` if `Last-Modified` differs between pages or `X-Pages` changes; invalid orders per the Isk rules are counted in `skipped_invalid` and dropped).
  - `pub struct HistoryDay { date: String /* YYYY-MM-DD, validated */, average: Isk, volume: u64, order_count: u32 }`, `EsiClient::market_history(region, type_id, if_none_match) -> Result<HistoryResult, EsiError>` with `HistoryResult::{Fresh { days: Vec<HistoryDay>, etag, expires }, NotModified { expires }}`.

- [ ] **Step 1: Write failing tests** with fixtures: `fetches_all_pages_in_order`, `discards_when_a_page_fails`, `discards_when_last_modified_differs_between_pages`, `discards_when_x_pages_changes`, `drops_orders_with_three_decimal_or_negative_price` (counted in `skipped_invalid`), `maps_range_values` (`station`, `solarsystem`, `region`, `5`, `40`), `empty_result_is_complete_with_no_orders`, `304_maps_to_not_modified`, `history_parses_rows_and_rejects_bad_dates`. `type_id` is a required typed parameter, so a whole-region request is unrepresentable.
- [ ] **Step 2: Run** `cargo test -p platform-eve esi::market`. Expected: FAIL.
- [ ] **Step 3: Implement** parsing prices from the raw JSON number text so `f64` never touches a price.
- [ ] **Step 4: Run** `cargo test -p platform-eve`. Expected: pass.
- [ ] **Step 5: Commit** `add ESI market orders and history endpoints`.

### Task 8: Domain rules: location aggregate, observation, baseline

**Files:**
- Create: `modules/market-data/src/domain/mod.rs`, `domain/aggregate.rs`, `domain/observation.rs`, `domain/baseline.rs`

**Interfaces:**
- Consumes: `Isk`; plain domain structs (domain code imports no `platform-eve` types: the job layer maps `EsiOrder` to `OrderInput { location_id: u64, is_buy: bool, price: Isk, volume_remain: u32, min_volume: u32 }`).
- Produces:
  - `pub struct LocationBest { location_id: u64, best_sell: Option<Isk>, sell_volume: u64, best_buy: Option<Isk>, buy_volume: u64 }`; `pub fn aggregate(orders: &[OrderInput]) -> Vec<LocationBest>` (applies `volume_remain > 0` and, for buys, `min_volume <= 1`; sorted by `location_id`).
  - (`Scope`, `PriceSide`, `Freshness` come from `kernel`, Task 1) `pub enum Price { Available(Isk), Unavailable }`, `pub fn price_in_scope(rows: &[LocationBest], scope: Scope, side: PriceSide) -> Price` (NPC stations are `location_id < 1_000_000_000_000`).
  - `pub fn freshness(observed_at: Option<UnixMillis>, now: UnixMillis, limit: Duration) -> Freshness`.
  - `pub struct Baseline { average: Isk, days_used: u32, total_volume: u64, window_days: u32 }`, `pub fn baseline(days: &[HistoryDayInput], today: UnixDay, window_days: u32) -> Option<Baseline>` (`HistoryDayInput { day: UnixDay, average: Isk, volume: u64 }`, `UnixDay(i32)` days since epoch). Rounds half away from zero to hundredths. `None` for zero total volume or no days in the window; a day with `average <= 0` is dropped.
  - `pub fn deviation_percent(current: Isk, average: Isk) -> Option<Decimal>` (`None` when `average` is zero).

- [ ] **Step 1: Write failing tests**: `sell_is_lowest_buy_is_highest_in_region`, `empty_scope_is_unavailable_not_zero`, `buy_with_min_volume_above_one_is_ignored`, `zero_volume_remain_is_ignored`, `npc_scope_excludes_structures`, `location_scope_uses_only_that_location`, `baseline_is_volume_weighted` (days (100, vol 1), (200, vol 3) give 175.00), `baseline_skips_gaps_and_today`, `baseline_none_for_zero_volume`, `baseline_ignores_zero_average_day`, proptest `baseline_between_min_and_max_daily_average`, proptest `aggregate_is_order_independent`, `deviation_percent_example` (150,000 to 180,000 gives 20), `deviation_none_for_zero_average`, `freshness_boundaries` (age equal to limit is fresh, one ms over is stale).
- [ ] **Step 2: Run** `cargo test -p market-data domain`. Expected: FAIL.
- [ ] **Step 3: Implement** with `i128` for weighted sums to avoid overflow, then `Decimal` for the division.
- [ ] **Step 4: Run** `cargo test -p market-data`. Expected: pass.
- [ ] **Step 5: Commit** `add market domain rules`.

### Task 9: Subscriptions, snapshot and history storage, demand-driven schedules

**Files:**
- Create: `migrations/0005_market_data_market.sql`, `modules/market-data/src/subscriptions.rs`, `modules/market-data/src/sqlite/market.rs`
- Modify: `modules/market-data/src/lib.rs`, `docs/architecture/database.md`, `docs/architecture/scheduling.md`

**Interfaces:**
- Tables: `market_data_subscriptions(id PK, region_id, type_id, demand INTEGER, created_at, UNIQUE(region_id, type_id))`; `market_data_snapshots(subscription_id PK→subscriptions, observed_at, fetched_at, etag, expires_at, order_count)`; `market_data_snapshot_locations(subscription_id, location_id, best_sell, sell_volume, best_buy, buy_volume, PK(subscription_id, location_id))`; `market_data_history(subscription_id, day, average, volume, order_count, PK(subscription_id, day))`; `market_data_baselines(subscription_id, window_days, average, days_used, total_volume, computed_at, PK(subscription_id, window_days))`. Money columns are integer hundredths.
- Produces: `pub struct SubscriptionService` (constructed with `Database`, `Arc<dyn Clock>`, `MarketSettings { orders_interval: Duration, history_interval: Duration }`):
  - `acquire(&self, region: RegionId, type_id: TypeId) -> Result<SubscriptionId, MarketError>` (creates the row if absent, `demand += 1`, upserts schedules `market-orders:{region}:{type}` (interval 5 min) and `market-history:{region}:{type}` (interval 1 day, first run now) in the same transaction; rejects a type that is not marketable or a region not in the catalog with `MarketError::Validation`).
  - `release(&self, id: SubscriptionId) -> Result<(), MarketError>` (`demand` never below 0; at 0 removes both schedules and keeps snapshot rows until retention).
  - `reconcile(&self) -> Result<ReconcileReport, MarketError>` (recreates missing schedules for `demand > 0`, removes schedules for `demand == 0`; runs at startup).
  - `pub struct MarketReader` with `latest_observation(SubscriptionId) -> Result<Option<StoredSnapshot>>` (`StoredSnapshot { observed_at, fetched_at, locations: Vec<LocationBest> }`) and `baseline(SubscriptionId, window_days) -> Result<Option<Baseline>>`.
- Job payloads in `jobs.rs`: `FetchMarketOrders { subscription_id: i64, region_id: u32, type_id: u32 }` (`Queue::MarketOrders`), `FetchMarketHistory { same fields }` (`Queue::MarketHistory`).

- [ ] **Step 1: Write failing tests**: `acquire_twice_keeps_one_subscription_and_one_schedule_pair`, `thousand_acquires_then_releases_remove_schedules_only_at_zero`, `release_below_zero_is_clamped`, `acquire_unknown_type_or_region_is_validation_error`, `non_marketable_type_is_rejected`, `reconcile_recreates_schedules_after_deleting_scheduled_jobs_rows`, `reconcile_removes_schedules_for_zero_demand`, `acquire_is_atomic` (schedule insert failure rolls back the demand increment).
- [ ] **Step 2: Run** `cargo test -p market-data subscriptions`. Expected: FAIL.
- [ ] **Step 3: Implement** using `platform_storage::schedule::upsert` and `remove_in_tx` inside the module's transaction, as the accounts store does.
- [ ] **Step 4: Run** `cargo test -p market-data`. Expected: pass.
- [ ] **Step 5: Commit** `add market subscriptions and demand-driven schedules`.

### Task 10: `FetchMarketOrders` handler

**Files:**
- Create: `modules/market-data/src/orders.rs`
- Modify: `modules/market-data/src/jobs.rs`, `src/sqlite/market.rs`, `src/lib.rs`

**Interfaces:**
- Consumes: `EsiClient::market_orders` (Task 7), `aggregate` (Task 8), `RateBudget` (Task 6), tables (Task 9).
- Produces: `pub trait OrdersSource: Send + Sync { fn orders(&self, region: RegionId, type_id: TypeId, if_none_match: Option<&str>) -> BoxFuture<'_, Result<OrdersOutcome, EsiError>>; }` (adapter over `EsiClient` in `lib.rs`; fake in tests), `OrdersOutcome` mirroring `OrdersResult`.
- Behavior: skip (success, no request) when demand is 0 or the subscription is gone; skip when `now < expires_at` of the stored snapshot (schedule fired early); `Throttled` or `RateLimited` becomes `JobError` with `retry_after`; `NotModified` updates `fetched_at` and `expires_at` only; `Complete` writes in **one transaction**: replace `snapshot_locations`, upsert `snapshots` only if `observed_at >= stored observed_at`, and enqueue the outbox event `MarketSnapshotUpdated` (`Queue::AlertsEvaluate`, payload `{subscription_id, observed_at}`, idempotency key `snapshot:{subscription_id}:{observed_at}`). A complete fetch with zero orders stores an empty location set (observation unavailable, not an error).

- [ ] **Step 1: Write failing tests** (fake source, `ManualClock`, tempfile DB): `stores_snapshot_and_outbox_event_atomically`, `older_observation_never_replaces_newer`, `partial_fetch_error_keeps_old_snapshot_and_is_transient`, `not_modified_only_touches_timestamps_and_emits_no_event`, `released_subscription_is_skipped_without_request`, `early_fire_before_expires_is_skipped`, `empty_market_stores_unavailable_observation`, `rate_limited_returns_retry_after`, `duplicate_delivery_same_idempotency_key_emits_one_outbox_row`, `outbox_failure_rolls_back_snapshot`.
- [ ] **Step 2: Run** `cargo test -p market-data orders`. Expected: FAIL.
- [ ] **Step 3: Implement** the handler, registered with `WorkerOptions { concurrency: 4, .. }` in `MarketDataModule::register_jobs` (the shared `RateBudget` still bounds total ESI use).
- [ ] **Step 4: Run** `cargo test -p market-data`. Expected: pass.
- [ ] **Step 5: Commit** `add market orders collection job`.

### Task 11: `FetchMarketHistory` handler and baselines

**Files:**
- Create: `modules/market-data/src/history.rs`
- Modify: `modules/market-data/src/jobs.rs`, `src/sqlite/market.rs`

**Interfaces:**
- Consumes: `EsiClient::market_history`, `baseline` (Task 8).
- Produces: `HistorySource` trait mirroring `OrdersSource`. The handler upserts every returned day (idempotent), recomputes a `Baseline` for each of `MarketSection::supported_periods_days` with `today` from the clock, replaces `market_data_baselines`, and enqueues outbox `BaselineUpdated` (`Queue::AlertsEvaluate`, key `baseline:{subscription_id}:{utc_day}`). The next fetch follows `Expires` (about 11:05 UTC) by updating the stored schedule's `next_run_at` through `platform_storage::schedule::upsert`; an early fire is skipped like Task 10.

- [ ] **Step 1: Write failing tests**: `upserts_days_and_computes_baseline_per_period`, `refetch_is_idempotent`, `gap_days_are_skipped`, `no_history_deletes_stale_baseline`, `not_modified_emits_nothing`, `baseline_uses_complete_days_only` (today's row excluded), `failed_fetch_keeps_old_baseline`, `emits_one_event_per_utc_day`.
- [ ] **Step 2: Run** `cargo test -p market-data history`. Expected: FAIL.
- [ ] **Step 3: Implement** the handler.
- [ ] **Step 4: Run** `cargo test -p market-data`. Expected: pass.
- [ ] **Step 5: Commit** `add market history collection job`.

### Task 12: Config, composition root and acceptance

**Files:**
- Modify: `apps/companion/src/config/eve.rs`, `config/market.rs`, `apps/companion/src/wiring.rs`, `runtime.rs`, `apps/companion/Cargo.toml`, `.env.example`, the configuration reference under `docs/operations/`, `docs/product/acceptance-criteria.md`, `docs/architecture/market-data.md`, `docs/project-status.md`
- Create: `modules/market-data/tests/market_e2e.rs`

**Interfaces:**
- Produces: config fields from Global Constraints. Wiring builds `EsiClient`, `SdeClient`, `RateBudget`, `MarketDataModule`, runs `SubscriptionService::reconcile` once at startup and ensures a `SyncStaticData` schedule (key `sde-sync`, interval `MARKET__SDE_SYNC_INTERVAL_SECS`, first run now).
- End-to-end test: wiremock ESI and SDE fixtures, real SQLite and Redis (`REDIS_URL`), `ManualClock`: boot catalog import, `acquire` a market, tick scheduler and dispatcher, run the supervisor, assert a snapshot, an outbox event published to `AlertsEvaluate` and a stored baseline; then `release` and assert the schedules are gone and no more requests are made.

- [ ] **Step 1: Write failing tests**: config `missing_compat_date_fails`, `bad_compat_date_format_fails`, `orders_refresh_below_300_rejected`, `contact_not_in_debug_output`; plus `market_e2e`.
- [ ] **Step 2: Run** `cargo test -p companion config` and `cargo test -p market-data --test market_e2e`. Expected: FAIL.
- [ ] **Step 3: Implement** config and wiring.
- [ ] **Step 4: Run** the full verification: `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `cargo test --workspace --all-features` (Redis up), `cargo build --workspace --release --locked`, `bash scripts/check-docs.sh`, `cargo tree -d --workspace`. Record counts in `docs/project-status.md` and list unverified items.
- [ ] **Step 5: Run** `LIVE_ESI=1 cargo test -p platform-eve --test live_esi -- --ignored` once more against the finished client and record the result.
- [ ] **Step 6: Commit** `wire market intelligence and record Phase 4 acceptance`.

---

## Self-review notes
- Coverage of master prompt §28 Phase 4: SDE import (3, 4), autocomplete (5), ESI client (6), pagination (7), rate limits (6, 10), orders collection (10), history (11), financial calculations and `Isk` (1, 8), shared subscriptions and demand-driven scheduling (9). Entry criterion (`market-data.md` price rules): Task 2.
- Out of scope: alert entities, commands, notifications (Phases 5, 6). Retention of history rows is Phase 7; only the latest snapshot per subscription is kept.
- Owner decision recorded: market data is a separate module behind `kernel` ports (ADR 0020).
- Open decision for the owner: the `range`/`min_volume` rule in Task 2 (buy orders with `min_volume > 1` are ignored; `location` scope ignores remote orders). Task 8 tests pin it.
