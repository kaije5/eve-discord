# Companion expansion: detailed design for review

**Proposed, 2026-12-16.** Only the [roadmap](../../product/expansion-roadmap.md) and [ADR 0027](../../adr/0027-companion-web-and-discord.md) record approved direction. This document describes intended behavior, not current APIs. Resolve the review questions below before treating defaults as binding.

This draft covers accounts, roles and financial workflows, not the entire roadmap. For W03–W05 and the links between stages see the [delivery backlog](../plans/2026-12-16-wormhole-operations.md). Own-record privacy applies to private transactions; an approved listing or task deliberately exposes only its shared fields to its authorized audience.

Use the [personal specifications](2026-12-17-personal-modules.md) for P01–P10. Only the personal account flow here is needed at P01. Organization routes, membership and funded purchase workflows are stage two. P04 appraisal does not reserve corporation funds.

## First slice: web account and Discord handoff (P01, formerly W01)

Serve `/app/` and `/api/v1/` from one HTTPS origin. Keep the existing EVE callback distinct; never apply SPA fallback to API, callback, metrics or unknown asset routes. Public routing must not expose internal listeners. A disabled web feature should leave the personal bot usable. Ship versioned assets; do not cache authenticated HTML or JSON. No third-party analytics on account pages.

1. `/eve-dashboard` returns an ephemeral link to `/app/`. Direct browser entry works too. Links contain no tokens. Preserve `/eve-login` for EVE linking. Resolve the browser account independently even if a link was forwarded.
2. Start Discord OAuth authorization code flow with `identify` only. Bind one-time expiring random state to the initiating browser; allow only validated relative return destinations. On callback consume state once, exchange server-side, fetch immutable Discord ID, discard provider credentials. Never merge by display name. One ID resolves to the same account as the bot. Show an unlinked state for a new identity; no guild or EVE scope required.
3. Rotate an opaque session cookie on authentication (`Secure`, `HttpOnly`, `SameSite=Lax`, host-only, path `/`). Store only a digest, actor and expiry server-side. Proposed: Redis TTL, 12-hour absolute lifetime, no sliding renewal. Lost session state means reauthentication; deny protected operations on store failure. Bind mutations to CSRF token and origin. Revoke sessions on account deletion; browser logout is not EVE unlink. Keep provider codes, cookies and tokens out of URLs after callback, logs and errors.
4. First page: account identity, linked/unlinked state, sign out, open Discord instructions. W01b adds characters, alerts and notification settings. Use a single-column mobile layout; desktop gets a persistent sidebar and wider tables. Show empty, loading, stale, permission-denied and retry states distinctly. Every action must work with a keyboard. Discord DMs are optional; the dashboard remains usable when delivery is blocked.

### Proposed interface contract

| Intent | Discord | Browser | Service rule |
|---|---|---|---|
| Account | `/eve-profile`, `/eve-dashboard` | `GET /api/v1/me` | Actor comes from verified session/interaction only. |
| Sign out of browser | No implicit bot change | `POST /api/v1/session/logout` | Revoke session and clear cookie. |
| Price inventory | `/buyback quote` modal | `/app/sell` → `POST /api/v1/orgs/{org}/appraisals` | Nonbinding; no capital reserved. |
| Request offer | Confirm button | `POST …/offers` | Same appraisal ID and idempotency key return one offer. |
| Track | `/buyback status` | `/app/requests/{id}` | Owner or authorized buyer, same organization. |
| Review | Private operator link | `/app/operations/contracts/{id}` | Record evidence only; never imply in-game acceptance from a button. |
| Move inventory | `/haul jobs`, `/haul claim` | `/app/shipments/{id}` | Recheck role and version; one claim wins. |

Use IDs as strings in JSON, money as integer hundredths encoded as strings, UTC timestamps and explicit currency/volume units. Responses include record ID, version and state. Return a stable reason code for stale versions, insufficient funds or market data; avoid leaking object existence across organizations. A duplicate key with different intent is a conflict. Persist domain transitions and outbox events atomically; notification delivery cannot advance state.

## Membership and authority (W02)

Model organization, approved corporation IDs, guild binding, home structure IDs, purchasing character, membership and role grants separately. Personal users remain outside this boundary. Proposed pilot: one organization, one allowed corporation, one guild, one structure, one personal buyer. Store organization ID on every business record and use scoped lookups and unique keys. Guild roles may nominate roles, not bypass authorization. Resolve active linked character and current corporation on enrollment; refresh before privileged writes if stale. Deny new operations on unavailable/stale evidence; route open obligations to review rather than deleting them on membership loss.

- Member: submit as a verified character; see own records only.
- Buyer: review offers and contracts; no arbitrary role grants.
- Hauler: see available sanitized jobs and assigned manifests only.
- Accountant: reconcile fund and sales; no implicit dispatch authority.
- Director: configure policies, locations and roles; log changes. No role grants private ESI scopes by itself.

## Appraisal and buyback (W06)

Parse clipboard rows, resolve exact catalog IDs, combine duplicates safely, show unknown, unsupported and ambiguous rows. Never silently omit value. Require confirmation of the accepted lines. Extend SDE import with unit volume. Distinguish raw and compressed types and prices; do not assume conversion. Reuse shared market demand with a separate holder prefix and retain depth before `LocationBest` reduction. Keep single-unit alert semantics unchanged.

For each type, take one complete fresh snapshot of Jita 4-4 station bids, ordered by price descending then order ID. Consume eligible remaining volume, respecting minimum quantities. For the pilot exclude ranged orders originating elsewhere; label the result station-only. Unverified minimum-volume edge cases, incomplete pages, insufficient depth or stale data block a firm offer. Show coverage and reason, never extrapolate the top bid. Snapshot the input lines, fills, market time, rate in basis points, policy version, character and location. Proposed rounding: floor each type subtotal to hundredths of ISK after applying its rate, then sum. Display gross, offer and estimated net margin separately. Expected taxes are not an extra miner deduction on a gross-buy policy. A market snapshot is not a guaranteed sale.

**Money and expiry:** available = confirmed liquid fund balance − protected reserve − active commitments. Purchased inventory is not cash; debit balance and release the corresponding commitment together on acceptance. Never subtract inventory cost twice. Only confirmed proceeds replenish cash. The fund is a budget, not an EVE wallet lock. Pause on discrepancies. A single SQLite transaction checks policy, headroom, idempotency and concurrent reservations before issuing an offer. No external calls inside it.

| State | Evidence and transition | Funds |
|---|---|---|
| Estimate | Member asks for current valuation | None |
| Reserved | Explicit request succeeds; show exact terms, deadline and unique reference | Held |
| Submitted / review | Miner reports creation or operator detects a contract | Held |
| Expiry or mismatch review | Deadline reached, stale ESI, cancellation claim or conflicting fields | Held until checked |
| Closed unfilled | Operator verifies no outstanding or accepted obligation; expired references cannot be accepted later | Release once |
| Purchased | Verified accepted item exchange with correct buyer and terms | Debit once, release hold, create purchase record |

A quote timeout is not proof of contract cancellation. In the manual pilot, use a review queue rather than automatic release. Enforce unique contract IDs and a single purchase per offer. A discrepancy after actual acceptance goes to reconciliation, never a silent rollback. A pause prevents new offers, not settlement of existing ones.

Generate private item exchange instructions with seller, buyer, structure, exact item multiset, ISK the seller receives, reference and deadline. Check type, availability, issuer, assignee, actual acceptor when finished, location, price direction, quantities, unexpected requested items, status and reference. No payments outside that exchange. W06b records operator, evidence, contract ID and timestamp manually. W06c uses buyer-only `esi-contracts.read_character_contracts.v1` with paged lists and item reads. Revisit ADR 0012 before storing tokens. Scope denial or an empty/stale page is not evidence that a contract never existed. No miner wallet access.

## After purchase (W06, W08–W10)

Track immutable purchase provenance and quantity movements, not future miner claims. Backfill accepted manual purchases idempotently and require physical stock reconciliation before dispatch. Reserve lot quantities and ship capacity together, check hold class and value cap, and prevent overassignment. Separate claim, pickup, transit, delivery, loss review and sale. Delivery never implies sale. Hauler compensation is an operating expense. Reconcile sale quantity, fees, taxes, cost basis and net proceeds; unmatched transactions need review. Separate import budgets from buyback commitments. Restrict addresses, routes, amounts and parties to authorized viewers. Define financial retention and anonymization against ADR 0025 before taking binding offers.

## Owner review sequence

1. Web entry: direct Discord sign-in plus `/eve-dashboard`, or require prior bot enrollment? Proposed: both entry points, no guild requirement for personal use.
2. Pilot custody: personal buyer and internal budget, or corporation contracts and a wallet division? Proposed: one named personal buyer first; this changes access and evidence requirements.
3. Enrollment: one verified in-corp character or explicit exceptions for alts? Proposed: require the issuing character itself to be in-corp initially.
4. Economics before W06b: determine eligible types, rates, minimum margin, fund, reserve, caps, deadlines and who may resolve exceptions. No financial defaults until explicitly configured.