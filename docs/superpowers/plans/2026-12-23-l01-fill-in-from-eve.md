# L01 Fill in from EVE Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Fill recipes, blueprints, jobs, install cost, job time and slots from the SDE and ESI, per character, off by default, with every figure labelled "formula not yet checked in game" until the owner's comparison passes.

**Architecture:** `platform-eve` reads the SDE `blueprints` table and six ESI endpoints. `modules/industry` stores a shared SDE recipe snapshot and public cost data, per-character observations, a facility profile, and exposes the kernel port `IndustryFill` (prefill, adopt, reconcile). Two grant sync sources (`industry`, `industry_skills`) and two scheduled jobs (recipe check, cost refresh) feed it. Pure rules hold all formulas.

**Tech Stack:** Rust, SQLx PostgreSQL, wiremock, proptest, the existing grants/sync-source and job-schedule machinery.

**Spec:** [L01 design](../specs/2026-12-23-l01-fill-in-from-eve-design.md) · [ADR 0038](../../adr/0038-fill-in-from-eve.md) · parent [production loop design](../specs/2026-12-23-production-loop-design.md)

## Global Constraints

- Modules depend on `kernel` and platform crates only; `industry` may use `platform-eve` (as `finance` does).
- ISK in integer hundredths; unknown is `None`, never zero; stale, unknown, unavailable and zero are distinct.
- Migrations `0040`–`0049` only, in `migrations/postgres/`, tables prefixed `industry_`; never edit an applied migration.
- Off by default behind config; scopes requested only when the feature is enabled and consented.
- Secrets never logged; tokens only inside `SecretString`.
- No `unwrap`/`expect` in production paths. Typed errors with `thiserror`.
- Public ESI data is fetched once for everyone, never per user or plan.
- Touch shared files (`wiring.rs`, `config`, docs index, `project-status.md`, `sql/checked-queries.json`) minimally; the parallel L02 work will conflict there.
- Checks: `cargo fmt --all -- --check`, `cargo clippy --workspace --all-targets --all-features -- -D warnings`, `scripts/test-integration.sh`, `bash scripts/check-docs.sh`. Record only checks that ran.

## Review Focus

1. A character with 20,000+ blueprints or an ESI page set that changes mid-read: refused or capped, previous data kept (Task 5, 2).
2. A cost index missing for the profile's system, or one material without an adjusted price: install cost `None` with the reason, never a partial sum (Task 3).
3. A blueprint already in a live plan when it is re-adopted after ME research: row unchanged, plan untouched (Task 6).
4. Two jobs for one blueprint item, or a job with another run count: not matched as the plan's job (Task 6).
5. A sync that fails halfway: earlier observations stay, nothing half-replaced (Task 5).

---

### Task 1: SDE blueprints in `platform-eve`

**Files:** Modify `crates/platform-eve/src/sde.rs`, `crates/platform-eve/src/lib.rs`.

**Interfaces:**
- Produces: `SdeRecipe { blueprint_type_id: TypeId, product_type_id: TypeId, product_per_run: u64, time_seconds: u64, materials: Vec<(TypeId, u64)> }`, `SdeBlueprints { release_id: String, table_version: String, recipes: Vec<SdeRecipe>, skipped: usize }`, `SdeClient::blueprints_version(&self) -> Result<Option<(String /*release*/, String /*table version*/)>, SdeError>`, `SdeClient::fetch_blueprints(&self) -> Result<SdeBlueprints, SdeError>`.

- [ ] **Step 1: Failing tests** (wiremock, same helpers as the catalog tests): `blueprints_keep_only_manufacturing` (a row with only `reaction` activity is skipped and counted; a manufacturing row with two materials and one product converts exactly), `index_without_blueprints_still_reads_the_catalog` (`release()` succeeds, `blueprints_version` returns `None`), `blueprints_on_another_host_are_refused`, `blueprints_row_with_zero_quantity_is_skipped`.
- [ ] **Step 2: Run** `cargo test -p platform-eve sde::` → FAIL (methods missing).
- [ ] **Step 3: Implement** the two methods; `blueprints_version` reads the index (`RawIndex`) and returns the `blueprints` table version only if its URL is same-origin; `fetch_blueprints` reuses the existing `get`/line parser. Raw row: `blueprintTypeID`, `activities.manufacturing.{time, materials[{typeID, quantity}], products[{typeID, quantity}]}`. Exactly one product per recipe; more or none → skipped. Do not add `blueprints` to `TABLES`.
- [ ] **Step 4: Run** the same command → PASS. Export new types in `lib.rs`.
- [ ] **Step 5: Commit** `feat(platform-eve): read SDE manufacturing blueprints`.

### Task 2: ESI reads in `platform-eve`

**Files:** Create `crates/platform-eve/src/esi/{blueprints,industry_jobs,skills,standings,industry_public}.rs`; modify `esi/mod.rs`, `lib.rs`.

**Interfaces (produces, all on `EsiClient`):**
- `character_blueprints(character, token) -> Result<BlueprintsFetch, EsiError>`; `EsiBlueprint { item_id: u64, type_id: TypeId, location_id: u64, location_flag: String, quantity: i64, runs: i64, me: u8, te: u8 }`; `BlueprintsFetch { blueprints, observed_at, expires, skipped_invalid }`. Paged like assets (one `Last-Modified`, one `X-Pages`, max 500 pages).
- `character_industry_jobs(character, token) -> Result<JobsFetch, EsiError>`; `EsiJob { job_id: u64, activity_id: u32, blueprint_id: u64, blueprint_type_id: TypeId, product_type_id: Option<TypeId>, runs: u64, facility_id: u64, status: String, start_date: UnixMillis, end_date: UnixMillis }`.
- `character_skills(character, token) -> SkillsFetch { skills: Vec<(u32 /*skill type*/, u8 /*active level*/)>, ... }`, `character_standings(character, token) -> StandingsFetch { standings: Vec<EsiStanding { from_id: u64, from_type: String, standing_milli: i32 }> }` (standing × 1000, rounded).
- `industry_systems() -> Result<SystemsFetch, EsiError>` with `EsiCostIndex { system_id: u32, manufacturing_ppb: Option<u64> }` (only systems with a manufacturing index; `cost_index` float → parts per billion, rounded, finite and 0–1 else skipped); `market_prices() -> Result<PricesFetch, EsiError>` with `EsiPrice { type_id: TypeId, adjusted_hundredths: Option<u64> }` (a missing `adjusted_price` stays `None`, not zero).

- [ ] **Step 1: Failing tests** per endpoint with wiremock: happy path with exact converted values; bearer sent and not in `Debug`; second page with a different `Last-Modified` → `EsiError::Inconsistent`; malformed row counted in `skipped_invalid`; `adjusted_price` absent stays `None`; cost index `NaN`/negative skipped.
- [ ] **Step 2: Run** `cargo test -p platform-eve esi::` → FAIL.
- [ ] **Step 3: Implement** following `assets.rs`: authenticated ones use `get_authed` with their own rate group names (`character-blueprints`, `character-industry-jobs`, `character-skills`, `character-standings`); public ones use `get` with groups `industry-systems`, `market-prices`. Industry jobs sends `include_completed=false`.
- [ ] **Step 4: Run** → PASS. **Step 5: Commit** `feat(platform-eve): ESI blueprints, jobs, skills, standings, cost indices, prices`.

### Task 3: Pure rules and kernel types

**Files:** Create `modules/industry/src/rules/` split (`rules.rs` becomes `rules/mod.rs` re-exporting existing items) with `cost.rs`, `fees.rs`, `time.rs`; create `crates/kernel/src/industry_fill.rs`; modify `crates/kernel/src/lib.rs`.

**Interfaces (produces):**
- `kernel`: `FORMULA_VERSION: &str = "l01-1"`, `FORMULA_UNCHECKED_LABEL: &str = "formula not yet checked in game"`, `enum FormulaStatus { NotYetChecked, Checked }`, `FacilityProfile { name, system_id: u32, facility_tax_bp: u32, job_cost_bonus_bp: u32, surcharge_bp: u32, material_modifiers_bp: Vec<u32>, time_modifiers_bp: Vec<u32>, is_npc_station: bool }`, `enum Unknown { NoCostIndex, NoAdjustedPrice(TypeId), NoFacilityProfile, NoSkills, NoStandings, NoRecipe, NoBlueprint }`, `Known<T> = Result<T, Vec<Unknown>>` (alias used by drafts).
- `industry::rules::cost`: `eiv(materials: &[(u64 /*base*/, Option<u64> /*adjusted hundredths*/)], runs: u64) -> Result<u128, Vec<usize>>` (Err lists indexes without price); `install_cost(eiv: u128, cost_index_ppb: u64, p: &CostInputs) -> Result<u64, CostError>` where the formula is the design's, exact `u128` integer math, half-up to hundredths, overflow → `CostError::TooLarge`.
- `industry::rules::time::job_seconds(base: u64, te_level: u8, facility_bp: &[u32], industry: u8, advanced_industry: u8) -> u64` multiplying each factor (TE 2% per level, skills 4% and 3% per level), half-up; `slots(mass: u8, advanced_mass: u8) -> u32 = 1 + sum`.
- `industry::rules::fees`: `sales_tax_bp(accounting: u8) -> u32`, `broker_fee_bp(broker_relations: u8, faction_standing_milli: i32, corp_standing_milli: i32) -> u32` (floor 100 bp); constants documented as unverified.

- [ ] **Step 1: Failing tests:** `install_cost_matches_hand_value` (EIV 1_000_000_00 hundredths, index 40_000_000 ppb, bonus 300 bp, tax 250 bp, surcharge 400 bp → compute by hand in the test comment), `zero_inputs_cost_zero_only_when_all_known`, `missing_adjusted_price_names_the_material`, `overflow_is_error`, proptest `cost_is_monotonic_in_eiv`, `time_never_below_one_second_and_never_above_base`, `broker_fee_never_below_floor`, `slots_is_one_plus_levels`.
- [ ] **Step 2: Run** `cargo test -p industry rules::` → FAIL. **Step 3: Implement.** **Step 4: Run** → PASS.
- [ ] **Step 5: Commit** `feat(industry): install cost, job time and fee rules`.

### Task 4: Migrations and reference-data store

**Files:** Create `migrations/postgres/0040_industry_reference.sql`, `0041_industry_observations.sql`, `0042_industry_profiles.sql`, `0043_industry_adoption.sql`; create `modules/industry/src/reference.rs`; modify `store.rs` only for `pub(crate)` helpers; update `sql/checked-queries.json` by the documented regeneration.

**Interfaces (produces, on `IndustryStore`):**
- `replace_sde_recipes(&self, release_id: &str, table_version: &str, recipes: &[SdeRecipeRow], now) -> Result<(), IndustryError>` (one transaction; no-op error-free when the version equals the stored one); `sde_state() -> Option<SdeState { release_id, table_version, loaded_at }>`; `recipe_for(blueprint_type) -> Option<RecipeRow>`.
- `replace_cost_data(indices: &[(u32, u64)], prices: &[(TypeId, Option<u64>)], now)`; `cost_index(system) -> Option<(u64, UnixMillis)>`; `adjusted_prices(&[TypeId]) -> HashMap<TypeId, Option<u64>>`.

Tables: `industry_sde_state`, `industry_sde_recipes`, `industry_sde_recipe_materials`, `industry_cost_indices`, `industry_adjusted_prices` (0040, no workspace column: shared); `industry_character_blueprints`, `industry_character_jobs`, `industry_character_skills`, `industry_character_standings`, each with `workspace_id` FK `ON DELETE CASCADE`, `character_id`, `observed_at`, `synced_at`, and a `industry_observation_state(workspace_id, character_id, source, observed_at, rows)` row (0041); `industry_facility_profiles` (0042, unique `(workspace_id, name)`); `ALTER TABLE industry_blueprints ADD source_character_id BIGINT, ADD source_item_id BIGINT` plus a partial unique index on `(workspace_id, source_character_id, source_item_id)` (0043).

- [ ] **Step 1: Failing tests** (`#[ignore]` PostgreSQL via `TestDb`): `replace_recipes_is_atomic_and_skips_unchanged_version`, `replace_cost_data_keeps_unknown_price_as_null`, `schema_has_no_cascade_gap` (deleting a workspace removes observations, profiles; leaves shared tables).
- [ ] **Step 2: Run** `TEST_POSTGRES_URL=… cargo test -p industry -- --include-ignored reference` → FAIL.
- [ ] **Step 3: Implement** migrations and store. **Step 4: Run** → PASS; regenerate the checked-SQL manifest per ADR 0033's amendment and run `cargo test -p platform-storage --test checked_sql -- --include-ignored`.
- [ ] **Step 5: Commit** `feat(industry): reference data tables and store`.

### Task 5: Observations, profile store and purge

**Files:** Create `modules/industry/src/observations.rs`; modify `eraser.rs`.

**Interfaces (produces, on `IndustryStore`):** `replace_blueprints(w, character, observed_at, &[EsiBlueprintRow]) -> Result<(), IndustryError>` (more than 20,000 rows → `Invalid`, nothing replaced), `replace_jobs(... 5,000 cap)`, `replace_skills`, `replace_standings`, `blueprints_of(w, character)`, `jobs_of(w, character)`, `skills_of`, `save_profile(w, &FacilityProfile)`, `profiles(w)`, `purge_character_observations(w, character)`. Eraser: character removal also purges observations (profiles stay).

- [ ] **Step 1: Failing tests:** `replace_is_whole_or_nothing` (a failing row insert leaves the previous set), `cap_refuses_without_touching_old_rows`, `characters_are_separate`, `purge_character_keeps_other_character_and_profiles`, `profile_with_negative_or_over_100_percent_bp_is_invalid`.
- [ ] **Step 2–4:** run fail, implement, run pass. **Step 5: Commit** `feat(industry): per-character observations and facility profiles`.

### Task 6: `IndustryFill` service

**Files:** Create `modules/industry/src/fill.rs`, `fill_tests.rs`; kernel `industry_fill.rs` gains the trait.

**Interfaces (produces):** trait `kernel::IndustryFill` with `save_profile`, `profiles`, `observed_blueprints(w, character) -> ObservedBlueprints { rows, observed_at, stale }`, `prefill(w, PrefillRequest { character, item_id, runs, profile: String }) -> Result<PlanDraft, IndustryError>`, `adopt_blueprint(w, character, item_id) -> Result<BlueprintView, IndustryError>`, `reconcile(w) -> Vec<PlanJobMatch>`, `install_from_job(w, plan_id, expected_version) -> Result<PlanView, IndustryError>`. `PlanDraft { materials: Vec<(TypeId, u64)>, install_cost: Known<Isk>, job_seconds: Known<u64>, free_slots: Known<u32>, eiv: Known<Isk>, freshness: Vec<(Source, UnixMillis, bool /*stale*/)>, formula: FormulaStatus, label: Option<&'static str> }`. `PlanJobMatch { plan_id, status: Running{ends_at} | ReadyToDeliver{ends_at} | NoJobSeen }`. Staleness: older than 3× the source's interval.

- [ ] **Step 1: Failing tests** (fakes + `TestDb`): `prefill_matches_p07_rule_for_adopted_recipe`, `prefill_without_skills_has_unknown_time_and_slots_not_zero`, `prefill_without_cost_index_has_unknown_install_cost_with_reason`, `label_present_until_checked_version_equals_formula_version`, `adopt_twice_is_one_row`, `adopt_leaves_blueprint_in_live_plan_unchanged`, `adopt_refreshes_me_after_research_when_no_plan`, `manual_blueprint_is_not_touched_by_adopt`, `reconcile_ignores_job_with_other_runs`, `reconcile_two_jobs_for_one_item_is_not_matched`, `finished_job_is_ready_to_deliver_not_stock`, `install_from_job_uses_observed_end_time_and_is_refused_without_a_job`.
- [ ] **Step 2–4:** run fail, implement (reuse `rules::material_need` and `IndustryService` install), run pass. **Step 5: Commit** `feat(industry): prefill, adopt and reconcile`.

### Task 7: Sync sources

**Files:** Create `modules/industry/src/sources.rs`; modify `Cargo.toml` (add `platform-eve`, `secrecy`, `futures-util` already present), `lib.rs`.

**Interfaces (produces):** `IndustrySource::new(api: Arc<dyn IndustryApi>, store, clock)` with `spec_const()` (`source: "industry"`, feature `industry`, the two scopes, 30 min); `SkillsSource` (`source: "industry_skills"`, feature `industry_skills`, 6 h); traits `IndustryApi`/`SkillsApi` with `EsiIndustryApi`/`EsiSkillsApi`. Error mapping identical to `finance::source::sync_error`.

- [ ] **Step 1: Failing tests** (fake API): `run_then_commit_stores_blueprints_and_jobs`, `unauthorized_maps_to_sync_unauthorized`, `partial_failure_keeps_previous_rows` (blueprints ok, jobs `Transient`), `next_eligible_in_follows_expires`, `purge_removes_only_that_character`, `scopes_are_least_privilege` (assert each spec's scope list exactly).
- [ ] **Step 2–4:** run fail, implement per `finance/source.rs`, run pass. **Step 5: Commit** `feat(industry): blueprint, job, skill and standing sync sources`.

### Task 8: Reference jobs, configuration, wiring

**Files:** Create `apps/companion/src/industry_reference_job.rs`, `apps/companion/src/config/industry.rs` additions; modify `wiring.rs`, `runtime.rs`, `.env.example`, `docs/operations/configuration.md`; test `apps/companion/tests/config.rs`, `apps/companion/tests/industry_fill_e2e.rs`.

**Interfaces:** `IndustrySection` gains `sde_recipes_enabled`, `cost_data_enabled`, `esi_sync_enabled`, `skills_enabled: bool`, `formula_checked_version: String` (empty default; letters, digits, `-`, `.` up to 32). Jobs `IndustryRecipeCheck` (daily) and `IndustryCostRefresh` (hourly), each on `Queue::Maintenance`, concurrency 1, timeout 300 s, registered only when their switch is on. `wiring::register_industry_sources(registry, &IndustryServices, &AppConfig)` registers sources when the switch and grants are on, cleanup-only otherwise.

- [ ] **Step 1: Failing tests:** config defaults false and the new keys documented (existing doc-coverage test), `esi_sync_without_grants_is_a_config_error`, `any_switch_without_industry_is_a_config_error`, bad `FORMULA_CHECKED_VERSION` rejected; e2e (wiremock ESI + SDE, real PostgreSQL/Redis): enable all switches, run recipe check and cost refresh, run both sources for one character with a fake token, adopt a blueprint, prefill, assert exact materials, install cost, job seconds and the label.
- [ ] **Step 2–4:** run fail, implement, run pass. **Step 5: Commit** `feat(companion): wire L01 sources and jobs behind switches`.

### Task 9: Documentation, status, checks, PR

**Files:** Modify `docs/integrations/industry.md` (new section "Comparing an ESI-filled plan with the install dialog", marked open, with the owner's steps: pick an owned blueprint, one or more production lines, record ME, runs, facility tax, bonus, surcharge, index, EIV, install cost and time; compare each figure; recorded-comparison table row "none yet"), `docs/adr/0034-industry-plans.md` (a one-line pointer in "Reconsider when"), `docs/README.md` (index lines for the design, plan, ADR), `docs/project-status.md` (L01 entry: built, label open, owner action), `docs/operations/configuration.md`, `CHANGELOG.md`.

- [ ] **Step 1:** write the docs. **Step 2:** `bash scripts/check-docs.sh` → exit 0.
- [ ] **Step 3: Run all checks:** `cargo fmt --all -- --check`; `cargo clippy --workspace --all-targets --all-features -- -D warnings`; `TEST_POSTGRES_URL=postgres://postgres:test@127.0.0.1:55442/postgres REDIS_URL=redis://127.0.0.1:56389 bash scripts/test-integration.sh`.
- [ ] **Step 4:** fix findings (request a code review), re-run. **Step 5:** push `feat/l01-fill-in-from-eve`, open the PR, report with the open questions.

## Self-review

- Spec coverage: SDE (T1, T4), blueprints and jobs (T2, T5, T7), install cost (T3, T6), skills and standings (T2, T3, T7), manual override (T6 adopt leaves manual rows alone), label (T3, T6, T8), off by default and scopes (T7, T8), comparison procedure (T9), deletion (T5).
- Types: `Known<T>`, `FormulaStatus`, `PlanDraft` are defined in Task 3 and 6 and used unchanged after.
