# ADR 0034: Manufacturing plans and job state

## Status
Accepted, 2026-12-22, for P07. Builds on [ADR 0030](0030-inventory-and-reservations.md) (reservations), [ADR 0025](0025-account-deletion-across-modules.md) (deletion) and [ADR 0033](0033-postgresql-and-checked-sql.md) (PostgreSQL). No new infrastructure and no new crate dependency.

## Context
A pilot who builds items needs to know exactly how many materials a job takes, whether the stock for it is really free, and what is the state of a job once it is installed. Three things go wrong in practice: the game rounds material quantities per job, so splitting a job changes the total; a blueprint copy has a limited run count and one blueprint can only be in one job; and a job that has finished is not output until it is delivered. A planning tool that guessed any of these would promise stock that is not there.

## Decision
- A new module `modules/industry` depends on `kernel` and platform crates only. `kernel` carries the port `IndustryConsole` and its types. Stock is reached only through `InventoryReservations`.
- **One plan row is one manufacturing job.** States are `pending` (reservations being taken, never shown), `reserved`, `installed`, `delivered`, `cancelled`. The pilot sees `Finished` (installed and the end time has passed) as a separate status from `Delivered`: `delivered_output` is set only by `deliver`, which is refused before the end time and above `runs × products per run`.
- **Material need per recipe line** is `max(runs, ceil(round2(base × runs × (1 − ME) × Π(1 − modifier))))`, computed in exact integer arithmetic with ME and every facility or rig reduction in basis points. Reductions multiply, they are not added. `round2` rounds half up to two decimals before the ceiling. The game computes this in floating point; the two-decimal step is an **assumption** taken from how the client avoids float noise, and the preview procedure in [industry](../integrations/industry.md) is how it is checked. A mismatch is a bug to fix in the rule, never a reason to trust our number over the game's.
- **Run limits.** An original takes 1 to 1,000,000 runs per job. A copy takes at most its remaining runs. A blueprint is in at most one live plan (`pending`, `reserved` or `installed`), enforced by a partial unique index and by the blueprint row lock taken in the transaction that inserts the plan. The blueprint stays tied to a job until the output is delivered, as in the game. Installing subtracts a copy's runs in the same transaction as the state change, so a repeat cannot subtract twice.
- **Reservation protocol.** Creating a plan first reads availability of every input and returns all shortfalls without reserving anything. Otherwise it inserts the plan as `pending`, reserves each input with the deterministic key `industry:<plan>:<type>`, then marks the plan `reserved` with the reservation ids. A lost race for the last units releases what was taken and reports the shortfall. The database state is the decision: `install` and `cancel` change the plan first and then tell inventory (consume or release, both idempotent). A failed call leaves an input `settled = 0`; `recover` (run at startup) repeats it, for installed, delivered and cancelled plans, in batches until none are left. A `pending` plan older than ten minutes is an abandoned creation: `recover` asks for each key again, releases what comes back and removes the plan. When a reservation request fails in a way that may have committed (any error except insufficient, disabled, invalid or conflict), creation keeps the plan `pending` so `recover` can find the key. An input above 2,147,483,647 units, which inventory always rejects, is refused before the plan is saved.
- **Freezing.** `INDUSTRY__PLANS_ENABLED=false` refuses only new plans. Install, deliver, cancel, recover and reads keep working, and nothing reserved or installed is released. This is separate from inventory's own `RESERVATIONS_ENABLED`.
- **Fees stay unknown.** `install_fee` is nullable integer hundredths. `None` is shown as unknown and is never summed as zero.
- **Entries are manual in this change.** Blueprints and recipes are typed in with a `recipe_version` label. ESI blueprint and job sync (`esi-characters.read_blueprints.v1`, `esi-industry.read_character_jobs.v1`) and the SDE recipe import are not built; no scope is requested.
- **Ownership root and deletion.** Every table references `accounts_workspaces` with `ON DELETE CASCADE`. The module implements `WorkspaceDataEraser` and `CharacterRemovalListener`: removing a character cancels its not-yet-installed plans (inventory already dropped the reservations) and clears blueprint owner links; installed jobs stay. Both run with industry switched off.
- Off by default (`EVE_COMPANION__INDUSTRY__ENABLED=false`), requires inventory. Tables `industry_blueprints`, `industry_recipe_materials`, `industry_plans`, `industry_plan_inputs` come from migration `0010` (range 0010 to 0019 reserved for this module).

## Alternatives
- **Separate plan and job-observation tables now.** Matches the shape of ESI job data, but doubles the state machine before any job sync exists. Deferred until jobs are observed.
- **Floating-point arithmetic like the client.** Matches the game bit for bit if the formula is right, but one run of noise can move a result across an integer and nothing in the tests would show it. Rejected; exact arithmetic plus an explicit two-decimal step makes the assumption visible and testable.
- **Consume reservations first, then record the install.** A crash in between leaves a consumed reservation with a plan still `reserved` that can be cancelled and released with `WrongState`. Rejected; the stored decision goes first.
- **Reserve in one inventory call for all inputs.** The port reserves one group per call by design ([ADR 0030](0030-inventory-and-reservations.md)); rolled back by release on failure instead.
- **Buy-versus-build now.** Needs a market context and opportunity cost of owned inputs; deferred to P08/P10 with the same market inputs.

## Trade-offs
- Typing in recipes is error-prone. The preview comparison exists for that: it names each line that differs from the install dialog.
- Splitting a build into several jobs can need more material; the plan shows the quantity of the job as entered, it does not suggest a split.
- A crash between reserving and `mark_reserved` holds stock for up to ten minutes plus the next `recover` run (startup only for now).
- `committed_runs` counts a live plan's whole run count until delivery, although an installed copy has already lost those runs; a new plan is refused anyway because the blueprint is tied to the job.

## Consequences
- Migration `0010_industry.sql`; configuration keys `INDUSTRY__ENABLED` and `INDUSTRY__PLANS_ENABLED`.
- `kernel` gains `IndustryConsole` and its types. `AccountsService` is untouched: web routes and a Discord command are a follow-up that calls the port.
- Later modules (P08 planning) read plans through the port and must not reserve stock for the same inputs a second time.

## Reconsider when
- ESI job and blueprint sync lands: observations then need their own table and reconciliation against plans. (Done in [ADR 0038](0038-fill-in-from-eve.md).)
- A preview shows that the two-decimal rounding assumption is wrong for some quantities.
- Recipes come from the SDE import: `recipe_version` then names the SDE build and manual entry becomes an override. (Done in [ADR 0038](0038-fill-in-from-eve.md).)
- `recover` needs to run on a schedule rather than at startup.
