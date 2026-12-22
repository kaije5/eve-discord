# EVE ESI research

Status: Phase 0. Verified 2026-12-14. Classes: **Doc**, **Live** (unauthenticated public requests, generic User-Agent, no credentials), **Assumed**, **Not found**. The ESI API Explorer is a JavaScript shell, so per-route parameters, auth flags and response fields could not be read and must be confirmed from the OpenAPI spec or live.

## Endpoints
| Need | Route | Class |
|---|---|---|
| Regional orders | `/markets/{region_id}/orders` | Doc (path only) |
| Regional history | `GET /markets/{region_id}/history/` | Doc (path only) |
| Global prices, types, regions, stations, names | not found in docs read | Not found |

- Public access: **Live**. Orders and history both returned 200 with no token.
- Order fields: **Live**. `duration`, `is_buy_order`, `issued`, `location_id`, `min_volume`, `order_id`, `price`, `range`, `system_id`, `type_id`, `volume_remain`, `volume_total`. `range` is a string: `station`, `region`, or a jump count (`1`,`2`,`4`,`5`,`10`,`20` seen). `price` is a JSON number with at most 2 decimals; parse it as a decimal string, never as `f64`.
- Structure orders in regional results: **Live**, yes. 14 of 215 Tritanium orders in The Forge had `location_id` above 1e12 (player structures). "Entire region" prices therefore include structure orders, and station alerts must filter by `location_id`. Spec §32 excludes only private-structure market *integration*, so decide in the design whether region prices include them.
- Station-level history: **Not found**. History is regional only, so station-scoped alerts must disclose a regional baseline (spec §9.3).
- `type_id` filter on orders: **Live**, works (`?type_id=34&order_type=all` returned 215 orders on 1 page, `x-pages: 1`). History also took `type_id`.

## Pagination
- `page` parameter from 1; `X-Pages` header gives the total. [x-pages](https://developers.eveonline.com/docs/services/esi/pagination/x-pages/)
- Orders use it: **Live**. Page size is 1,000 orders. Unfiltered The Forge is 428 pages, so item-filtered requests are mandatory.
- Rule: never treat a partly fetched order set as a snapshot (spec §9.6). Fetch all pages or discard.
- Best Practices say paginated resources keep the same `last-modified` across pages; compare it between pages to detect a mid-fetch change. [best-practices](https://developers.eveonline.com/docs/services/esi/best-practices/)

## Caching
- Orders: "cached for 5 minutes". [blog](https://developers.eveonline.com/blog/market-orders-rate-limit-rolls-out-on-february-24-2026)
- History: **Live**. `Expires` was 11:05 UTC the next day, `Last-Modified` 11:03 UTC; the data updates daily around 11:03-11:05 UTC, not every 5 minutes. Still read `Expires` per response. Orders returned `Expires` exactly 5 minutes after `Last-Modified`. Both sent `ETag`; history's is weak (`W/`).
- History returns about 13 months of daily rows (408 rows seen), so 90-day averages are covered. Each row: `average`, `date`, `highest`, `lowest`, `order_count`, `volume`.
- Use `Expires`, `Last-Modified`, `ETag`. "You should not update before" `expires`. Send `If-None-Match`, expect `304`. [best-practices](https://developers.eveonline.com/docs/services/esi/best-practices/)
- Doc inconsistency: the rate-limit page says 3XX responses "promote the use of `If-Modified-Since` and `If-Match`". Support `If-None-Match` first, test `If-Modified-Since` live.

## Rate limits ([rate-limiting](https://developers.eveonline.com/docs/services/esi/rate-limiting/))
- Token costs: 2XX = 2, 3XX = 1, 4XX = 5 (not 429), 5XX = 0.
- Floating window (15 minutes in examples); tokens return after the window. One bucket per rate-limit group and user pair.
- Unauthenticated bucket key: source IP (plus app ID if a token is supplied). Authenticated: `<appId>:<characterId>`.
- Headers: `X-Ratelimit-Group`, `X-Ratelimit-Limit` (e.g. `150/15m`), `X-Ratelimit-Remaining`, `X-Ratelimit-Used`. On 429: `Retry-After` seconds.
- Market-orders group: **Live** `x-ratelimit-group: market-order`, `x-ratelimit-limit: 12000/15m`, `x-ratelimit-used: 2` per 200 response. The 15-minute window is now confirmed.
- History returned no `X-Ratelimit-*` headers (only `x-esi-error-limit-*`: remain 100, reset 20), consistent with the 100 requests per minute per IP monolith limit above.
- Not all routes are limited yet; read the headers per response.
- History: "100 requests per minute, per IP address" monolith limit, shared with all apps and the game client; returns 429 with `{"error":"Too many requests."}` without normal headers.
- Error limit for routes without the new limiter: at most 100 non-2xx/3xx per minute, then 420 on all routes. Headers `X-ESI-Error-Limit-Remain`, `X-ESI-Error-Limit-Reset`. [best-practices](https://developers.eveonline.com/docs/services/esi/best-practices/)

## Required request headers
- `User-Agent` should carry an email and app name with version (both "strongly preferred"). A missing or generic UA can get the app banned; the blog names default library UAs as a risk.
- `X-Compatibility-Date: YYYY-MM-DD`. Without it the oldest compatibility date applies. The date rolls at 11:00 UTC. [overview](https://developers.eveonline.com/docs/services/esi/overview/)
- Decision: always send a pinned compatibility date from config, and a UA built from config (app name, version, contact). The contact email must come from config, never be hardcoded.

## Capacity estimate (inputs now Live-verified except page count per item)
Inputs: orders filter by `type_id`, one page per item-region (true for Tritanium: 215 orders; items with over 1,000 orders need more), cache 5 minutes, 2 tokens per 2XX, 12,000 tokens per 15 minutes.
- Budget: 6,000 requests per 15 minutes, so 400 per minute at most.
- Target of 1,000 item-region markets, each refreshed every 5 minutes: 1,000 requests per 5 min = 3,000 per 15 min = 6,000 tokens (50% of budget). With `304` responses at 1 token it is lower.
- If a market needs several pages, cost scales linearly: 2 pages doubles it to 100% of budget. Scheduler must therefore track tokens used from `X-Ratelimit-Remaining` and slow or widen refresh intervals before 429.
- Unfiltered fetch is 428 pages (856 tokens) per region per cycle, so never poll whole regions.
- History: 1,000 markets once per day at 100 requests per minute is about 10 minutes of requests.
- Unauthenticated limits are per source IP: a shared host IP shares the bucket with any other client on it.

## Static Data Export ([static-data](https://developers.eveonline.com/docs/services/static-data/))
- Host `sde.evetech.net`; `https://sde.evetech.net/tranquility/latest/` redirects to the current release (read 2026-12-14: release `20261211T110725Z`, build `3820848`).
- Per table: `<table>.jsonl`, `<table>/<key>.json`, `<table>.schema.json`, `.fb`, `.fbs`. Always gzip. YAML not offered. Only current and previous releases kept.
- No checksums documented. Each table has a 64-char hex `version` that changes only when its data changes; use it for change detection and integrity of our own import, not as a signature.
- Tables seen: `types`, `groups`, `categories`, `marketGroups`, `mapRegions`, `mapSolarSystems`, `mapConstellations`, `npcStations`, `metaGroups`.
- **Not verified:** the `published` field on types, license or terms for SDE use, player structures (not in SDE; stations come from `npcStations` only).
- Impact: autocomplete uses SDE only (spec §8.8). Structures are out of MVP scope (spec §32).

## Live verification needed
Done live 2026-12-14: unauthenticated access, `type_id` filter, `X-Pages`, page size, field names, structure orders, history cadence, rate-limit headers.
Still open:
1. `304` behavior with `If-None-Match` and its token cost.
2. `range` and `min_volume` semantics for executable-at-station prices.
3. Whether the market-order bucket is shared by every host on one IP.
4. SDE license, `published` field, and the exact files needed.
5. How many items exceed one page in the chosen regions.

## Live results 2026-12-15 (Phase 4 spike, `crates/platform-eve/tests/live_esi.rs`)
- `If-None-Match` works: orders for `type_id=34` returned `304` with the same `ETag` and `Expires`, no body, `x-ratelimit-used: 1` (a `200` was 2). The `304` carries `Expires` but no `Last-Modified`; keep the stored one.
- Sell orders: `range` is always `region`, `min_volume` is always 1. Buy orders: `range` values seen are `station`, `solarsystem`, `region`, `1`, `2`, `4`, `5`, `10`, `20`, `40`; `min_volume` above 1 on 29 of 335 buy orders sampled (Tritanium, Pyerite, Mexallon, The Forge). The order parser must accept `solarsystem`.
- Orders and history responses carry `ETag`; history's is weak (`W/`), `Expires` 11:05 UTC next day, no rate-limit headers.
- One page held every item tried. `type_id` with no orders returns `200` and `[]`.
- SDE: `https://sde.evetech.net/tranquility/latest/` redirects (302) to `/tranquility/<release>/`; that URL returns a JSON index with `release`, `buildNumber`, `releaseDate` and per table `version` and `jsonl.url`. Table URLs end in `.jsonl` and are served with `content-encoding: gzip`. `types` is about 25 MB decoded (54,142 rows; 27,673 published; 19,983 published with `marketGroupID`). `types` rows: `typeID`, `groupID`, `name.<lang>`, `published`, optional `marketGroupID`. `groups` rows: `groupID`, `categoryID` (checked 2026-12-22 against release `20261217T111834Z`; the catalog import reads it for the type category). `mapRegions`: `regionID`, `name`. `mapSolarSystems`: `solarSystemID`, `regionID`, `name`. `npcStations`: `stationID`, `solarSystemID`, `ownerID`, `operationID`, `useOperationName`, no name. `npcCorporations`: `corporationID`, `name`. `stationOperations`: `operationID`, `operationName`.
- Not verified: whether the `market-order` bucket is shared with other hosts on the same IP; SDE license terms.
