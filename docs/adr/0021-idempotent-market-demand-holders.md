# ADR 0021: Idempotent market demand by named holder

## Status
Accepted and implemented in Phase 5 (2026-12-15, migration 0006). Replaces the counting `acquire`/`release` port of [ADR 0020](0020-market-data-module-and-price-rules.md).

## Context
`MarketDemand` counted anonymous callers: each `acquire` raised a counter and each `release` lowered it, each in its own market-data transaction. An alert lives in the alerts module's tables, so creating, pausing, resuming, deleting or completing an alert commits in one transaction and changes demand in another. A crash between the two, or a retried call, either leaks demand (collection never stops) or loses it (an active alert is never collected). A counter cannot tell whether a call already happened, so neither side can repair it. Master prompt section 12 requires collection to stop when the last active alert for a market goes away and to resume when one appears.

## Decision
- Demand is a set of named holders: `market_data_demand_holders (holder, subscription_id)`. `MarketDemand::hold(holder, market)` and `release(holder)` are idempotent; holding another market moves the hold. `replace_holds(prefix, holds)` makes all holders with a key prefix exactly the given set in one transaction. `market_data_subscriptions.demand` stays as the holder count, recomputed in the same transaction as every holder change, and schedules follow it as before.
- Each alert has a random `demand_key`; its holder is `market-alerts:<demand_key>`. An alert holds its market while its status is `active`.
- The alerts module syncs a hold after each status commit: it reads the committed status, applies hold or release, and reads again, repeating if the status changed meanwhile (bounded). Concurrent pause and resume therefore converge on the final status. Creation holds first (which also validates the market) and inserts the alert second; a failed insert releases the hold.
- At every start the composition root runs `DemandSync::reconcile`, which calls `replace_holds("market-alerts:", <active alerts>)`. That removes holds left by a crash before an insert or after a pause, and restores holds lost by a crash before a hold.

## Alternatives
- Keep the counter and record "demand applied" flags on the alert: a crash between the demand commit and the flag commit is still ambiguous.
- One hold per module and market (hold while any alert is active): concurrent create and pause on the same market race between "any active" checks; per-alert holders do not.
- Let the alerts module write market-data tables directly in its own transaction: breaks the module boundary (ADR 0002, ADR 0003).
- A distributed transaction or saga log: unnecessary when every step is idempotent and a full reconcile is cheap.

## Trade-offs
One row per alert in `market_data_demand_holders`, and a start-up reconcile proportional to the number of active alerts. Between a crash and the next start a market may be collected without an alert (harmless cost) or an active alert may wait for collection (it is evaluated as soon as data arrives).

## Consequences
Every demand call is safe to repeat. Migration `0006` adds the holder table and resets the old counter, which no production caller had raised. Future modules pick their own holder prefix and must reconcile it at start.

## Reconsider when
Modules gain a shared transaction boundary, or the number of active alerts makes the start-up reconcile slow.
