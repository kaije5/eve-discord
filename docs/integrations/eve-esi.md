# EVE ESI integration

Authoritative source for how the application uses ESI. Research and live measurements are in `docs/research/eve-esi.md`; the price and baseline rules are in `docs/architecture/market-data.md`.

Status: market routes implemented in Phase 4 and need no character scope. Authenticated routes are used only for a character whose owner granted the scope: the character's assets from P03 (`esi-assets.read_assets.v1`, [ADR 0030](../adr/0030-inventory-and-reservations.md)) and the character's contracts from P04 (`esi-contracts.read_character_contracts.v1`, [ADR 0031](../adr/0031-contracts-and-obligations.md)).

## Routes
| Use | Route | Notes |
|---|---|---|
| Order book of one market | `GET /markets/{region_id}/orders?type_id={type_id}&order_type=all&page=N` | Always filtered by `type_id`. Whole regions are never fetched. |
| Daily history of one market | `GET /markets/{region_id}/history?type_id={type_id}` | Regional only. About 13 months of daily rows. |
| A character's assets | `GET /characters/{character_id}/assets?page=N` (bearer token) | Requires `esi-assets.read_assets.v1`. Read hourly through the grants sync runner. |
| A character's contracts | `GET /characters/{character_id}/contracts?page=N` (bearer token) | Requires `esi-contracts.read_character_contracts.v1`. Every page or nothing (`X-Pages` and `Last-Modified` must agree, at most 500 pages). Read through the grants sync runner about every 15 minutes, or when ESI's cache expires. Corporation, auction and loan contracts are skipped and counted. |
| Items of one contract | `GET /characters/{character_id}/contracts/{contract_id}/items` (bearer token) | Same scope. Read once per exchange, open ones first, at most 25 per run. A `404` or an empty list marks the exchange `hidden`. Never called for a courier. |

## Request rules (`platform-eve`, `EsiClient`)
- Every request carries `User-Agent` and `X-Compatibility-Date` from configuration (`EVE_COMPANION__EVE__USER_AGENT`, `EVE_COMPANION__EVE__COMPATIBILITY_DATE`). Put an application name, version and contact address in the user agent in deployment; ESI may ban generic agents.
- Conditional requests: the stored `ETag` is sent as `If-None-Match`. A `304` has no body and costs one token; it only moves the stored fetch time and cache window.
- `Expires` is the earliest useful next fetch. A job that fires earlier is skipped without a request. History follows its own `Expires` (about 11:05 UTC), orders about five minutes.
- Orders are paged. A snapshot is stored only when every page was fetched and `Last-Modified` and `X-Pages` agreed on every page. Anything else is discarded, the previous snapshot stays, and the failure is transient.
- Prices are parsed from the JSON number text with at most two decimals into integer hundredths. Orders with more precision, negative or non-finite prices are skipped and counted.

- Assets are paged like orders: the whole list is used only when every page was fetched, `X-Pages` agrees, `Last-Modified` did not change between pages and there are at most 500 pages. Otherwise nothing is committed and the previous snapshot stays. A `401` or `403` is an authentication failure and marks the grant as needing reconnection; it is never retried. The bearer header is marked sensitive and never logged. Rows with an unknown location type or a non-positive quantity are skipped and counted.

## Rate limits
- The client keeps a token budget per rate-limit group from `X-Ratelimit-Group` and `X-Ratelimit-Remaining`. Costs: 2XX 2, 3XX 1, 4XX 5, 5XX 0. The `market-order` group allows 12,000 tokens per 15 minutes.
- No request is sent while a group is at or below the reserve (`EVE_COMPANION__MARKET__TOKEN_RESERVE`, default 600). The job then fails with a rate-limit error carrying `retry_after`, and the worker runtime reschedules it without sleeping.
- History has no token headers; the client keeps its own allowance of 100 `market-history` requests per rolling minute, shared by all workers. Past it the job fails with a rate-limit error and `retry_after`, and nothing is sent.
- `429` honors `Retry-After`. `X-ESI-Error-Limit-Remain` at or below its floor blocks all requests until the reset.
- Order refreshes are never more frequent than five minutes (`EVE_COMPANION__MARKET__ORDERS_REFRESH_SECS`, minimum 300), because ESI caches orders for five minutes.

## Static data
The catalog comes from CCP's static data export (`sde.evetech.net`), not from ESI. Details are in `docs/architecture/market-data.md`.

## Verification
> Test paths below that name `crates/` or `apps/companion/tests` are Rust-era and exist only at the tag `rust-l02-final`; the Go tests live under `backend/internal/`.

- Assets: mocked ESI in `crates/platform-eve/src/esi/assets.rs` tests (paging, consistency, skipped rows, 401 and 403) and `apps/companion/tests/stock_e2e.rs`. **Not run:** a real asset sync against ESI; the exact path (no trailing slash) and the `Last-Modified` handling on authenticated pages are unverified live.
- Contracts: mocked ESI in `crates/platform-eve/src/esi/contracts.rs` tests (paging, consistency, ISK and volume parsing, skipped rows, 404 on items), `modules/contracts/src/source.rs` tests and `apps/companion/tests/contracts_e2e.rs`. **Not run:** a real contracts sync against ESI. Unverified live: that `price` and `reward` follow the issuer's side as documented, the status of a contract that expired unaccepted, what the items route answers for a private exchange, and the `raw_quantity` values of blueprint copies.
- Automated: mocked ESI (wiremock) in `platform-eve` unit tests and the end-to-end test `modules/market-data/tests/market_e2e.rs`.
- Live, opt-in: the Rust-era `LIVE_ESI=1 cargo test` command is history (the code is at the tag `rust-l02-final`). The Go live tests are opt-in (`EVE_COMPANION_LIVE=1`, `backend/internal/app/live_test.go`), never run in CI and never with production credentials; see [testing](../development/testing.md). Results are recorded in `docs/project-status.md`.
