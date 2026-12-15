# EVE ESI integration

Authoritative source for how the application uses ESI. Research and live measurements are in `docs/research/eve-esi.md`; the price and baseline rules are in `docs/architecture/market-data.md`.

Status: implemented in Phase 4. Only public, unauthenticated market routes are used. No character scope is needed for market data.

## Routes
| Use | Route | Notes |
|---|---|---|
| Order book of one market | `GET /markets/{region_id}/orders?type_id={type_id}&order_type=all&page=N` | Always filtered by `type_id`. Whole regions are never fetched. |
| Daily history of one market | `GET /markets/{region_id}/history?type_id={type_id}` | Regional only. About 13 months of daily rows. |

## Request rules (`platform-eve`, `EsiClient`)
- Every request carries `User-Agent` and `X-Compatibility-Date` from configuration (`EVE_COMPANION__EVE__USER_AGENT`, `EVE_COMPANION__EVE__COMPATIBILITY_DATE`). Put an application name, version and contact address in the user agent in deployment; ESI may ban generic agents.
- Conditional requests: the stored `ETag` is sent as `If-None-Match`. A `304` has no body and costs one token; it only moves the stored fetch time and cache window.
- `Expires` is the earliest useful next fetch. A job that fires earlier is skipped without a request. History follows its own `Expires` (about 11:05 UTC), orders about five minutes.
- Orders are paged. A snapshot is stored only when every page was fetched and `Last-Modified` and `X-Pages` agreed on every page. Anything else is discarded, the previous snapshot stays, and the failure is transient.
- Prices are parsed from the JSON number text with at most two decimals into integer hundredths. Orders with more precision, negative or non-finite prices are skipped and counted.

## Rate limits
- The client keeps a token budget per rate-limit group from `X-Ratelimit-Group` and `X-Ratelimit-Remaining`. Costs: 2XX 2, 3XX 1, 4XX 5, 5XX 0. The `market-order` group allows 12,000 tokens per 15 minutes.
- No request is sent while a group is at or below the reserve (`EVE_COMPANION__MARKET__TOKEN_RESERVE`, default 600). The job then fails with a rate-limit error carrying `retry_after`, and the worker runtime reschedules it without sleeping.
- History has no token headers; the client keeps its own allowance of 100 `market-history` requests per rolling minute, shared by all workers. Past it the job fails with a rate-limit error and `retry_after`, and nothing is sent.
- `429` honors `Retry-After`. `X-ESI-Error-Limit-Remain` at or below its floor blocks all requests until the reset.
- Order refreshes are never more frequent than five minutes (`EVE_COMPANION__MARKET__ORDERS_REFRESH_SECS`, minimum 300), because ESI caches orders for five minutes.

## Static data
The catalog comes from CCP's static data export (`sde.evetech.net`), not from ESI. Details are in `docs/architecture/market-data.md`.

## Verification
- Automated: mocked ESI (wiremock) in `platform-eve` unit tests and the end-to-end test `modules/market-data/tests/market_e2e.rs`.
- Live, opt-in: `LIVE_ESI=1 cargo test -p platform-eve --test live_esi -- --ignored` (public requests, no credentials). Results are recorded in `docs/project-status.md`.
