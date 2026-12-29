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
- **Not ported in G04.** The static-data import (`SyncStaticData`: tests seed the `market_data_*` tables directly), depth-ladder levels (ported with the contracts module in G05 wave B, see below), the monitoring readers, and the Rust-versus-Go comparison of collected snapshots.

### Depth ladders (G05 wave B)
A collection now also stores, per location, the cheapest ten ask levels and the highest ten bid levels (equal prices add up; a buy order with a minimum volume above one is left out; an order with no units left is ignored) with a flag per side that says the ladder was cut. The levels are written in the same transaction as the snapshot and replaced by the next one; an older observation never replaces newer levels. `DepthReader` answers a quote for a station and a type from the stored levels: not collected, unknown location (a structure or an unknown id), or quoted with its age and a fresh or stale mark; a quote without levels is never a price of zero. The contracts module is the consumer (ADR 0031). Shared cases: `contracts/cases/market-depth/ladders.json`.
