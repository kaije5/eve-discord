# L01 · Fill in from EVE · design

**Status:** written 2026-12-23 without a live owner. The production loop [design](2026-12-23-production-loop-design.md) fixes the scope of L01 and leaves a list of questions to this document. Every call below is the author's call, recorded with its alternatives, and is open for the owner to overturn. Decision record: [ADR 0038](../../adr/0038-fill-in-from-eve.md). Plan: [L01 plan](../plans/2026-12-23-l01-fill-in-from-eve.md). A plan for a change, not a shipped feature until the PR merges.

## Intent

Today a pilot types every recipe, blueprint level and fee by hand ([industry](../../integrations/industry.md)). L01 lets EVE and CCP's static data (SDE) fill them in, so that picking a blueprint the pilot owns gives a prefilled plan: ME, TE, runs, materials, install cost, job time. Manual entry stays as an override.

## Goals

- Recipes (manufacturing only) from the SDE, tagged with the SDE release as `recipe_version`.
- Blueprints and live industry jobs per character from ESI, as grant sync sources.
- Install cost from public cost indices and adjusted prices plus a facility profile the pilot enters once.
- Skills and standings per character, optional; whatever they would feed is unknown without them.
- A visible "formula not yet checked in game" label on every material and install-cost figure until the owner's comparison passes, and the written procedure for that comparison.
- Everything off by default, one switch per data source, least-privilege scopes only when the pilot enables a feature.

## Non-goals

- Reactions, invention, research and copying recipes (ADR 0034 still holds).
- A web route, Discord command or page for this data: L02 builds pages. L01 exposes a kernel port.
- Corporation blueprints and jobs (stage C).
- Market prices for profit (L04). L01 uses only CCP's adjusted price, which is the install-cost base, not a market price.
- Structure discovery through ESI (call 1).

## Anti-goals

- A figure from an unchecked formula that looks verified.
- An unknown fee, index, price, skill or time shown or summed as zero.
- A finished-but-undelivered job shown as stock, or a job observation changing stock by itself.
- ESI polled per user for public data.
- A scope requested for a feature the pilot did not enable.

## Constraints

[AGENTS.md](../../../AGENTS.md) and the shared module rules apply. Modules depend on `kernel` and platform crates only. ISK in integer hundredths. PostgreSQL, tables prefixed `industry_`, migrations `0040`–`0049`. Data is stored per character where EVE reports it per character ([PRODUCT.md](../../../PRODUCT.md): several alts). The parallel L02 chat touches the shared files; this change edits them minimally and expects the ADR and migration numbers to be renumbered at merge.

## Calls the production-loop design left to L01

### 1. Which facility data ESI supplies, and what the pilot enters once

ESI supplies, publicly and once for everyone: each system's manufacturing **cost index** (`/industry/systems/`) and each type's **adjusted price** (`/markets/prices/`). It does not give a character a player structure's tax, role bonus or rigs. So the pilot enters a **facility profile** once (name, system, facility tax, job-cost bonus, surcharge, material and time modifiers), read off the in-game install dialog.

- *Chosen: the pilot enters the profile, no built-in presets.* Numbers in a preset (Raitaru, Azbel, NPC station) change with game patches and cannot be checked here. A wrong preset would look authoritative.
- Presets for known structure types. Less typing, but unverifiable constants and drift. Reconsider after the owner's comparison, when a preset can be tested.
- Discover structures with `esi-universe.read_structures.v1`. Extra scope, gives names and systems, still no tax or rigs. Rejected.
- `/industry/facilities/`. Public with a tax field, but not documented to cover player structures. Not used; revisit with presets.

### 2. The install-cost formula, with every game-dependent number an input

`EIV = Σ adjusted_price(material) × base_quantity × runs` (base quantity per run from the SDE; ME is not applied). Then

`install cost = EIV × (cost_index × (1 − job_cost_bonus) + facility_tax + surcharge)`

in exact integer arithmetic (index in parts per billion, the rest in basis points of one percent, rounded half up to the ISK hundredth). The formula is one pure function with `FORMULA_VERSION = "l01-1"`. That the surcharge is a plain addition on EIV and that rounding is half-up are **assumptions** until the owner's comparison; the label says so. If any input is unknown (no index for the system, no adjusted price for one material, no profile) the install cost is `None` with the reasons listed, never a smaller sum.

- *Chosen.* Surcharge and tax are profile fields the pilot copies from the dialog, so a game change needs no code change.
- Hard-code the surcharge. Fewer fields, but a silent wrong figure after a patch.
- Compute from market prices. Wrong: the game uses adjusted prices.

### 3. Skills, standings and fees

Skills (`esi-skills.read_skills.v1`) feed **job time** (Industry 4% and Advanced Industry 3% per level, multiplied with TE and facility time modifiers) and **slots** (1 + Mass Production + Advanced Mass Production). Standings (`esi-characters.read_standings.v1`) plus the Accounting and Broker Relations skills feed **sales tax and broker fee at NPC stations**. These per-level rates live in one module (`industry::rules::fees`) and carry the same label. Player-structure fees are set by the structure's owner, so the NPC formula is never applied to a profile that is not an NPC station. Without synced skills, time, slots, tax and broker fee are `None` with the reason.

- *Chosen: a separate feature `industry_skills`* with its own scopes, so a pilot who wants only blueprints and jobs never grants skills and standings.
- Same feature as blueprints and jobs. One consent, four scopes where two would do.

### 4. Job observation model

`industry_character_jobs`, per character, replaced completely on each successful sync (ESI lists active jobs; a missing job has left the list, it was not "deleted"). Rows keep job id, activity, blueprint item id and type, product type, runs, facility, status, start, end and observation time. **Reconciliation with plans** is a read: a plan whose adopted blueprint (call 5) has a manufacturing job for the same item and run count is `Running` (end time from ESI), `ReadyToDeliver`, or `NoJobSeen`. State changes stay with the pilot: `install_from_job` takes the end time from the observation but is an explicit call. A finished job is never stock; `deliver` stays the only way to record output.

- *Chosen: observe and report, the pilot confirms.* Matches ADR 0034 and the anti-goals.
- Change plan state automatically when a job appears. Faster, but a wrong match (a reused blueprint item, two jobs) would consume reservations. Reconsider in L02, which resolves attention items from evidence.
- Fold jobs into `industry_plans`. ADR 0034 deferred exactly this split; observations are per character, plans per workspace.

### 5. How an owned blueprint becomes a prefilled plan

`industry_character_blueprints` holds what ESI reports (item id, type, location, original or copy, runs, ME, TE). `industry_sde_recipes` holds recipes. `IndustryFill::adopt_blueprint(character, item_id)` creates, or refreshes when it has no live plan, the existing `industry_blueprints` row from both, with `recipe_version = "sde:<release>"`, so plan creation and every P07 rule is unchanged. `prefill` returns a draft: material quantities for the chosen runs (P07's exact rule), install cost, job time, slots, each with its freshness and the label.

- *Chosen: adopt into the existing blueprint table.* One plan path; P08 keeps working.
- A second plan path directly from observations. Rejected: two sources of truth for run limits.
- Adopt every observed blueprint automatically. Rejected: floods the list; the pilot picks.

### 6. SDE blueprints: size and refresh

Only the `blueprints` table, only `activities.manufacturing`: about 5,000 recipes and a few tens of thousands of material rows, stored as one snapshot in one transaction and **only when the table's `version` hash in the release index changes**. A daily job on the maintenance queue checks. `release()` keeps requiring only the existing seven tables, so a release without `blueprints` does not stop the market catalog; recipes then stay at the last snapshot and the draft shows its age.

- *Chosen: version check, no download when unchanged.*
- Download with the catalog each time. The table changes a few times a year.
- Ship recipes in the binary. Stale after every patch.

### 7. Cadence and data size

| Source | Feature | Scopes | Interval | Size |
| --- | --- | --- | --- | --- |
| `industry` (blueprints and jobs) | `industry` | `esi-characters.read_blueprints.v1`, `esi-industry.read_character_jobs.v1` | 30 min (ESI caches 1 h) | blueprints capped at 20,000 and jobs at 5,000 rows per character |
| `industry_skills` (skills, standings) | `industry_skills` | `esi-skills.read_skills.v1`, `esi-characters.read_standings.v1` | 6 h | small |
| cost indices and adjusted prices | none, public | none | 1 h, one run for everyone | about 8,000 systems and 12,000 prices, replaced in one transaction |

### 8. The "checked in game" label

`FORMULA_VERSION` names the formulas. `INDUSTRY__FORMULA_CHECKED_VERSION` is empty by default; the label is dropped only when it equals the code's version. The owner sets it after a passing comparison, and records the comparison in the docs table. A formula change bumps the version, so the label returns by itself.

- *Chosen.* Honest default, no database state, auditable in the deployment.
- A "mark as checked" button. Friendlier, but L01 has no UI and a click is a weak record.

## Switches (all default false)

`INDUSTRY__SDE_RECIPES_ENABLED`, `INDUSTRY__COST_DATA_ENABLED`, `INDUSTRY__ESI_SYNC_ENABLED` (blueprints and jobs, feature `industry`), `INDUSTRY__SKILLS_ENABLED` (feature `industry_skills`), and `INDUSTRY__FORMULA_CHECKED_VERSION`. The two ESI switches need `GRANTS__ENABLED`; every switch needs `INDUSTRY__ENABLED`. Turning a source off stops new consent and runs; stored observations stay until the grant is disconnected, the character removed or the workspace deleted (the finance pattern).

## Proof and the owner's closing check

The pilot's proof is in the [roadmap](../../product/expansion-roadmap.md). The owner's comparison against the in-game install dialog is **still open**; the procedure is in [industry](../../integrations/industry.md#comparing-an-esi-filled-plan-with-the-install-dialog). Until it passes, the label stays.

## Open questions for the owner

1. Do the surcharge term, the cost-index term and half-up rounding match the install dialog? (the comparison)
2. Are the skill and fee rates in `rules::fees` right for the current game version?
3. Accept "no structure presets" (call 1), or add presets after the comparison?
4. Is 30 minutes right for blueprints and jobs, or should jobs poll faster?
