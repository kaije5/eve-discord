# Industry (P07)

Manufacturing plans for the personal workspace ([ADR 0034](../adr/0034-industry-plans.md), [plan](../superpowers/plans/2026-12-22-p07-industry.md)). Module `modules/industry`, port `kernel::IndustryConsole`. Off by default: `EVE_COMPANION__INDUSTRY__ENABLED` (see [configuration](../operations/configuration.md)).

**Status.** The service, storage, deletion hooks and configuration exist and are tested. There is **no web route and no Discord command yet**: nothing outside tests calls `IndustryConsole`. Blueprints and recipes are entered by hand; no ESI scope is requested.

## What a plan does

1. Enter a blueprint: type, product, products per run, original or copy (copies carry runs left), ME, TE, a `recipe_version` label and the base quantity per run of each material.
2. Plan a job: runs, facility and rig reductions (basis points of one percent, each applied on its own), an optional install fee, and where the inputs are (a character's assets or manual stock, one location).
3. If any input lacks free stock the plan is refused with the full list (`needed` and `available` per item) and nothing is reserved.
4. Otherwise each input is reserved through inventory. `install` (with the end time from the game's job list) consumes them once and, for a copy, subtracts the runs. `cancel` releases an uninstalled plan.
5. After the end time the job is **Finished, not delivered**. Only `deliver` records output.

## Rules to know

| Rule | Behaviour |
| --- | --- |
| Material need | `max(runs, ceil(round2(base × runs × (1 − ME) × Π(1 − reduction))))`, exact integers |
| Reductions | Multiply (1% and 1% is 1.99%, not 2%) |
| Splitting | Two one-run jobs can need more than one two-run job (each rounds up), and, because of the two-decimal rounding before the ceiling, by at most one unit less (base 72811, ME 7, one 3.14 % reduction: 131177 for two runs, 65588 for one run, so 131176 split). Rust and Go agree on both; the shared cases `split_counterexample_*` pin it |
| Original | 1 to 1,000,000 runs per job |
| Copy | At most its remaining runs; installing subtracts them once |
| Blueprint | In one live plan at a time; tied to the job until the output is delivered |
| Fee | Unknown is `None`, never zero |
| Freeze | `PLANS_ENABLED=false` refuses new plans only; nothing installed or reserved is released |
| Deleting | Workspace deletion removes all rows; removing a character cancels its uninstalled plans and keeps installed jobs |

## Comparing with an in-game preview

The rounding rule is an assumption until a preview agrees with it. To check, for each recipe you rely on:

1. In the game, open the blueprint's **Install** dialog at the facility you will use, with the ME level and run count of the plan. Do not start the job.
2. Read the **Materials** quantities per item (the "required" column, not the stock you hold).
3. Plan the same job here with the same ME, runs and reductions (convert each facility or rig percentage to basis points: 1.0% is 100, 4.2% is 420; enter each separately).
4. Call `check_preview` with the quantities you read. Every line comes back as `Match`, `Differs` (ours and the game's), `NotInPreview` or `NotInPlan`.
5. Repeat for 1 run, for a run count where the reduction crosses a whole number, and for a split into two jobs.
6. Record a result below. A difference means a wrong modifier entry (check whether a bonus is multiplied by a security multiplier) or a wrong rounding assumption. Fix the rule with a new test that holds the game's number. Never edit the preview to agree.

### Recorded comparisons

| Date | Recipe | ME / runs / reductions | Ours | Game | Result |
| --- | --- | --- | --- | --- | --- |
| none yet | | | | | The rules are tested against hand-derived values only (see `rules.rs` tests). No game client was available. Owner action: run the procedure above. |

## Filling a plan from EVE data (L01)

[Design](../superpowers/specs/2026-12-23-l01-fill-in-from-eve-design.md) · [ADR 0038](../adr/0038-fill-in-from-eve.md)

Off by default. Switches (all need `INDUSTRY__ENABLED`): `INDUSTRY__SDE_RECIPES_ENABLED` (recipes from the SDE), `INDUSTRY__COST_DATA_ENABLED` (public cost indices and adjusted prices), `INDUSTRY__ESI_SYNC_ENABLED` (blueprints and jobs, scope `esi-characters.read_blueprints.v1` and `esi-industry.read_character_jobs.v1`; needs `GRANTS__ENABLED`), `INDUSTRY__SKILLS_ENABLED` (skills and standings, needs `GRANTS__ENABLED`). Scopes are requested only for an enabled switch.

- A blueprint seen in ESI is stored per character. The pilot adopts it into the normal blueprint list; recipe and ME/TE come from the observation and `recipe_version` becomes `sde:<release>`. Manual entry stays and overrides. A blueprint in a live plan is never changed by a sync.
- Install cost is `EIV x (cost index x (1 - job cost bonus) + facility tax + surcharge)` with the pilot's facility profile (entered once, no presets). Without an index, an adjusted price, a profile or skills, the figure is unknown, never zero.
- Jobs reconcile against plans read-only. Installing a plan from an observed job is an explicit pilot action, and each observed job can install only one plan. Job time covers all requested runs.
- A blueprint, job, skill or standing list that arrives with unreadable rows is refused and the previous list stays; the sync reports a transient error and retries.
- Until a comparison below passes and the operator sets `INDUSTRY__FORMULA_CHECKED_VERSION` to the formula version shown on the label (now `l01-1`), every material and install-cost figure carries "formula not yet checked in game".

## Comparing an ESI-filled plan with the install dialog

**Status: still open. The owner has not run this comparison.** The label stays until it passes.

1. Pick an owned blueprint seen by the sync and a facility you can open the **Install** dialog at. Do not start the job.
2. Enter the facility profile once: system, facility tax, job cost bonus, and any surcharge (for example a structure scope tax), each as the dialog shows it.
3. Prefill a plan for 1 run, then for a run count where reductions cross a whole number.
4. Record, from the dialog and from the plan: ME, TE, runs, cost index, estimated item value (EIV), install cost and job time.
5. Compare each pair. The cost index and EIV must agree first; if they differ the data is stale or the adjusted prices are wrong. Then compare the install cost: a difference points at the surcharge (assumed to add on EIV, not on the index term) or at rounding (assumed half-up to ISK hundredths). Then the time: the assumption is 4% per Industry level, 3% per Advanced Industry level, 2% per TE level.
6. Fix the rule with a test that holds the game's number, bump `FORMULA_VERSION` for any change, and record the row below. Only when every row agrees, set `INDUSTRY__FORMULA_CHECKED_VERSION` to the verified version.

### Recorded ESI-filled comparisons

| Date | Blueprint / facility | Cost index, EIV | Install cost ours / game | Time ours / game | Result |
| --- | --- | --- | --- | --- | --- |
| none yet | | | | | Rules are tested against hand-derived values only. Owner action: run the procedure above. |

## Recipes by product (L03 T2)

[Design](../superpowers/specs/2026-12-31-l03-build-planner-design.md) (G1, T2) · [ADR 0046](../adr/0046-build-tree-on-the-planning-module.md)

The build planner needs "which recipes make this product". Industry answers with `application.Recipes.RecipesFor(ctx, workspace, types)`, a read of the stored SDE snapshot. Planning does not import it: it declares its own port, and the composition root adapts this method.

- The result maps each asked type that has a recipe to its recipes: blueprint type, product type, product per run, base seconds and base materials (per run, before any efficiency reduction, ordered by type id). A type nobody makes is absent from the map, never an empty entry. Repeated types are asked once.
- Several recipes for one product come back ordered by blueprint type id, ascending. Industry does not choose between them; the tree does.
- **Owned ME/TE.** A recipe carries `Owned` when the workspace holds a blueprint of that blueprint type in its blueprint list (the plan-facing list: typed by hand or adopted from an ESI observation). With several, the highest ME wins, then the highest TE, and both numbers come from the same blueprint. `Owned` is nil when none is held. A blueprint of another workspace never shows. An original always counts. A copy counts only while it has runs left: a copy with none left cannot build, so it is not owned and never beats a copy that can (owner decision after T2).
- Recipes and materials are read in one read-only snapshot, so a recipe sync cannot split a recipe from its materials. Only manufacturing recipes exist in the snapshot; reactions and invention are not imported, so their products have no entry.
- Migration `0046_industry_sde_product_index.sql` adds the index `industry_sde_recipes_product (product_type_id, blueprint_type_id)`. It is numbered below `0050`, which databases already hold; the migration runner applies any unapplied version in any order, and `TestMigration0046AppliesOnADatabaseThatAlreadyHoldsMigration0050` proves it against a database whose history ends at 0050.

### Install cost without a plan (L03, T6b)

[ADR 0046](../adr/0046-build-tree-on-the-planning-module.md) (amendment T6b). The build planner needs the install cost of a job that no plan exists for. Industry answers with `application.Installs.Estimate(ctx, workspace, {Blueprint, Runs})`, which reads the SDE recipe, the workspace's facility profile, the cost index of the profile's system and the adjusted prices, and writes nothing. It is the same estimated-item-value and install-cost rule as a draft plan (`installFigures`, shared with `FillService.Prefill`), exact in integer hundredths of ISK, half up as `domain.InstallCost` defines it; a product past 128 bits or past a signed price is `too_large`.

- **Which facility.** The request may name a profile (`InstallRequest.Profile`, an exact match on the profile name; T8, below). A named profile wins. A name that matches none of the workspace's profiles is unknown with `no_facility_profile`: industry never falls back to another profile, because a figure for a facility the pilot did not choose would mislead. With no name, the workspace's profile when it has exactly one; with none, or with several, the cost is unknown with `no_facility_profile`: industry does not choose. A missing cost index is `no_cost_index`; a material with no adjusted price is `no_adjusted_price` for that type. An unknown cost is never zero.
- **Stale.** The estimate says `Stale` when the shared cost data was loaded more than three hours ago (industry's own `costStale`) or never. The cost is still given, so the pilot sees it, but the planner treats it as not fresh and sets no "cheaper" mark on it.
- **Job time needs a character.** The build tree names none, so its estimate has no time (`Seconds` unknown with `no_character`). The profit finder names the blueprint's owner and gets a time (next section).
- A failed store read fails the call; it does not become an unknown cost. A blueprint with no loaded recipe is `ErrNotFound`; zero runs is invalid.
- Planning reaches it through its own `Installs` port, adapted in `internal/app/treeports.go` (`treeInstalls`). Planning also lists the profile names through its own `FacilityProfiles` port (`treeProfiles`), so a pilot can choose one; it reads no other field of a profile.
- **Facility bonuses on material need are still not applied** (see [ADR 0046](../adr/0046-build-tree-on-the-planning-module.md), amendment T8). The install cost uses the chosen profile's job cost bonus, tax and surcharge; the material need of the tree uses blueprint ME only.

### Reads for the profit finder (L04, T3)

[ADR 0047](../adr/0047-profit-finder.md), [design section 11](../superpowers/specs/2027-01-01-l04-profit-finder-design.md). Three reads, all of stored data: they fetch nothing from ESI, reserve nothing and write nothing. Planning declares its own ports (`OwnedRecipes`, `Selling`, and a `Character` on `InstallJob`); `internal/app/profitports.go` and `treeports.go` adapt them, and planning imports no industry package.

- **Owned candidates** (`application.Candidates.List(ctx, workspace, limit)`). Every blueprint a character of the workspace owns that has an SDE manufacturing recipe: the product, units per run, base seconds per run, base materials (ordered by type id), the blueprint's own ME and TE, runs left (a copy only), committed runs and the owning character and item. A copy with no runs left is never listed. Committed runs are the runs of live plans (`pending`, `reserved`, `installed`) on the plan-facing blueprint adopted from that item; a cancelled or delivered plan commits nothing. The order is blueprint type id, character id, item id, so a limit keeps the same first rows on every read. A limit below one is refused; a limit above 20,000 is 20,000. Each row carries the freshness of its character's blueprint list (stale after 90 minutes). Blueprints, recipes and materials are read in one read-only snapshot. Another workspace's blueprints are never read.
- **Fee rates** (`application.Selling.Rates(ctx, workspace, character)`). Sales tax from Accounting and broker fee from Broker Relations, in basis points, through `domain.SalesTaxBP` and `domain.BrokerFeeBP`. A skill absent from a synced list is level zero. **Unknown** when the skills were never synced (`no_skills`: no skills scope, or not read yet) and when they were synced more than 18 hours ago (`stale_skills`): the base rate is never assumed. The skills' freshness is always returned. **Standings count as zero**: industry does not know the owner of the station a pilot sells at, so the broker fee is the highest the skills can give and is never understated. Reading the owner's standing would need the station's corporation and faction, which no module holds yet.
- **Job time for a character.** `InstallRequest` gains `Character` and `TE`; `InstallEstimate` gains `Seconds`. It is `domain.JobSeconds` of `recipe seconds per run x runs` with the blueprint's TE, the chosen profile's time reductions and the character's Industry and Advanced Industry skills, half up, the same rule as a draft plan. Unknown, with every reason that applies: `no_character` (none named), `no_facility_profile`, `no_skills` (never synced), `stale_skills` (older than 18 hours), `too_large`. Seconds are never zero for a missing input. The **install cost rule is unchanged**: the same cost with and without a character.
- A failed store read fails the call with a typed fault; it never reads as no blueprints, unknown skills or no time.

## Limits

- ESI blueprint, job, skill and standing sync and the SDE recipe import are built but off by default (see above). Skill, fee and surcharge rates are unchecked assumptions.
- Buy-versus-build and the opportunity cost of owned inputs are not computed (P08 and P10).
- Reactions, invention and research are not modelled.
- Time efficiency is stored, not used.
- A plan has one input location.
- `recover` runs at startup only. It reads plans in batches of 100 until none are left, and one plan it cannot finish does not stop the others (it reports `Unavailable` at the end). It also finishes delivered plans whose inputs inventory was never told about.
- One input may need at most 2,147,483,647 units (inventory's largest stack). A plan above that is refused with a range message before anything is saved.
