# Personal modules · implementation specifications

Proposed design for the [approved sequence](../../product/expansion-roadmap.md). Names below are proposed service boundaries, not claims about existing code. Read the [delivery plan](../plans/2026-12-17-personal-first.md) for test order. No corporation dependency.

## Shared rules

- Keep one Rust deployment, SQLite records, rebuildable Redis, durable scheduler and transactional outbox. Communicate via kernel ports and events, never module imports. Use the same authorization checks for web, Discord, workers, exports and notifications. No network I/O in database transactions.
- Private objects carry workspace ID, source character where relevant, stable ID, version, timestamps and provenance. Distinguish owner from custodian. Recheck owner and expected version on writes; persist the idempotency key and result. Invalidate queued messages on loss of access. Never put cargo, tokens or routes in logs or metric labels.
- Every source exposes last complete sync, observation time, next eligible refresh and error state. Manual entries and corrections retain author and timestamp. Never overwrite telemetry with a correction or count the same quantity twice. Unknown, stale, unavailable and zero are different states.
- Store ISK in integer hundredths; use checked quantities, explicit units and documented rounding. Keep quote source, market time and assumptions. All proposed actions need confirmation; flight, contracts, payments, market orders, extraction and job installation remain in-game.

## P01 · Personal account

Extend `modules/accounts` and the [web entry plan](../plans/2026-12-16-w01-web-foundation.md). Resolve a private workspace from immutable Discord ID, not display name, guild or browser input. Create once on first use; do not duplicate existing accounts or move alerts to a different owner. Validate character linkage on every selection. Start with one pilot but carry character identity through every sync. A private dashboard shows connection, character, alerts and preferences. Bot-only operation remains supported. Signing out of the web does not unlink EVE.

## P02 · Grants and synchronization

The MVP discards credentials. Before retaining any, approve a follow-up to [ADR 0012](../../adr/0012-oauth-credential-retention.md) with scoped consent, key rotation, revocation and purge tests. A grant belongs to one workspace and verified character. Check returned subject and scopes; never silently switch pilots or reuse another tool’s token. Keep identity-only login available. Request permissions only for enabled modules; show the actual effective set. If modules share a grant, stop disabled jobs immediately and require narrower reauthorization before continuing where necessary.

| Feature | Personal scope | Data read / fallback |
|---|---|---|
| P03 assets | `esi-assets.read_assets.v1` | Character assets; allow manual entries. |
| Optional location labels | `esi-universe.read_structures.v1` | Accessible structures only; preserve ID and private alias if denied. |
| P04 contracts | `esi-contracts.read_character_contracts.v1` | Character contracts and permitted item details; allow a manual obligation. |
| P06 PI | `esi-planets.manage_planets.v1` | GET colonies and layouts only, despite scope name; manual pickup reminders otherwise. |
| P07 blueprints | `esi-characters.read_blueprints.v1` | Blueprint holdings; allow entered blueprint parameters. |
| P07 jobs | `esi-industry.read_character_jobs.v1` | Job observations independently of blueprint access. |
| P09 finance | `esi-wallet.read_character_wallet.v1` | Optional transactions and journal; manual receipts otherwise. |

Encrypt retained tokens with authenticated encryption and an external key. Serialize refresh per character, fence stale jobs by grant generation, honor ESI cache headers, compatibility date and rate limits. Stage paged results, validate completeness and replace the active generation atomically. Preserve the last complete generation with a warning on failure. Disconnect stops work and removes credentials; expire imported data under a reviewed retention policy. Account deletion must run each module’s idempotent [eraser](../../adr/0025-account-deletion-across-modules.md). Prevent late sync results from restoring deleted data.

## P03 · Inventory and reservations

`inventory` owns snapshots, private location aliases, stock floors, reservations and movement evidence. Resolve nested parent item IDs to a root with cycle/orphan detection. Separate fitted items, hold contents, packaged items and non-transferable or unresolved stock. Group eligible quantities by owner, location and type. Show price freshness and previous complete snapshot changes.

Available stock is eligible confirmed on-hand stock less active allocations still represented there and protected stock floors, never less than zero. Surface deficits separately. Expected production, purchases in review and in-transit cargo are not available. Allocate atomically; release or consume once. If a later observation no longer includes reserved goods, reconcile rather than deducting them again. A split stack or ambiguous manual match requires review. Only this module decides whether a unit is available.

## P04 · Contracts and appraisal

`contracts` links character, contract ID and item evidence. Separate issuer, assignee, acceptor and direction. Track status, deadlines, offered versus requested items, ISK direction, endpoints, volume, reward and collateral. Do not equate collateral with purchase cost or profit. Show an unresolved state where details are unavailable. A courier package is an obligation with volume, not freely usable contents. Never infer ownership from a visible contract. Exclude corp obligations from personal inventory.

Appraise item exchanges using exact types, station-specific bids for liquidation and asks for replacement. Respect quantity, minimum volume, coverage and age; label partial quotes, unknown items and unpriced blueprint variants. Do not retrofit single-unit alert prices as executable order depth. Keep estimates separate from confirmed payment. A private reminder is unique per contract, deadline and threshold. A settled contract triggers reconciliation, not automatic stock creation or payment.

## P05 · Round-trip logistics

`logistics` owns trips, legs, demand lines and manifests. Each line references its source requirement, actual pickup, destination, type or sealed package, quantity, compatible hold, loaded volume and optional value limit. Pull free stock through inventory ports. Let the pilot set usable fitted capacity and a manual exit; distinguish gate jumps from wormhole crossings. Reject incompatible holds, indivisible packages that do not fit and unknown volumes for a confirmed load. Offer extra trips instead. Never assume a gas hold accepts Plastic Wrap.

Allow draft → allocated → partially picked up → in transit → partially delivered → reconciled. Record exceptions and custody after loss or cancellation; never silently release picked-up goods. Delivery is not sale. Manual confirmation and refreshed assets must converge on one movement. The web shows both legs and copyable shopping rows grouped by type; Discord shows outstanding items and version-checked private actions. Preserve per-demand attribution behind combined lines.

## P06 · Planetary Industry

`colonies` records observed pins, routes, schematics, links, extractor expiry and layout timestamp. Model routed inputs and outputs per cycle with versioned static data. Distinguish throughput from raw transfer quantities. Flag missing inputs, capacity uncertainty and stale layouts. Label assumed uptime, extraction, storage and tax; never report simulated storage as observed. Schedule reminders keyed by colony, extractor and expiry; restarting invalidates old reminders. A proposed pickup becomes usable only through reconciled collection. A design simulator is optional later, never a colony editor.

## P07 · Manufacturing

`industry` owns versioned build plans and job observations. Distinguish originals from copies, remaining runs, ME/TE, recipe version, facility modifiers, installation costs and time assumptions. Validate per-job rounding and run limits against in-game previews before recommending quantities. Compare buy versus build using the same market context and include opportunity cost of owned inputs. Unknown fees remain unknown. Reserve real inputs through inventory, route missing quantities to planning and reconcile installed jobs against previous allocations. Ready for delivery is not delivered output. Treat reactions, invention and research as separate later recipes, not ordinary manufacturing defaults.

## P08 · Production planner

*Built in PR #43; extended by L03, built 2026-12-31: the build tree, build against buy, hub prices and the accept onto a trip ([design](2026-12-31-l03-build-planner-design.md), [ADR 0046](../../adr/0046-build-tree-on-the-planning-module.md), [limitations](../../project-status.md#l03-build-planner--built-awaiting-owner-review-2026-12-31)).*

`planning` links a build goal to reservations, locally expected pickups and outstanding imports. Assign each requirement a stable source line and revision. Show **needed now**, **expected locally** and **still to buy** separately. Let the pilot choose whether to wait for a forecast; never mark forecast goods as owned. Supersede obsolete suggestions when a job changes; do not cancel a committed trip or purchase automatically. Detect recipe cycles. Replaying a sync must not create another pickup or shopping line. Show daily exceptions on web and private reminders in Discord.

## P09 · Financial review

`finance` links receipts to movements and sales. Import only with separate consent. Deduplicate by owner and source record; correlate journal and transaction views rather than summing both. Preserve partial sales, fees, taxes and acquisition basis. Separate transfers, unsold inventory and estimated margins from realized proceeds. Let the pilot classify uncertain activities, including gas, PI, manufacturing, ratting and hauling. If basis or coverage is missing, show an unresolved balance instead of invented profit.

## P10 · Recommendations

*Absorbed into L04 (explain, accept as a draft, dismiss until the evidence changes, suppress stale advice; for builds) and L06 (combined trips and surplus exports). L04 is built on the backend and proved end to end (T10), its page (T9) is a separate task: [design](2027-01-01-l04-profit-finder-design.md), [ADR 0047](../../adr/0047-profit-finder.md).*

Rank optional combined trips, local production and surplus exports by stated objective, capacity, value exposure, due dates and data quality. Show inputs, alternatives, constraints and why a recommendation changed. Suppress stale or infeasible advice. Accepting a suggestion creates a reviewable draft, never an EVE action. Dismissal survives refresh until relevant evidence changes. No public notifications, unattended trading or automatic sharing.
