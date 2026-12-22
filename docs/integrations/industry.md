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
| Splitting | Two one-run jobs can need more than one two-run job (each rounds up) |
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

## Limits

- No ESI sync of blueprints or jobs, no SDE recipe import.
- Buy-versus-build and the opportunity cost of owned inputs are not computed (P08 and P10).
- Reactions, invention and research are not modelled.
- Time efficiency is stored, not used.
- A plan has one input location.
- `recover` runs at startup only. It reads plans in batches of 100 until none are left, and one plan it cannot finish does not stop the others (it reports `Unavailable` at the end). It also finishes delivered plans whose inputs inventory was never told about.
- One input may need at most 2,147,483,647 units (inventory's largest stack). A plan above that is refused with a range message before anything is saved.
