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
| Infrastructure | Migrate SQLite to PostgreSQL with compile-time checked SQLx queries | Repeat the same round trip on PostgreSQL and verify that stock, reservations, obligations and deliveries match the SQLite results. |
| P06 | Planetary Industry | See expiry, bottlenecks and a suggested pickup, not imaginary stock. |
| P07 | Manufacturing | Use blueprints, jobs and recipes to plan runs and reserve real inputs. |
| P08 | Integrated planning | One build goal creates an actionable pickup and a non-duplicated import list. |
| P09 | Personal finance | Separate expected margin from realized results; wallet sync stays optional. |
| P10 | Recommendations | Explain a combined trip or local build, let the pilot edit or dismiss it, never execute it automatically. |

**Before P06**, merge P04 and P05, run the [Release 1 rehearsal](../superpowers/plans/2026-12-17-personal-first.md) on SQLite, then complete the PostgreSQL migration and pass the same rehearsal on PostgreSQL.

After P08 prove the complete production loop. Do not require finance consent to finish any earlier milestone.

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

Start with [P01](../superpowers/plans/2026-12-16-w01-web-foundation.md), not membership. Read the [module specifications](../superpowers/specs/2026-12-17-personal-modules.md) and [delivery gates](../superpowers/plans/2026-12-17-personal-first.md). Browser policy, credential retention, live connections and financial rules still require their own review. No deployment, access requests or ISK spending are authorized by this roadmap.
