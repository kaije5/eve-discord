# EVE Companion · Personal first, corporation second

**Approved direction · 2026-12-17.** This is the build order. It replaces the W sequence in `aaea277`, not the original MVP or Phase 9 monitoring. The P0–P4 sketch is superseded by P01–P10 below. These are plans, not shipped features. See [status](../project-status.md).

## First release: prepare a trip home → Jita → home

A pilot can answer: **What can I take out, what must I bring back, and what have I already promised?** Start with one linked character in a private account workspace. No Discord account, hardcoded pilot, corporation role, guild installation, wallet, live map or second user required. The player performs every in-game action. Web and Discord use the same records.

| Order | Deliverable | Proof for the pilot |
|---|---|---|
| P01 | Personal workspace and dashboard | Sign in on the web with an EVE character; Discord is optional and opens the same workspace. A second account cannot read it ([ADR 0028](../adr/0028-web-first-workspaces-and-eve-sign-in.md)). |
| P02 | Opt-in ESI sync | Enable only a chosen data source. Disconnect it without breaking personal alerts. |
| P03 | Inventory | Locate stock inside containers, mark reserves and explain what is actually available. |
| P04 | Contracts and appraisal | Review item exchanges and courier obligations without treating a contract as a second stock feed. |
| P05 | Logistics | Plan both legs, generate a shopping list, check cargo and reconcile a partial delivery. |
| Infrastructure | Migrate SQLite to PostgreSQL with compile-time checked SQLx queries | Verify restored backups, migrated records and automated stock, reservation, obligation and delivery checks. |
| P06 | Planetary Industry | See expiry, bottlenecks and a suggested pickup, not imaginary stock. |
| P07 | Manufacturing | Use blueprints, jobs and recipes to plan runs and reserve real inputs. |
| P08 | Integrated planning | One build goal creates an actionable pickup and a non-duplicated import list. |
| P09 | Personal finance | Separate expected margin from realized results; wallet sync stays optional. |
| P10 | Recommendations | Explain a combined trip or local build, let the pilot edit or dismiss it, never execute it automatically. |

**Before P06**, complete the [PostgreSQL migration](../superpowers/plans/2026-12-18-postgresql.md). The owner waived the live pilot rehearsal on 2026-12-18. Automated checks and verified backups remain required.

## Production loop and backend migration

**Owner decision, 2026-12-28.** Pause feature delivery after L02. The [Go migration](../superpowers/plans/2026-12-28-go-migration.md) is the next cycle. Continue the [production loop](../superpowers/specs/2026-12-23-production-loop-design.md) on Go after G08. **Update 2026-12-31:** the owner marked G08 completed and continued with L03, with open follow-ups ([project status](../project-status.md#g08-completed-by-owner-decision-2026-12-31)); L03 is built ([status](../project-status.md#l03-build-planner--built-awaiting-owner-review-2026-12-31)); L04 is next. Keep finance consent optional for earlier milestones.

| Order | Delivery | Completion evidence |
|---|---|---|
| L01 → L02 | Fill in from EVE, Today, module pages and grouped settings | Reference behavior frozen at L02 on main. Keep the L01 in-game formula check visible. |
| G00–G04 | Contracts, platform, identity and one complete workflow | Shared interface suites, exact ISK and measured market-alert workflow. |
| G05–G08 | Remaining modules, verification, cutover and retirement | All twelve modules verified, production switched, recovery demonstrated and Rust retired. |
| L03 | Build planner extending P08 | Build two Hulks, compare sourcing choices and confirm one purchase onto a trip without retyping. **Built 2026-12-31**, awaiting owner review: [design](../superpowers/specs/2026-12-31-l03-build-planner-design.md), [ADR 0046](../adr/0046-build-tree-on-the-planning-module.md), [status and limitations](../project-status.md#l03-build-planner--built-awaiting-owner-review-2026-12-31). |
| L04 | Profit finder (absorbs P10) | The list shows which owned blueprints and watchlist items build at a profit, with the figures behind each; "Build this" opens a prefilled planner. **Designed 2027-01-01**; the owner accepted D1 (b), D2 (a), D3 (a) and D4 (a). The backend (T1 to T8) is built and its end-to-end acceptance run (T10) passes; the page (T9) is built too: [design](../superpowers/specs/2027-01-01-l04-profit-finder-design.md), [ADR 0047](../adr/0047-profit-finder.md). |
| L05 | Stockpile targets | A target per item and place shows what is on hand, what is confirmed on the way (open buy orders, running jobs, trip lines) and what is only an estimate (PI, mining), and proposes one replenishment that the pilot accepts, never one per sync. **Designed 2027-01-02**, awaiting the owner's D1 to D5: [design](../superpowers/specs/2027-01-02-l05-stockpile-targets-design.md), [ADR 0049](../adr/0049-stockpile-targets.md) (Proposed). |
| L06 onward | Combined trips, surplus exports and subsequent loop work | L06 as in the production loop design; it keeps combined trips and surplus exports. |

## Second stage: share a request, not the underlying account

First invite another player to an independent private workspace and prove isolation in both directions. Joining a corp never transfers personal assets, grants, snapshots, history or contracts. Retain the [corporation scenarios](corporation-roadmap.md) and [implementation checklist](../superpowers/plans/2026-12-16-wormhole-operations.md) with this mapping:

| Order | Reuse | First shared outcome |
|---|---|---|
| C01 | W02 | Verify membership and scoped roles; revoke access even on old buttons. |
| C02 | W03 + W08 | Publish selected cargo, quantity and agreed endpoints. One authorized hauler claims the task without the owner’s private data. |
| C03 | W04 | Optional Wanderer exit watches after administrator approval on `wanderer.ltd`. Skip if blocked; never block C04–C06. |
| C04 | W05 + W06 | Match local orders; keep funded buyback separate, pay on item-exchange acceptance, never consignment. |
| C05 | W09 + production part of W10 | Coordinate shared stock, manufacturing and voluntarily published PI supply. |
| C06 | W07 + remaining W10 | Review fleet shares, contributions and reconciled corporation finances. |

## Handoff

Start with [G00](../superpowers/plans/2026-12-28-go-migration.md#g00--freeze-l02-and-establish-the-rules). Retain the [module specifications](../superpowers/specs/2026-12-17-personal-modules.md) and [delivery gates](../superpowers/plans/2026-12-17-personal-first.md) as acceptance criteria. No deployment, access requests or ISK spending are authorized by this roadmap.
