# ADR 0048: A 304 from ESI confirms a price

## Status
Accepted 2027-01-01; amended 2027-01-01 (see [Amendment: every page must confirm](#amendment-every-page-must-confirm), which closes the residual risk named below) (defect found by the L04 T10 acceptance run, [ADR 0047 amendment T10](0047-profit-finder.md#amendment-t10-acceptance-run); the instruction to fix it came from the owner's thread). Refines the freshness rule of [ADR 0020](0020-market-data-module-and-price-rules.md). It does not reverse it: the observation time is still ESI's `Last-Modified`.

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
- **Residual risk (closed by the [amendment](#amendment-every-page-must-confirm) below):** `If-None-Match` is sent on page 1 only (`platform/esi`, later pages are never conditional) and a `304` ends the read. If ESI's `ETag` of page 1 can stay equal while a later page changes, a multi-page market could be confirmed while part of it moved. The first live check found one page for every item tried, and this risk already existed for `fetched_at`; the new rule makes it visible as a price that stays fresh. The opt-in [measurement procedure](../integrations/eve-esi.md#measuring-304-behaviour-opt-in) asks for it to be looked at on a market of several pages (for example Tritanium in The Forge) before anyone relies on a quiet multi-page market.
- The ETag of a `304` reply is not stored (it equals the one sent). ESI's `Last-Modified` on a `304` is not read; measurement decides whether it could replace the local time.
- Rollback: `confirmed_at` is additive. An older image ignores it and behaves as before (a quiet market goes stale after the limit).

## Reconsider when
- Live measurement shows that the `304` carries a `Last-Modified` worth using as the confirmation time.
- (Met, see the amendment.) A market of several pages is collected for a consumer that cannot accept the page-1-only risk.
- The freshness limit becomes shorter than the refresh interval plus ESI's cache window (then a confirmed price could be stale before the next confirmation).

## Amendment: every page must confirm
Status: Accepted 2027-01-01 (owner requirement: a `304` must never hide a change on a later page). Supersedes the "Residual risk" consequence and the `If-None-Match on page 1 only` behaviour of the decision above; everything else in the decision stands.

### Context
ESI pages an order book and every page has its own `ETag`. The first version sent `If-None-Match` for page 1 and ended the read on its `304`. Nothing shows that page 1's `ETag` moves when only page 2 changes, so a multi-page market could have its `confirmed_at` renewed while part of the book had changed, and a consumer (alerts, the finder, the planner) would read a changed market as fresh and unchanged. The same applied to the page count: a market that grows from two pages to three leaves pages 1 and 2 untouched when the new order lands at the end.

### Decision
- **The store keeps the `ETag` of every page** of the stored read: `market_data_snapshots.page_etags TEXT[]` (migration `0052_market_data_page_etags.sql`, nullable, no rewrite), in page order; its length is the page count. `etag` (page 1) stays for the monitor and older readers. `NULL` means "stored before this existed".
- **`If-None-Match` is sent on every stored page** (`platform/esi.GetAllPagesPublic` takes the list). A result is `NotModified` only when **all** stored pages answered `304` **and** the page count is proven unchanged: a `304` must repeat `X-Pages` and it must equal the stored count. Only then does the collector touch the snapshot (`confirmed_at`).
- **Anything else is a new observation: the whole market is read again, every page unconditionally**, as one consistent snapshot (same `Last-Modified` and `X-Pages` on every page, as before), and replaces the book. That covers a page that answered `200` (requests stop at the first one; bodies it already returned are reused), a changed page count, a `304` without `X-Pages` (the count is unproven), a stored page without an `ETag`, and a snapshot with no stored page validators (every snapshot written before 0052 is read once in full).
- **A full read that turns out to be the stored book** (same `Last-Modified`, same `ETag` on every page, same page count) confirms like an all-`304` answer and writes no snapshot (`sameBook`). It is the whole market seen unchanged, and it keeps a market fresh on an ESI that does not repeat `X-Pages` on a `304`.
- **Storing a snapshot clears `confirmed_at` unless the observation and every page validator are the same** (the upsert compares `observed_at` and `page_etags`). A changed page never keeps an old confirmation, even if `Last-Modified` did not move.
- **A failed page, a `429`, a protocol error or a partial read is an error before any write**: nothing is confirmed, nothing is stored; the price ages out one limit after the last confirmation, as before.
- The `Expires` of a confirmation is the earliest of the pages' windows, so the next job is never later than any page allows.

### Alternatives
- **Refuse confirmation for any market of more than one page.** Simple, no migration. Rejected: the busiest markets (the ones the finder and alerts care about most) span several pages; they would go stale while ESI says nothing changed, the bug ADR 0048 fixed.
- **Hash the bodies instead of keeping `ETag`s.** Needs every body every time; defeats the conditional request.
- **Keep the page validators in Redis.** Rejected: Redis must be rebuildable from PostgreSQL and a lost key would make every market look unconfirmable.
- **A separate table, one row per page.** More joins on the snapshot reads for no gain: the list is read and written with its snapshot row.
- **Probe page `n+1` to prove the count.** Rejected for now: it depends on ESI's answer for a page out of range, which nothing here measured; `X-Pages` on the `304` or a full read needs no assumption.

### Trade-offs
- A confirmation costs one request per page (1 token each as a `304`) instead of one. A change costs the conditional requests up to the first `200` plus one unconditional read of every page (a `200` costs 2 tokens): up to about `3P` requests on a change instead of `P`, but only when the market did change. A market of one page costs what it cost.
- If ESI does not repeat `X-Pages` on a `304`, every refresh of a quiet market costs the conditional requests plus a full read (about `2P` requests) and is confirmed by `sameBook`, which needs the `Last-Modified` and `ETag`s to be stable for an unchanged book. If `Last-Modified` moves with every read, the book is stored as a new observation each time (correct, costlier). The measurement below decides whether that happens.
- A second column and one more value in the snapshot head read and write. Old rows read as "no validators" and are rewritten once.

### Consequences
- A change on any page, or a change of the page count, shows as a new observation at the next refresh and can never leave a confirmation behind. Tests: `platform/esi` (table and randomised decision test: `NotModified` only when no page changed and the count is proven equal), the collector (`application`), the store (`pgstore`: a changed validator clears the confirmation, the same ones keep it) and `TestAChangeOnPageTwoIsNeverHiddenByAPageOne304` (two pages, real scheduler, PostgreSQL and a fake ESI).
- Parity: the recorded Rust result has neither `page_etags` nor `confirmed_at`. `contracts/parity/normalise.json` lists both as added columns with `any_value` (reviewed here): the `market-alerts` scenario's ESI answers `200` with the same `Last-Modified` and `ETag` every time, which Go now reads as the book seen unchanged.
- Deploying applies migration 0052 (additive). An older image ignores the column; it would again send page 1 only, so roll back the image only together with the risk described above.
- The measurement script checks multi-page markets (below). No live ESI call was made for this change.

### Reconsider when
- The measurement shows that a `304` does not repeat `X-Pages`: decide between the probe and trusting the stored count.
- The measurement shows that `Last-Modified` moves with every unconditional read: `sameBook` then never applies and quiet markets cost a full read per refresh; compare `ETag`s only.
- Markets of many pages make the extra tokens a problem: `market-order` is 12,000 tokens per 15 minutes.
