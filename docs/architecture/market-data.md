# Market data

Authoritative source for price definitions, executable-price rules, historical averages and staleness. Implemented by `modules/market-data` ([ADR 0020](../adr/0020-market-data-module-and-price-rules.md)); other modules use it only through the `kernel` market ports.

## Identity
A shared market is `region_id + type_id` ([ADR 0008](../adr/0008-market-subscription-dedup.md)). Orders are always requested with `type_id`. Scope filtering is local, on a compact per-location aggregate stored with each snapshot.

## Demand ([ADR 0021](../adr/0021-idempotent-market-demand-holders.md))
A market is collected while at least one named holder holds it (`MarketDemand::hold`, `release`, `replace_holds`). Every call is idempotent: holding twice counts once, releasing an unknown holder does nothing, and holding another market moves the hold. The first holder creates the subscription and its `market-orders:*` and `market-history:*` schedules; the last one leaving removes the schedules (stored data stays until retention). `replace_holds(prefix, holds)` sets every holder with that key prefix in one transaction; the alerts module runs it at every start for `market-alerts:`. Unknown regions and non-marketable items are `Validation` errors.

### PostgreSQL concurrency ([ADR 0033](../adr/0033-postgresql-and-checked-sql.md))
Demand is a count over holder rows, so every writer locks the subscription row (`FOR UPDATE`) before it counts. Lock order is the holder row, then subscription rows by ascending id, so two holders moving between the same two markets cannot deadlock. `hold`, `release`, `replace_holds` and `reconcile` run whole transactions through `retry_transaction`; they have no external effect. Order and history collection lock the subscription row (`FOR NO KEY UPDATE`) before they compare observation times or recompute baselines; a lost race returns a transient error and the job retries. Retention skips subscriptions that a concurrent hold has locked. Reads that span several statements (snapshot, depth, baseline plus revision, monitoring evidence) run in one `REPEATABLE READ` read-only transaction. Searches match on the stored lower-cased name and order ties with `COLLATE "C"`, the byte order SQLite used. The old SQLite migration test that forced a re-import has no PostgreSQL counterpart: the baseline already contains the volume column, and the transfer tool copies the release row.

## Monitoring reads (Phase 9)
`MarketMonitor` implements the kernel `MarketInputs`, `DemandAudit` and collection evidence ports with batched aggregate reads over the holders, subscriptions, snapshots and baselines tables. A baseline's revision is its `computed_at`, replaced by every history recompute, and `MarketView::baseline` returns it as `BaselineView::computed_at` (`0` when no stored row exists), read in the same transaction as the history days it was computed from, so a concurrent history commit cannot pair the old average with the new revision). A market counts once however many holders it has. Details: [observability](../operations/observability.md#evidence-providers-phase-9-job-92).

## Events
Both collectors write their event to the outbox in the same transaction as the data: `MarketSnapshotUpdated` with each new snapshot, `MarketBaselineUpdated` at most once per market and UTC day. They go to `jobs:alerts:evaluate`, which the alerts module consumes ([alert engine](alert-engine.md)). Events are only triggers; consumers read the current data.

## Scopes
| Scope | Orders that count |
|---|---|
| `region` | every order in the region, including player-structure orders |
| `npc-stations` | orders with `location_id` below 1,000,000,000,000 |
| `location` | orders at exactly that `location_id` |

## Price definitions (verified live 2026-12-15, see [research](../research/eve-esi.md))
- **Current sell price**: the lowest price among sell orders in scope with `volume_remain > 0`. Sell orders always carry `range: region` and `min_volume: 1`, so `range` and `min_volume` never exclude one.
- **Current buy price**: the highest price among buy orders in scope with `volume_remain > 0` and `min_volume <= 1`. A seller of one unit cannot fill an order with a larger minimum. About 8% of live buy orders had a larger minimum.
- **Order `range` is not applied.** For `region` and `npc-stations` the price is the best price in the market, not a price a particular buyer can reach. For `location` scope an order counts only when it is at that location; buy orders elsewhere whose `range` (`station`, `solarsystem`, `region` or a jump count) would reach the location are **not** counted, because the catalog holds no jump distances. A `location` buy price is therefore a lower bound, and messages must say so.
- **Unavailable**: no matching order gives `price = None`. It is never zero and never triggers an alert.
- **Prices** are exact `Isk` hundredths. An order whose price has more than two decimals, is negative or is not a plain number is dropped and counted.

## Observations and freshness
- `observed_at` is the response `Last-Modified`; `fetched_at` is the local clock. A snapshot with an older `observed_at` never replaces a newer one.
- **Fresh**: `now - observed_at <= MARKET__FRESHNESS_LIMIT_SECS` (default 900). **Stale**: older; stale observations never trigger alerts and the scheduler refreshes them. **Unavailable**: no snapshot has ever been stored.
- A snapshot is stored only when every page was fetched and `Last-Modified` matched on every page and `X-Pages` did not change. Otherwise nothing is stored and the previous snapshot stays.
- `304 Not Modified` carries no body; only `fetched_at` and `expires_at` change.

## Historical average
`sum(average x volume) / sum(volume)` over complete UTC days in the window, in exact decimals ([ADR 0009](../adr/0009-historical-average.md)).
- Window of `N` days ends the day **before** today (today is incomplete); it holds the `N` days before today.
- Missing days are skipped. A day with `average <= 0` is dropped. Zero total volume or no days gives no baseline, never zero.
- `MarketReader::baseline` computes the average from the stored days for the current UTC day on every read, so a day that left the window never lingers. The stored `market_data_baselines` rows are recomputed on every history run, including a `304`, and feed the once-per-day `MarketBaselineUpdated` event.
- `MarketReader::latest_snapshot` reads the snapshot header and its prices in one read transaction.
- Changing `MARKET__ORDERS_REFRESH_SECS` applies to existing markets at the next start: `reconcile` updates the stored interval and keeps `next_run_at`.
- History is regional. Alerts on `npc-stations` or `location` scope disclose a regional baseline. CCP global average prices are never substituted.
- Result is rounded half away from zero to hundredths. Deviation: `(current - average) / average x 100`, undefined when the average is zero.

During holder reconciliation, an invalid market loses its previous hold. The subscription is recounted and both schedules are removed when no holders remain.

## Polling cost
One page per item-region (most items) costs 2 tokens per `200` and 1 per `304`. `market-order` group: 12,000 tokens per 15 minutes. With a 5-minute refresh a market uses 6 tokens per 15 minutes, so with a 600-token reserve about 1,900 one-page markets fit. A market with `P` pages costs `P` times as much. History is one request per market per day against 100 requests per minute per IP. The shared `RateBudget` stops requests when the bucket is at the reserve or after a `429`; jobs then retry later, which stretches the refresh interval instead of failing. Items with more than 1,000 orders need several pages; the first live check found one page for every item tried.

## Go backend (G04)
Status: ported for the first complete workflow. The rules above are unchanged; the Go code follows the Rust reference (L02) and the shared tables in `contracts/`.

- **Layout.** `internal/kernel/market` holds the shared types and events (`Market`, `Baseline`, `Scope`, `Hold`, `SnapshotUpdated`, `BaselineUpdated`). `internal/modules/marketdata` has `domain` (history baseline over complete days), `application` (planner, demand, orders and history collectors, reader), `adapters/pgstore`, `adapters/esi` and `adapters/jobs` (`FetchMarketOrders`, `FetchMarketHistory`). The composition lives in `internal/app/market.go`. The module imports only the kernel and platform packages; alerts reach it through kernel ports.
- **One collection per market.** Holders register demand; the first holder creates the subscription and both schedules, the last release removes them. A restart repairs a missing hold. A refresh makes one paged request per region and type, however many users hold the market. Pages are read through `platform/esi` (required headers, `ETag` and `304`, page consistency check); a snapshot is stored only when every page arrived.
- **Wire form.** `SnapshotUpdated.observed_at` is a JSON integer (milliseconds), as the message contract says. It was first written with `clock.Millis`, which marshals as a decimal string; the contract test over every envelope the real flow writes (`TestEveryEnvelopeTheRealFlowWritesMatchesItsContract`) found it and the field is now an `int64`. `BaselineUpdated.utc_day` is an `int32`.
- **Money.** Prices are integer hundredths of ISK (`kernel/money`). The history average is computed over complete UTC days only and rounds explicitly; no floating point touches a price.
- **Not ported in G04.** The static-data import (`SyncStaticData`, ported in G06.7D, see [the catalog refresh](#catalog-refresh-g067d)), depth-ladder levels (ported with the contracts module in G05 wave B, see below), the monitoring readers, and the Rust-versus-Go comparison of collected snapshots.

### Depth ladders (G05 wave B)
A collection now also stores, per location, the cheapest ten ask levels and the highest ten bid levels (equal prices add up; a buy order with a minimum volume above one is left out; an order with no units left is ignored) with a flag per side that says the ladder was cut. The levels are written in the same transaction as the snapshot and replaced by the next one; an older observation never replaces newer levels. `DepthReader` answers a quote for a station and a type from the stored levels: not collected, unknown location (a structure or an unknown id), or quoted with its age and a fresh or stale mark; a quote without levels is never a price of zero. The contracts module is the consumer (ADR 0031). Shared cases: `contracts/cases/market-depth/ladders.json`.

### Catalog refresh (G06.7D)
`SyncStaticData` and the `sde-sync` schedule are ported from the Rust reference (`modules/market-data/src/catalog`, `sde_source.rs`, `crates/platform-eve/src/sde.rs`).

- **Schedule.** At every start `sde-sync` is written whole (`INSERT ... ON CONFLICT DO UPDATE`, as `schedule::upsert` does): queue `StaticData`, payload `{}`, interval `MARKET__SDE_SYNC_INTERVAL_SECS` (default 86,400), first run now. A first start therefore loads the catalog without waiting a day, a changed interval takes effect, and every later start costs one small request. A schedule an operator disabled stays disabled, as in the reference.
- **Version check.** One request reads the index of the current release and builds the fingerprint, the seven table versions (`groups`, `mapRegions`, `mapSolarSystems`, `npcCorporations`, `npcStations`, `stationOperations`, `types`) as `name=version` joined by `;` in bytewise order. This is the Rust format, so a catalog the Rust backend stored matches after the switch and is not downloaded again. A fingerprint equal to the stored one ends the job with nothing downloaded; a release the migrations cleared (`market_data_sde_release` emptied by 0002 and 0018) always imports.
- **What is read.** Types (English name, market group, published flag, volume in whole micro cubic metres, rounded half away from zero, absent when negative, not finite or above 10^9 m³; category through the type's group), regions, and NPC stations (named `<system> - <corporation>` plus ` <operation>` when the station uses its operation name; a station whose system or corporation is unknown is skipped). A row without an English name is skipped. A row that is not valid JSON of its shape, or lacks or overflows an id, stops the load and names the table and line.
- **Validation and replacement.** The whole release is checked before anything is written (`application.validateCatalog`): no duplicate type, region or station id, no blank or NUL name, no id that does not fit its column, at least one published type and one region. Hardening beyond the reference: an empty or repeated table would have erased or half-written the catalog there; here it is refused as an upstream protocol fault. The replacement is one transaction (array inserts per table, then the release record): readers see the old catalog or the new one, a failure rolls back and keeps both rows and fingerprint. No transaction is open while the network is read.
- **Failures.** A host that cannot be reached, a cut-off gzip body, 429 and 5xx are transient (retried by the job system); a body over the 256 MiB limit and other 4xx are permanent infrastructure faults; an index or row that is not what the export promises, a missing table and a table on another origin are upstream protocol faults (dead-lettered, and the next scheduled run looks again).
- **Shared reader.** `internal/platform/sdeexport` is the one transport (index, same-origin rule, size limit, categories, line numbering). The catalog adapter (`marketdata/adapters/sde`) and the industry recipe reader (`industry/adapters/sde`, recipes unchanged) both use it. Known difference: names are lowercased with Go's `strings.ToLower`; Rust's `to_lowercase` also applies the final-sigma rule and the Turkish dotted capital I, so a name with those characters would store a different `name_lower` (EVE names have none that differ; the parity scenario covers accented Latin).
- **Tests.** `adapters/sde`, `adapters/pgstore/catalog_import_test.go`, `adapters/jobs/static_test.go`, `application/catalog_test.go`, `platform/sdeexport`, the end-to-end `internal/app/sde_e2e_test.go`, and three parity scenarios (`static-data`, `static-data-malformed`, `static-data-unchanged`) that compare the Rust and Go catalog, release record, job rows and requests to the export. No test reaches the real export: the `internal/app` tests default to a closed port and do not schedule the refresh unless they ask (`EnableCatalogRefresh`).
