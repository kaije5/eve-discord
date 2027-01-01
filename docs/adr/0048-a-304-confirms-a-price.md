# ADR 0048: A 304 from ESI confirms a price

## Status
Accepted 2027-01-01 (defect found by the L04 T10 acceptance run, [ADR 0047 amendment T10](0047-profit-finder.md#amendment-t10-acceptance-run); the instruction to fix it came from the owner's thread). Refines the freshness rule of [ADR 0020](0020-market-data-module-and-price-rules.md). It does not reverse it: the observation time is still ESI's `Last-Modified`.

## Context
A collection sends the stored `ETag` as `If-None-Match`. When the book has not changed ESI answers `304`, and market data stored only a new `fetched_at` and `expires_at`. Every price reader judges freshness from `observed_at`, so a quiet market (a book that does not change for the freshness limit, 900 s by default) turned **stale** although ESI had confirmed it a few minutes earlier. Stale prices never trigger alerts and the profit finder, the build planner and the contracts appraisal refuse to rank or value rows built from them. The collection monitor already counted a `304` as current (it reads `fetched_at`), so the two parts disagreed: the monitor said "collected", the price said "stale".

Constraints on a fix:
- `observed_at` is the time of the data. Alerts dedupe and order on it (`covered_observed_at`, `last_observed_at`), the snapshot event key and the "older answer never replaces a newer one" rule use it, and the profit finder's "what changed since you looked" stores it. Moving it on a `304` would hide a real change: a later `200` whose `Last-Modified` is earlier than the moved time (clock skew between this host and ESI is enough) would be rejected as older.
- A `304` must never make a changed or failed market look confirmed.

## Decision
- **A new column `market_data_snapshots.confirmed_at`** (migration `0051_market_data_confirmed_at.sql`, nullable, no rewrite). It is the local time of the last `304` that confirmed the stored observation; `NULL` means none did.
- **`TouchSnapshot` (a `304`) sets `fetched_at` and `confirmed_at` to the time of the reply** and moves the cache window, as before. `confirmed_at` only moves forward (`GREATEST`). The observation time, the `ETag`, the prices, the ladders and the outbox are not touched: a `304` writes no history and no event.
- **Storing a snapshot resets `confirmed_at` to `NULL` when the observation is new** and keeps it when the observation is the same one stored again. An older answer is still refused before it writes anything.
- **The age of a price is counted from the later of `observed_at` and `confirmed_at`** (`domain.FreshnessBasis`), in `Reader.Price`, `DepthReader` (single and batch). The boundary is unchanged: an age equal to the limit is fresh, one millisecond more is stale.
- **The observation time a reader returns is still `observed_at`.** Every consumer keeps what it rests on: alerts (fresh gate, dedupe, ordering), the planner and the finder (`Freshness` for the gate, `ObservedAt` as "price as of" and for "what changed"), the contracts appraisal, Today. No consumer code changes; a quiet market reads `fresh` with an old "as of" time, which is true: the book is what it was then.
- **Errors are not confirmations.** A failed request, a `429`, a protocol error or a partial page set returns before the touch and changes nothing; a price then ages out one freshness limit after the last confirmation.
- **No change to the collector's schedule or request rate.** `Expires` still gates requests.

## Alternatives
- **Set `observed_at` to the time of the `304`.** No migration. Rejected: it breaks the older-answer rule (a `200` after skew looks older and a real change is hidden), makes every `304` look like a new observation to alerts and to the finder's change detection, and loses the time of the data.
- **Judge freshness from `fetched_at`.** No migration and the monitor already uses it. Rejected: a `200` is stored with `fetched_at = now` while `Last-Modified` can be minutes older, so every complete fetch would look fresher than ESI said, a change of the rule for all prices, not only for a confirmed one.
- **Raise the freshness limit above the longest quiet period.** Rejected: it hides real staleness (an ESI outage) for the same time.
- **Let the consumers decide (pass both times to the planner and the finder).** Rejected: each would repeat the rule; the reader owns freshness.

## Trade-offs
- One more column and one more read expression (`COALESCE(confirmed_at, 0)`) on the three snapshot reads. The column is nullable, so the migration is instant and old rows read as "never confirmed".
- `confirmed_at` uses the local clock. It is set only when ESI answered `304` to our `If-None-Match` at that moment; the local time of the reply is at most the request latency later than ESI's own confirmation. A local clock that runs ahead makes a price look fresh for that much longer; the local clock already decides every cache window.
- A quiet market shows fresh beside an old `observed_at`. Displays that print "age" from `observed_at` show the age of the data, not its confirmation.

## Consequences
- The profit finder ranks a quiet market's rows again; alerts keep evaluating it (no crossing is repeated: the observation did not change).
- **Residual risk, not closed here:** `If-None-Match` is sent on page 1 only (`platform/esi`, later pages are never conditional) and a `304` ends the read. If ESI's `ETag` of page 1 can stay equal while a later page changes, a multi-page market could be confirmed while part of it moved. The first live check found one page for every item tried, and this risk already existed for `fetched_at`; the new rule makes it visible as a price that stays fresh. The opt-in [measurement procedure](../integrations/eve-esi.md#measuring-304-behaviour-opt-in) asks for it to be looked at on a market of several pages (for example Tritanium in The Forge) before anyone relies on a quiet multi-page market.
- The ETag of a `304` reply is not stored (it equals the one sent). ESI's `Last-Modified` on a `304` is not read; measurement decides whether it could replace the local time.
- Rollback: `confirmed_at` is additive. An older image ignores it and behaves as before (a quiet market goes stale after the limit).

## Reconsider when
- Live measurement shows that a `304` does not imply an unchanged later page, or that the `304` carries a `Last-Modified` worth using as the confirmation time.
- A market of several pages is collected for a consumer that cannot accept that risk: store the page count and refuse the confirmation for more than one page.
- The freshness limit becomes shorter than the refresh interval plus ESI's cache window (then a confirmed price could be stale before the next confirmation).
