# ADR 0038: Fill in from EVE (recipes, blueprints, jobs, install cost)

## Status
Proposed, 2026-12-23, for L01. Written without a live owner; the owner can overturn any call. Extends [ADR 0034](0034-industry-plans.md) and uses its "reconsider when" triggers (ESI blueprint and job sync, SDE recipes). Builds on [ADR 0029](0029-credential-retention-and-grants-module.md) (grants and sync sources), [ADR 0033](0033-postgresql-and-checked-sql.md) (PostgreSQL) and [ADR 0008](0008-market-subscription-dedup.md) (shared data collected once). No new infrastructure and no new crate dependency. The number may change at merge; the parallel L02 work also adds an ADR.

## Context
Recipes, ME, TE and fees are typed by hand today. EVE supplies most of them: the SDE has recipes, ESI has a character's blueprints, jobs, skills and standings, and public ESI has system cost indices and adjusted prices. Two things are not available from EVE: a structure's tax, bonuses and rigs for a character, and the game's exact rounding and surcharge, which cannot be checked without a game client. The owner will compare one blueprint with the in-game install dialog; until then every derived figure is unchecked. Design with all alternatives: [L01 design](../superpowers/specs/2026-12-23-l01-fill-in-from-eve-design.md).

## Decision
- **SDE.** `platform-eve` reads the `blueprints` table (manufacturing activity only) beside the existing catalog tables; the release index still requires only the old seven. The industry module stores one snapshot (`industry_sde_recipes`, `industry_sde_recipe_materials`, `industry_sde_state`) and replaces it in one transaction only when the table's version hash changed. A recipe and its release are read from one snapshot. Recipe freshness is the last time a daily check confirmed the stored version (`checked_at`), not the download time. `recipe_version` is `sde:<release id>`; typed recipes keep their own label and stay as overrides.
- **ESI sources.** Two grant sync sources. `industry` (feature `industry`, scopes `esi-characters.read_blueprints.v1` and `esi-industry.read_character_jobs.v1`) writes `industry_character_blueprints` and `industry_character_jobs` per character, each list replaced as a whole, and a source's two lists in one transaction so a failed write keeps both previous lists. A list with unreadable rows is refused (a transient sync error) rather than saved as complete, because a skill ESI left out would read as level zero. `industry_skills` (feature `industry_skills`, scopes `esi-skills.read_skills.v1` and `esi-characters.read_standings.v1`) writes `industry_character_skills` and `industry_character_standings`. Separate features, so consent asks for the least.
- **Public cost data.** A scheduled job (no scope, once for everyone) replaces `industry_cost_indices` and `industry_adjusted_prices` hourly. ESI is never called per user or per plan.
- **Facility profile.** The pilot enters it once per name (`industry_facility_profiles`). No presets.
- **Install cost** is `EIV × (cost_index × (1 − job_cost_bonus) + facility_tax + surcharge)` in exact integers, rounded half up to the ISK hundredth, from inputs only. Any missing input gives `None` and a reason list. `FORMULA_VERSION` is `l01-1`.
- **Label.** Every filled figure carries `FormulaStatus::NotYetChecked` and the text "formula not yet checked in game" unless `INDUSTRY__FORMULA_CHECKED_VERSION` equals `FORMULA_VERSION`.
- **Adoption.** `adopt_blueprint` creates or refreshes an `industry_blueprints` row (new columns `source_character_id`, `source_item_id`) from an observation and the SDE recipe. A blueprint in a live plan is never changed. ADR 0034's plan rules are untouched.
- **Jobs and plans.** Reconciliation is a read (`Running`, `ReadyToDeliver`, `NoJobSeen`). `install_from_job` is an explicit pilot action. A job installs at most one plan (`industry_job_claims`): a claimed job no longer matches another plan, and a failed install gives the claim back. Job time is the recipe time times the requested runs, before reductions. A job observation never changes stock or plan state by itself.
- **Port.** `kernel` gains `IndustryFill` (profile, observations, prefill, adopt, reconcile). `IndustryConsole` is unchanged. No web route or command: that is L02.
- **Configuration.** Off by default: `INDUSTRY__SDE_RECIPES_ENABLED`, `INDUSTRY__COST_DATA_ENABLED`, `INDUSTRY__ESI_SYNC_ENABLED`, `INDUSTRY__SKILLS_ENABLED`, `INDUSTRY__FORMULA_CHECKED_VERSION`. ESI switches need grants.
- **Deletion.** Per-workspace and per-character tables reference `accounts_workspaces` with `ON DELETE CASCADE`; both sources purge a character's rows on disconnect and removal. The SDE and public cost tables are shared reference data with no owner. Migrations `0040`–`0049` are reserved for L01.

## Alternatives
Per call, in the [design](../superpowers/specs/2026-12-23-l01-fill-in-from-eve-design.md): presets and structure discovery for facilities; a hard-coded surcharge; market instead of adjusted prices; one feature for all four scopes; automatic plan state from jobs; folding jobs into plans; a second plan path from observations; auto-adopt; recipes in the binary; SDE download on every catalog run; a "mark as checked" button.

## Trade-offs
- The pilot types the facility profile once. Cheaper than shipping unverifiable presets.
- Replace-whole observations are simple and exact but rewrite a character's rows every sync; row caps bound the cost.
- Until the owner's comparison, material and install-cost figures are labelled, so L04 cannot present them as verified.
- Skill and fee rates are an unverified table in one file; a patch can change them. The label covers it and a version bump re-raises it.

## Consequences
- Migrations `0040`–`0045` (`0044` adds the recipe check time, `0045` the job claims). The checked SQL manifest is updated.
- `platform-eve` gains SDE blueprints and six ESI reads; `industry` depends on `platform-eve` like `finance` does.
- Two ESI sources register only when their switch and grants are on; cleanup stays registered when off.
- [industry](../integrations/industry.md) gains the owner's comparison procedure for ESI-filled plans, marked open.

## Reconsider when
- The owner's comparison passes or fails: record it, fix the formula or set the checked version.
- ESI offers a player-structure tax source: presets or discovery become testable.
- L02 resolves attention items from evidence: revisit automatic job reconciliation.
- Observation size or ESI cost per sync grows: move from replace-whole to incremental.
- The SDE changes the `blueprints` table shape.
