# ADR 0020: Market data as its own module, price rules

## Status
Accepted (owner decision 2026-12-15 on module placement) and implemented in Phase 4.

## Context
The design (section 5) listed one module for all market behavior. Market collection is useful beyond price alerts (a later manufacturing or wallet module will read prices and the item catalog). Modules may not depend on each other. Open ESI questions were checked live on 2026-12-15 ([research](../research/eve-esi.md)).

## Decision
- `modules/market-data` owns the SDE catalog, autocomplete, shared subscriptions, order snapshots, history and baselines, and the jobs that fill them. It exposes `kernel` ports: `MarketDemand` (acquire and release a market), `MarketView` (price per scope and side, baseline) and `CatalogLookup` (autocomplete). `modules/market-alerts` (Phase 5) depends on `kernel` only and receives implementations from `apps/companion`.
- Per snapshot the module stores a per-location aggregate (best sell, best buy, volumes), not raw orders. Region and NPC-station prices are derived from it. Only the latest snapshot per market is kept.
- Price rules are those in [market data](../architecture/market-data.md): sell is the lowest in scope, buy is the highest with `min_volume <= 1`, `range` is not applied, location scope counts only orders at that location.
- Station names in the catalog are built from the SDE as `<system> - <corporation> <operation>` because `npcStations` carries no name.

## Alternatives
- Keep market data inside the alerts module: fewer ports, but every later consumer would depend on alerts. Rejected by the owner.
- Store raw orders: allows exact range handling but costs thousands of rows per market per refresh and a retention job. Rejected for the MVP.
- Apply `range` using jump distances from the SDE stargate graph: needs a route computation per observer. Deferred.

## Trade-offs
Ports and shared types live in `kernel`, so a change to a market type touches two crates. A `location` buy price can miss better orders from other stations that reach the location. Station names can repeat inside one system; autocomplete returns the station id.

## Consequences
`apps/companion` constructs the market module and hands its ports to later modules. Phase 5 reads prices only through `MarketView`.

## Reconsider when
A second module needs jump-aware prices, orders per scope exceed what the aggregate answers, or the SDE gains station names.
