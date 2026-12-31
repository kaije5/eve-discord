# L03 build planner: design

Status: design only, 2026-12-31. No production code in this change. The owner decided D1 to D5 on 2026-12-31 (§8); each decision below is marked with the chosen option. [ADR 0046](../../adr/0046-build-tree-on-the-planning-module.md) is Accepted.

Sources: [production loop design, L03](2026-12-23-production-loop-design.md#l03--build-planner-extends-p08), the "Handoff to L03" in the [Go migration plan](../plans/2026-12-28-go-migration.md), [ADR 0037](../../adr/0037-production-planner.md), [ADR 0030](../../adr/0030-inventory-and-reservations.md), [ADR 0032](../../adr/0032-trips-and-custody.md), [ADR 0034](../../adr/0034-industry-plans.md), [ADR 0035](../../adr/0035-colonies-and-forecasts.md), [ADR 0038](../../adr/0038-fill-in-from-eve.md). The code was read on `main` at `e75efe6`.

## 1. What P08 does today (Go, `backend/internal/modules/planning`)

Paths are relative to `backend/internal/modules/planning` unless they start with `internal/`. Test names are Go test functions.

| Behaviour | Where | Evidence |
|---|---|---|
| **Goal**: product, units, one stock source and one location, 1 to 50 input lines `(type, quantity, policy)`; a line is identified by a stable `line_no` and carries a `revision`. Limits: 100 active goals, 50 lines, quantity up to 2,147,483,647. | `application/model.go` (`LineSpec`, `NewGoal`, limits), `application/service.go` (`checkLines`, `CreateGoal`, `EditGoal`) | `TestBadGoalsAreRefused`, `TestTheLimitsOfGoalsAndAnUnknownWorkspace`, `TestLineNumbersAreStableAndNeverReused` |
| **Three-way split**: `needed_now + expected_locally + still_to_buy = quantity` for every line of an unconsumed goal. The larger of "received" and "in stock" counts, never the sum. Goals claim one shared stock pool and one forecast pool in creation order. | `domain/rules.go` (`Partition`) | `TestPartitionCases`, `TestTheThreeAmountsAlwaysAddUpToTheNeed`, `TestCompetingGoalsNeverTakeMoreThanThePoolHeld`, `TestGoalsCompeteForStockInCreationOrder` |
| **Forecast is never stock**: only a `wait` line that is not blocked takes from the forecast pool. | `domain/rules.go`, `application/service.go` (`sync`) | `TestAForecastIsNeverCountedAsOwned` |
| **Suggestions**: at most one `pickup` and one `shopping` suggestion per line revision. `open` is owned by the planner and rewritten or superseded by refresh; `committed` is the pilot's act and is never rewritten, superseded or cancelled; `fulfilled`, `missed`, `replanned` follow receipts and due times. | `application/service.go` (`planGoal`, `Commit`), `adapters/pgstore/store.go` (`CommitSuggestion`, `supersede`) | `TestOnePickupAndOneShoppingRequirementAndReplaysAddNothing`, `TestCommittingTwiceIsSafeAndASupersededSuggestionIsAConflict`, `TestEditingTheGoalNeverCancelsACommittedSuggestion`, `TestCancellingAGoalKeepsCommittedSuggestions`; app: `TestReplayingAndEditingNeverCancelsACommittedTrip` |
| **Committed but changed**: when a line is retired, its revision rises or its target quantity changes, the committed suggestion stays and the goal reports a `committed_outdated` exception. | `application/service.go` (`outdated`) | `TestEditingTheGoalNeverCancelsACommittedSuggestion`; `application/attention_test.go`: `TestEachExceptionIsABlockedGoalItemWithAStableKey` |
| **Missed pickup** blocks a line until an explicit replan raises the revision. | `application/service.go` (`Replan`) | `TestAMissedPickupIsFlaggedAndOnlyAnExplicitReplanMovesOn`, `TestReplanNeedsTheCurrentVersion` |
| **Trip reference** `planning:{goal}:{line}:{revision}` on a suggestion; a delivered trip return line whose reference names the goal and line and whose type matches counts as a receipt, once per line, cumulative and only raised. | `application/service.go` (`RequirementRef`, `parseRef`, `planGoal`) | `TestTheReturnTripIsReconciledOnceHoweverOftenItIsReplayed`, `TestATripLineForAnotherTypeIsNotCounted`, `TestAnOlderDeliveryDoesNotFinishANewSuggestionForTheSameLine`, `TestAReceiptRecordBelongsToOneGoalForGood` |
| **Industry plan link**: one plan backs one goal, must make the goal's product and not be cancelled. A `reserved` plan's held inputs count as in hand; an installed job marks the goal consumed once; a delivered one reports output and completes the goal; a cancelled plan is unlinked. Exportable surplus is `delivered - units - exported`. | `application/service.go` (`LinkPlan`, `planGoal`, `ExportSurplus`), `domain/rules.go` (`ExportLimit`) | `TestOneIndustryPlanBacksOneGoal`, `TestLinkingNeedsAPlanOfTheGoalsProductThatIsNotCancelled`, `TestTheInstallConsumesTheInputsOnceAndOnlyDeliveredSurplusIsExported`, `TestTwoRacingExportsOfTheLastUnitLetOneWin` |
| **Cycle refusal**: a goal may not need its own product, directly or through other active goals. The check runs under the workspace lock at create and edit. | `domain/rules.go` (`CreatesCycle`), `adapters/pgstore/store.go` (`checkCycle`) | `TestCreatesCycleCases`, `TestARecipeCycleAcrossGoalsIsRefused`, `TestAnEditCannotCloseARecipeCycleEither`, `TestConcurrentGoalsCannotCloseARecipeCycle`; app: `TestACycleBetweenGoalsIsRefusedOnCreateAndOnEdit` |
| **Isolation and erasure**: every method is workspace-scoped; deletion removes planning rows. | `application/erase.go`, `adapters/pgstore` | `TestAnotherWorkspaceCannotSeeOrChangeAGoal`, `TestTheErasersRemoveEveryRowOfAWorkspaceAndOnlyThat`, `TestDeletingTheWorkspaceRowRemovesPlanningRows` |
| **Failure behaviour**: a neighbour that cannot answer fails the refresh and is never read as empty; a change is still shown when neighbours are down; versions guard every write. | `application/service.go` (`neighbour`, `viewFor`) | `TestAPortFailureIsReportedNotTreatedAsAnEmptyForecast`, `TestAChangeIsStillShownWhenTheNeighboursAreDown`, `TestARefreshComputedFromOlderStateIsRejectedOnceANewerOneWrote`, `TestAnEditWithAStaleVersionIsAConflict` |
| **Web**: only `GET /api/v1/planning` and `POST /api/v1/planning/goals/{goal}/lines/{line}/replan`. Goals are created only through the service; `CreateGoal` has no caller outside tests, so no route or command creates, edits, commits or cancels one. | `adapters/web/web.go` | `TestPlanningShowsGoalsWithTextQuantitiesAndTheStableTokens`, `TestReplanSendsVersionLineAndPolicyForTheSessionsWorkspace`, `TestEveryRouteNeedsASessionAndAMutationNeedsTheToken` |
| **Today feed**: missed pickups and outdated commitments become attention items with stable keys. | `application/attention.go` | `TestBothExceptionKindsGetDifferentKeysAndWording`, `TestTheSourceReadsTheOverviewAndHidesAFailure` |
| **Real-module scenario** (the P08 proof, hand-typed lines). | `internal/app/planning.go` (wiring), `internal/app/planning_e2e_test.go` | `TestThePlannerAcceptanceScenarioAcrossTheRealModules`, `TestCompetingGoalsSplitTheStockExactlyAndAnObservedPickupIsCreditedOnce` |

### Test run recorded for this design

Run 2026-12-31 against throwaway PostgreSQL 17 and Redis 7.4 containers on loopback ports, started with podman and stopped afterwards (`TEST_POSTGRES_URL` and `TEST_REDIS_URL` set for that shell only):

- `go test -race -count=1 -v ./internal/modules/planning/...` in `backend/`: four packages `ok` (`domain`, `application`, `adapters/web`, `adapters/pgstore`). 49 top-level tests reported PASS; none FAIL, none SKIP.
- `go test -race -count=1 -v -run '<nine planning e2e names>' ./internal/app/`: nine tests PASS (the app tests named in the table, plus `TestThePlanningRoutesShowGoalsAndGuardTheReplan`, `TestWithSuggestionsOffNothingIsSuggestedAndPositionsAreStillComputed`, `TestDeletingAnAccountRemovesItsPlanningAndLeavesTheOtherWorkspaceWhole`, `TestEveryEnvelopeThePlanningFlowWritesMatchesItsContract`, `TestWithPlanningSwitchedOffThereIsNoRouteAndDeletionStillClearsRows`).
- `go run ./cmd/importcheck .`: `importcheck: ok`.

Not run for this design: the full `go test ./...`, the coverage script and any live ESI test. `docs/development/testing.md` still describes the Rust-era `cargo` commands in its database section; its first table has the Go commands. Fixing that page belongs to the G08 documentation clean-up, not to this change.

## 2. Capabilities L03 can reuse

| Need | Existing capability | Where | Fit |
|---|---|---|---|
| Recipes (SDE) | `industry_sde_recipes` (`blueprint_type_id`, `product_type_id`, `product_per_run`, `time_seconds`) and `industry_sde_recipe_materials` (`base_quantity`), loaded by `RecipeSync` from the SDE `blueprints` table; manufacturing activity only, one product per recipe. `RecipeVersion` names the release. | `migrations/postgres/0040_industry_reference.sql`, `industry/adapters/sde/sde.go`, `industry/application/reference.go` | Read side missing: no lookup by product (G1). Reactions and invention are not imported. |
| Material quantity with ME and facility reductions, exact | `domain.MaterialNeed(base, runs, me, modifiersBP)` | `industry/domain/rules.go` | Reuse through industry. Planning must not copy the rounding rules (ADR 0037 already rejects that). |
| Install cost, job time, fees | `EIV`, `InstallCost`, `JobSeconds`, `SalesTaxBP`, `BrokerFeeBP`; cost indices and adjusted prices with `UnknownKind` reasons (`NoCostIndex`, `NoAdjustedPrice`, …); `FormulaStatus` label "formula not yet checked in game" | `industry/domain/cost.go`, `time.go`, `fees.go`, `kernel/industry/fill.go` | Reuse. Unknown stays unknown; the unchecked-formula label shows beside every install-cost figure. |
| Owned blueprints with ME/TE and runs | `industry.BlueprintView` (`Kind`, `RunsRemaining`, `CommittedRuns`, `ME`, `TE`, `Materials`) | `kernel/industry/industry.go` | A build node needs a blueprint to run. Whether it must be owned is open decision D2. |
| Stock and reservations | `Availability.Available(group)` = free units after reservations; planning cannot reserve or consume. Industry reserves at plan creation; the plan link counts held inputs as in hand. | `planning/application/ports.go`, ADR 0030 | Reuse for "respect reservations". A listing of groups per type is missing (G4). |
| PI forecasts | `Forecasts.Expected`, `Pickups.Collected`; a forecast never counts as stock | `planning/application/ports.go`, ADR 0035 | Reuse unchanged for `wait` lines. |
| Delivery evidence | `Trips.Delivered(prefix)` returns every return line with the reference prefix, planned and cumulative delivered (including lines with zero delivered); receipts are attributed once | `logistics/application/suggest.go`, `internal/app/planning.go` (`tripDeliveries`) | Reuse for buy nodes. Read-only. |
| Hub market data | `DepthReader.Depth(location, type)`: best ten ask and bid levels per NPC station, `Fresh`/`Stale`/`Unavailable`, truncation flags; `Reader.Price` and `Baseline` per region; `Demand.Hold/ReplaceHolds` registers a holder per `region+type` so collection happens once and is shared | `marketdata/application/depth.go`, `reader.go`, `demand.go`, ADR 0021, `docs/architecture/market-data.md` | Reuse. Depth is the right shape for station prices and partial fills. No hub list exists in code (G5). |
| Money | integer hundredths, `Price`, `Amount`, `MulDiv` with explicit rounding, `Opt` (unknown is not zero) | `kernel/money/money.go` | Reuse. All tree arithmetic uses it; no floats. |
| Trip return line with the planning reference | `AddLine(trip, version, NewLine{Leg: Return, HoldID, TypeID, Quantity, RequirementRef, ValueLimitHundredths})`; return lines take no stock source; needs a known unit volume and a hold that accepts and fits the type. A second call with the same reference adds a second line. | `logistics/application/lines.go`, `ports.go` | Reuse, with gaps: not idempotent per reference, no read of open trips, and planning has no write port (G6). |
| Attention items | `todayapp.Source` implemented by `planapp.Attention` | `planning/application/attention.go` | Reuse for tree exceptions. |
| Cycle check | `CreatesCycle` over product→input edges of active goals | `planning/domain/rules.go` | Reuse; the tree adds its own acyclic guarantee at expansion (G2). |

## 3. Gaps (each is a design item)

| # | Gap | Resolved in |
|---|---|---|
| G1 | No read of recipes by product, no index on `product_type_id`, no reactions or invention. A product can in principle have more than one recipe. | §4.1, T2 |
| G2 | No tree: no expansion, no depth or size limit, no merge of a part used twice, no acyclic proof inside one tree. | §4.1, §4.6, T1 |
| G3 | No cost model: no build cost, no buy cost, no side-by-side comparison, no handling of a partly unknown figure. | §4.2, T1 |
| G4 | Goals have one `source + location`. Stock elsewhere cannot be listed or picked; availability is read per exact group only. No per-node pick or override. | §4.3, T4, T5 |
| G5 | No hub list, valuation hub or hauling-rate setting; no way to price a quantity across a ladder with truncation. | §4.4, T1, T5 |
| G6 | Planning cannot write a trip line or list open trips, and logistics `AddLine` adds a second line when called twice with the same reference. | §4.7, T7 |
| G7 | Line policy has only `wait` and `buy`. A line supplied by a built child has no amount: it is neither stock, forecast nor purchase. | §4.5, ADR 0046, T5 |
| G8 | No route or command writes goals, trees, commits or accepts. | §6, T8 |
| G9 | Flipping a node between buy and build has no defined effect on committed suggestions, trip lines or a linked plan. | §4.8 |
| G10 | No price-freshness rule for decisions; freshness exists only as a label on a quote. | §4.9 |
| G11 | Tree markets need demand holders so hub prices are collected; none are registered for planning. | §4.4, T3 |
| G12 | `MaxActiveGoals` (100) is small for trees under options B and C of D1. | §4.6 |
| G13 | Contract files for planning rules and routes have no tree cases or routes. | T1, T8 |

## 4. Design

### 4.1 Build tree

A **tree** is a requested product and quantity expanded through SDE manufacturing recipes into a directed acyclic graph of **nodes**. A node is one item type. A part used by two parents is one node with the summed demand (merge by type), so it is built or bought once.

Expansion is a pure function in `planning/domain`:

- Input: root type, units, and the recipes already fetched by the application layer for each type (blueprint type, `product_per_run`, `time_seconds`, base materials, and the pilot's blueprint ME/TE when owned).
- Runs: `runs = ceil(quantity / product_per_run)`. Surplus units (`runs × product_per_run − quantity`) are reported on the node and never credited to stock. Material need comes from industry's exact `MaterialNeed` through a port, not from a copy.
- A node whose type has no manufacturing recipe is a **leaf**: buy or take from stock only. Reactions and invention are not in the imported SDE tables, so parts that need them are leaves with the reason `no_recipe`. Importing reactions is a separate item after L03.
- Acyclic: expansion keeps the path; meeting a type already on the path fails the whole expansion with the cycle named (`ErrTreeCycle`). The existing cross-goal `CreatesCycle` check still runs when goals are written.
- Default choice per node: every part starts on **buy**. "Build with prerequisites" expands every level up to the limits and picks the cheaper side where both are fully known; otherwise the node stays on buy and says why. The pilot can flip any node; flipping a node to build adds its subtree.
- Several recipes for one product: use the one whose blueprint the pilot owns with the best ME; if none is owned, the lowest blueprint type id, shown as the choice. Whether owning is required is D2.

### 4.2 Cost model and build versus buy

All values are integer hundredths of ISK (`money.Price`, `money.Amount`); every division names its rounding (`Up` for costs, so a cost is never under-reported). An absent value is `money.Unknown`, never zero, and carries reasons from the existing `UnknownKind` set plus the tree's own (`no_recipe`, `no_blueprint`, `no_price`, `price_stale`, `ladder_too_short`, `no_hub`, `too_large`).

Per node the planner shows two figures side by side:

- **Build cost** = Σ over materials (`need × unit value`) + install cost + optional hauling. The unit value of a material is that material's own decision: if it is set to build, its build cost per unit; otherwise stock at the build location valued at what it would sell for (best bid at the valuation hub, so owned inputs are not free, as P07's spec requires); otherwise the cheapest hub buy price. Job time (`JobSeconds` with the pilot's skills, blueprint TE and facility) is shown beside the cost and is not converted to ISK.
- **Buy cost per hub** = the price of `quantity` walked up that hub's ask ladder, cheapest first. If the ladder is shorter than the quantity (`AsksTruncated` or too few units) the figure is partial: the priced part, the unpriced remainder in units, state `ladder_too_short`. It is never extrapolated at the last price. Each hub row also shows the units the ladder offers, the observation age and the freshness. Hauling is added only when the pilot set a rate (§4.4); otherwise the row says "hauling not counted".
- **Cheaper** is set only when the build figure and at least one hub figure are both complete (no unknown, no partial) and fresh (§4.9). Ties go to buy, because buying commits no job slot. A node with an unknown side is never marked cheaper and never ranked.

Install cost uses the facility profile and cost index industry already holds; when they are missing the figure is unknown with `no_facility_profile` or `no_cost_index`. The label "formula not yet checked in game" shows beside every build figure until the owner records the comparison (`FormulaStatus`).

### 4.3 Stock auto-selection that respects reservations

Only inventory decides availability (ADR 0030). Planning keeps its rule: it reads, never reserves.

- For a node, the planner reads **free** stock per group (`Available`, already net of reservations by other plans and trips). The industry plan link keeps counting a `reserved` plan's held inputs as in hand.
- Pick order, deterministic: (1) the group at the node's build location; (2) other groups of the same type by free units descending, then lowest location id, until the quantity is covered. This minimises the number of locations to visit. Real trip counts need route data that does not exist, so "fewest trips" is approximated by "fewest locations", and the UI text says so.
- Every pick can be overridden by the pilot. An override is stored per node (`planning_tree_picks`) with the free units it was made against, and survives refresh until the evidence behind it changes (the group's free units fall below the pick), the same rule as Today's snooze.
- Nodes claim from the shared pool in creation order, so one stack is never counted twice (existing `Partition`).
- Only picks **at the build location** count as `needed_now`, as in P08. Stock at another location is shown as "available elsewhere" and is not claimed: moving it needs an outbound trip line and a reservation, which planning cannot make.

**Decision (owner, 2026-12-31) D3: stock held away from the build location.** **Chosen: Option (a), advisory only. Recommendation adopted.** Options: (a) advisory only, shown with its location, the pilot moves it by hand; (b) accepting a pick elsewhere adds an outbound line with a reservation through a second logistics write port; (c) add a fifth amount `to_move` to the partition. Recommendation: (a) for L03 (no new write path, keeps the contract small); (b) as a follow-up if the owner wants it.

### 4.4 Hub comparison and market demand

- **Hub list**: stored per workspace in `planning_tree_settings` (hub station ids, valuation hub, optional hauling rate). The default is the five trade hubs named in the L03 spec; the ids are resolved from the SDE catalog by station name when the settings row is first created, not hard-coded. The settings appear under "Market and hubs" in the L02 settings rework. At most 8 hubs.
- **Hauling rate** (optional): ISK per m³ in hundredths, applied to the node's unit volume (`Catalog.Volume`, micro m³; unknown volume means "hauling not counted"). Cost = `MulDiv(volume_micro × rate, 1_000_000, Up)`.
- **Market data**: planning does not poll. When a tree exists, a planning-owned holder `planning:tree:{tree}` is registered through `Demand.ReplaceHolds` for each `(hub region, type)` of the tree's nodes. Maximum demand per tree is 150 nodes × 8 hubs = 1,200 holds, usually far fewer because hubs share regions. Cancelling the tree releases its holder; the Redis rebuild path is the existing `Reconcile`. The holder shape follows [ADR 0021](../../adr/0021-idempotent-market-demand-holders.md).
- A hub that is a structure or an unknown station answers `unknown_location` from `DepthReader`; it is shown as "no price data", not as zero.

### 4.5 How a tree maps onto the existing model

The policy of a line gains a third value, `build`, and a line with that policy carries a fourth amount, `to_build`. See [ADR 0046](../../adr/0046-build-tree-on-the-planning-module.md).

- `buy` and `wait` lines behave exactly as in P08.
- A `build` line is supplied by a child goal (a goal whose product is the line's type). `needed_now = min(qty, max(received, in stock))` as before; `to_build = qty − needed_now`; `expected_locally` and `still_to_buy` are 0. For every line `needed_now + expected_locally + still_to_buy + to_build = quantity`. Existing lines have `to_build = 0`, so recorded results and `contracts/cases/planning-rules` stay valid; new cases are added.
- When the child goal's linked industry plan is delivered, the output becomes stock as inventory observes it; until then the part shows as "building" with the plan's status.

**Decision (owner, 2026-12-31) D1: how a tree maps onto goals and lines.** **Chosen: Option C, one goal per built node plus a tree row. Recommendation adopted.**

| Option | Shape | For | Against |
|---|---|---|---|
| A. One goal per tree | Root goal; every leaf (buy or stock) of every depth becomes one flattened line; built nodes exist only in the tree view | Smallest change; no new goals | A built part has no goal, so no industry plan link, no per-part receipts or suggestions; intermediates are invisible to Today; more than 50 leaves do not fit |
| B. One goal per built node | Every node set to build is a goal; its lines are its direct inputs; a built input is a `build` line pointing at the child goal | Reuses everything per node: plan link, receipts, suggestions, cycle check, Today exceptions | Many goals per tree; creation order decides stock competition; needs the new policy; nothing groups them |
| C. B plus a tree row | As B, with `planning_trees` grouping the goals: view, cancel and version of the whole tree; picks and the demand holder hang off it | B's reuse plus one place for the tree's state and cancel as a group | More schema; more pressure on `MaxActiveGoals` (G12) |

Recommendation: **C**. It is the only option that keeps one industry plan per built part and per-part evidence, which the goal page's flow view ("in stock, reserved, building, on a trip, expected from PI, to buy") needs. Under B and C, goals of one tree are created leaves-first so a parent never claims stock a child needs.

### 4.6 Limits

Settled for engineering reasons. They are constants with tests, not settings:

| Limit | Value | Reason |
|---|---|---|
| Depth below the root | 8 | SDE manufacturing chains are shallow; 8 leaves headroom and bounds recursion |
| Distinct nodes per tree | 150 | Bounds ladder reads and demand holds (150 × 8 hubs) |
| Nodes set to build per tree | 30 | Under B and C each is a goal |
| Direct inputs per node | 50 | The existing `MaxLines` |
| Quantity per node | 2,147,483,647 | The existing inventory bound; every multiply is overflow-checked and fails with `too_large`, never wraps |
| Active trees per workspace | 10 | Bounds demand and refresh work |
| `MaxActiveGoals` | 100 raised to 200 | Tree goals count towards it (G12); the change updates `TestTheLimitsOfGoalsAndAnUnknownWorkspace` |

A tree over a limit is refused before anything is written, naming the limit and the node that crossed it. "Build with prerequisites" never truncates silently.

### 4.7 Accepting a buy: the trip return line

1. The pilot picks a buy node, a hub and a trip, and confirms a dialog that shows quantity, hub, the ladder result, its age and the trip. Nothing is written before confirmation.
2. Planning commits the node's open `shopping` suggestion (existing `Commit`, idempotent).
3. Planning asks logistics, through a new consumer-defined `TripLines` port, to add a **return** line with `RequirementRef = planning:{goal}:{line}:{revision}`, the type, the quantity, and a hold that accepts and fits the item (default: the first such hold; the pilot may choose).
4. Logistics makes the call **idempotent per `(trip, requirement_ref, type, leg)`**: a repeat returns the existing line instead of adding one (G6). Check and insert are one transaction under the trip's version guard.
5. A failure after step 2 and before step 4 leaves a committed suggestion with no trip line. The view derives "committed, not on a trip" from `Trips.Delivered(prefix)` (it lists lines with zero delivered), shows it as an exception, and repeating the accept completes it.

The reference is unchanged, so receipt attribution (once per line, cumulative, only raised) needs no change. The line value limit may carry the quoted total in hundredths; it is the pilot's figure, not a price promise.

Which trip: planning lists open trips (not cancelled, not yet in transit) through the port and pre-selects the most recently updated one whose destination label names the hub. Logistics stores labels, not station ids, so the match is by label and the pilot always confirms. L03 does not create trips; the "next Jita trip" of the proof is a trip the pilot already has. Which phases accept a new line is checked in T7 against the logistics rules before the port is written.

### 4.8 What happens to committed suggestions when a node flips

Flipping changes the parent line's policy, which raises its revision. The planner does not touch the old revision's suggestions (ADR 0037, existing `outdated`). Committed suggestions stay.

| Flip | Effect |
|---|---|
| buy → build, nothing committed | The open shopping suggestion of the old revision is superseded; the child goal is created; the line becomes `build`. |
| buy → build, shopping suggestion committed | The committed suggestion and any trip line stay. The goal shows `committed_outdated` for that line and Today names it: "You committed to buy N of X. The plan now builds X." Goods that arrive still count as `received` on the line and reduce `to_build`, so nothing is bought twice. |
| build → buy, child has no plan or a `reserved` or `cancelled` plan | The child goal is cancelled (its committed suggestions stay); the parent line becomes `buy` with a new revision and a new open shopping suggestion. |
| build → buy, child plan `running` or later | Refused with the plan's state. The pilot cancels or finishes the plan in industry first; planning never cancels it. |

**Decision (owner, 2026-12-31) D4: a committed purchase the pilot no longer wants.** **Chosen: Option (a), leave it and flag it; (c) stays a later task. Recommendation adopted.** Options: (a) leave it and flag it; the pilot removes the trip line by hand; (b) refuse the flip while a committed purchase is undelivered; (c) offer an explicit "remove the trip line too" action that calls logistics `RemoveLine` after confirmation (needs a second logistics write port). Recommendation: (a) now, because it matches ADR 0037's "never cancel what the pilot committed"; (c) later.

### 4.9 Price freshness

The market module already classifies an observation as `Fresh`, `Stale` or `Unavailable` against `MARKET__FRESHNESS_LIMIT_SECS` (default 900 seconds). L03 adds no second clock. Rules:

1. Every price shows its observation time and age. A price older than the limit is `Stale`: shown, greyed, with the age.
2. Unknown, unavailable or `not_collected` prices are "no price", never zero.
3. A **cheaper** mark needs build and buy figures that are both complete and both `Fresh`. A stale or partial side removes the mark and the page says which side blocks it.
4. A tree is re-priced on every read; no price is stored. The accept dialog re-reads the ladder at confirmation and shows the figure it saw. Accepting a stale buy is allowed because the quantity, not the price, goes on the trip; the dialog says "price older than N minutes".
5. Only quantities, mode and picks are stored with the tree.

**Decision (owner, 2026-12-31) D5: how strict "cheaper" is.** **Chosen: Option (a), the existing 15-minute limit; T3 measures real price age first. Recommendation adopted.** Options: (a) both sides fresh within the existing limit; (b) allow stale within a separate, longer planning window (for example 4 hours) with the age visible; (c) a per-pilot setting. Recommendation: (a), because it adds no setting and is honest about collection lag. T3 measures how long a first hub price takes after a hold; if collection is slower than the limit in practice, choose (b).

**Decision (owner, 2026-12-31) D2: must a build node have a blueprint the pilot owns?** **Chosen: Option (a), a build node needs an owned blueprint. Recommendation adopted.** Options: (a) yes; a node without one is buy-only with `no_blueprint`; (b) allow a hypothetical ME 0, TE 0 blueprint, marked "not owned", with a cost but no goal creation; (c) (a) by default with a toggle for (b). Recommendation: (a): it matches L01's data and never shows a build the pilot cannot start. Revisit (c) with L04, which needs the same answer for its watchlist.

## 5. The acceptance scenario "build 2 Hulks"

Figures in tests are invented type ids and numbers with the same shape; they are not SDE data or market prices.

1. The pilot opens the build planner for the root product, units 2, with an owned blueprint. The root expands one level: hull, components, minerals.
2. "Build with prerequisites" expands every level up to the limits. Shared parts merge; summed demand is shown per node. Parts that need reactions are leaves marked `no_recipe`.
3. For each node, free stock per group is read; picks at the build location are auto-selected and other locations are shown as advisory. The pilot overrides one pick and it persists across a refresh.
4. Each node shows build cost, job time and the buy cost at each configured hub with volume, age and freshness. Cheaper is marked only when both sides are complete and fresh. An unknown side is never ranked.
5. The pilot flips one component from buy to build; its subtree appears and the totals update.
6. The pilot accepts one buy: dialog, confirm. The shopping suggestion commits and a return line with `planning:{goal}:{line}:{revision}` appears on the chosen open trip. No quantity or type is typed. Repeating the accept adds nothing.
7. After the trip delivers, the receipt reduces `still_to_buy` once through the existing reconciliation.

Task T10 runs this over the real modules in `internal/app`, as `TestThePlannerAcceptanceScenarioAcrossTheRealModules` does for P08.

## 6. Interfaces and module boundaries

Rules from `AGENTS.md`: modules depend on `kernel` and platform packages only; interfaces are defined by the consumer; the composition root in `internal/app` adapts the modules; `go run ./cmd/importcheck .` must print `importcheck: ok`.

New ports declared by **planning** in `planning/application/ports.go` (the consumer defines them; `internal/app` adapts the providers, as `tripDeliveries` does today):

| Port | Methods | Provider (adapted in `internal/app`) |
|---|---|---|
| `Recipes` | `ForProducts(ctx, ws, types) (map[Type][]Recipe, error)`; `Recipe` carries blueprint type, product per run, base seconds, base materials and the pilot's owned ME/TE when any | industry service (new read method, T2) |
| `MaterialMath` | `Need(base, runs, me, modifiersBP) (uint64, error)`, install cost and job time for a node | industry domain functions exposed by the industry service |
| `StockGroups` | `FreeByType(ctx, actor, types) (map[Type][]Group, error)`: free units per group, net of reservations | inventory service (new read method, T4) |
| `HubPrices` | `Ladder(ctx, station, type) (market.DepthQuote, error)`, `Hold(ctx, holder, markets)` | marketdata `DepthReader` and `Demand` |
| `TripLines` | `OpenTrips(ctx, actor) ([]OpenTrip, error)`, `AddReturnLine(ctx, actor, trip, version, NewReturnLine) error`, idempotent per reference | logistics service (new methods, T7) |
| `Volumes` | `Volume(ctx, type) (micro uint64, known bool, error)` | marketdata catalog |

Existing ports (`Availability`, `Forecasts`, `Pickups`, `Plans`, `Trips`) stay. A type that two modules must agree on goes in `kernel` (the hub ladder is already `kernel/market.DepthQuote`); a type only planning uses stays in planning. The `TripLines` write is the first write from planning across a module border. It is limited to one idempotent method on explicit pilot confirmation, and it is the reason for ADR 0046.

No module imports another. T1 to T8 touch `planning`, `industry`, `inventory`, `logistics`, `marketdata` wiring and `internal/app`, each through its own ports. The importcheck run is part of every task's acceptance.

### Persistence and migrations

One shared history in `migrations/postgres/`; new tables carry the module prefix; no applied migration is edited. Planning owns the range 0030 to 0039 and has used 0030 and 0031, so the tree work takes **0032 to 0039**. Industry owns 0040 to 0049 and has used up to 0045, so its product index takes **0046**. The migration runner selects every unapplied version whatever the order (read in `internal/platform/migrate/apply.go`; not run for this design). T2 and T5 each prove it on a database that already holds 0050.

| Table | Purpose |
|---|---|
| `planning_trees` | tree id, workspace, root type, units, build location, version, state; cascades from `accounts_workspaces` |
| `planning_tree_goals` | tree id to goal id, node type, depth, creation order |
| `planning_tree_picks` | per node pilot override of a stock group, with the free units it was made against |
| `planning_tree_settings` | per workspace hubs (≤ 8), valuation hub, optional hauling rate in hundredths per m³ |
| `planning_lines` (altered) | policy check allows `build`; `build_goal` column names the child goal |

Every table references `accounts_workspaces ON DELETE CASCADE`, every query filters on the workspace, and `PlanningEraser` is extended with its test. SQL goes through the checked-SQL manifest (`sql/`), regenerated in the same task.

### Routes and contracts

New routes under `/api/v1/planning/trees`: preview (no write), create, get, flip node, set pick, accept buy, cancel; settings under `/api/v1/planning/settings`. Each is added to `contracts/http/routes.csv` and the OpenAPI file with its test in the same commit ([ADR 0041](../../adr/0041-go-contracts-and-wire-forms.md)). Every mutation needs the session and the mutation token and carries the tree version. The route tests extend `TestEveryRouteNeedsASessionAndAMutationNeedsTheToken`. The workspace always comes from the session actor; an id in a request is never proof of ownership.

## 7. ADR needed

Yes: [ADR 0046, Build tree on the planning module](../../adr/0046-build-tree-on-the-planning-module.md), drafted with this change and **Accepted** by the owner on 2026-12-31. Its decisions: the tree lives in `planning`, not in a new module; the `build` policy and the fourth amount `to_build`; the single idempotent write from planning to logistics; and the goal mapping (D1, decided). No new infrastructure is introduced, so no infrastructure ADR is needed. T5 adds an amendment note to ADR 0037 for its "planning reads and never writes" sentence.

## 8. Owner decisions

Decided by the owner on 2026-12-31. No decision is open. The owner also accepted the engineering defaults below.

| ID | Question | Decision |
|---|---|---|
| D1 | One goal per tree (A), per built node (B), or per built node plus a tree row (C) | C: tree row plus one goal per built node |
| D2 | Must a build node have an owned blueprint | Yes (a) |
| D3 | Stock away from the build location: advisory (a), outbound line (b), fifth amount (c) | (a) advice only |
| D4 | Committed purchase when a node flips to build: leave and flag (a), refuse (b), offer to remove the trip line (c) | (a) leave and flag |
| D5 | "Cheaper" needs both sides fresh within the existing limit (a), a longer planning window (b), a setting (c) | (a) existing 15-minute limit; T3 measures real price age first |

Engineering defaults accepted by the owner on 2026-12-31 (depth 8, 150 nodes, 30 built nodes, 10 trees per workspace, active-goal cap 200): the limits in §4.6, the merge of shared parts, the integer and rounding rules, and the pick order of §4.3.

## 9. Test-first implementation plan

Each task is one thread. Each starts with a failing test, then the minimum code, then refactor. Each ends with `gofmt -l .` empty, `go vet ./...`, `go run ./cmd/importcheck .`, `go test -race -count=1 ./...` on throwaway containers, `bash scripts/check-docs.sh`, and the document updates it names. This change starts none of them.

Order: D1 to D5 are decided. T1 to T4 can run in parallel. T5 needs T1. T6 needs T1, T2, T4 and T5. T7 can run beside T5. T8 needs T6 and T7. T9 needs T8. T10 is last.

**T1. Pure tree and cost rules (`planning/domain`).** Tests first: table cases in new `contracts/cases/planning-tree/*.json` (expansion, merge of shared parts, depth, node and build limits, cycle, runs and surplus, build-versus-buy cost, ladder walk with truncation, unknown propagation, cheaper marker, freshness gate, hauling rounding) read by `domain/tree_cases_test.go`; property tests for overflow (no wrap, `too_large`), sums and merge-order independence; four-amount partition cases added to `planning-rules`. Acceptance: all pass with `-race`; no I/O or clock in the package; `go test ./internal/parity` unchanged.

**T2. Industry: recipes by product (`industry`).** Tests first: `RecipesFor(types)` returns recipes with materials, time and the pilot's owned ME/TE; an unknown type returns none; two recipes for one product order deterministically. Migration `0046_industry_sde_product_index.sql` (index on `product_type_id`). Acceptance: pgstore tests on a database that already holds 0050 apply 0046; the checked-SQL manifest is regenerated; industry docs updated.

**T3. Hub reads and demand (`marketdata` wiring in `internal/app`).** Tests first: with a fake ESI, a tree's holds register each `(region, type)` once however many hubs share a region; release removes them; `Reconcile` rebuilds them after a Redis wipe; a structure hub answers `unknown_location`. Records how long a first price takes after a hold (input to D5). Acceptance: `internal/app` e2e passes; demand rows match.

**T4. Inventory: free stock by type (`inventory`).** Tests first: `FreeByType` returns groups across locations net of reservations by other plans and trips; reserved units never appear free; another workspace sees nothing. Acceptance: inventory conformance tests extended; an amendment note on ADR 0030.

**T5. Planning schema, policy `build` and `to_build` (`planning`).** Tests first: migrations 0032 to 0039 apply on a migrated database; `build` lines partition with `to_build`; the three-amount contract and every old case still hold; `TestTheLimitsOfGoalsAndAnUnknownWorkspace` updated for 200 goals; the eraser removes tree rows and only the workspace's. Acceptance: pgstore tests, SQL manifest, the `to_build` field in the contract file, ADR 0037 amendment note.

**T6. Planning tree use cases (`planning/application`). Built 2026-12-31; see the [ADR 0046 amendment](../../adr/0046-build-tree-on-the-planning-module.md#amendment-tree-use-cases-t6-2026-12-31).** Tests first: preview writes nothing; create makes goals leaves-first and one tree row; refresh gives build, stock-pick and receipt positions; an override persists and drops when its evidence changes; each flip rule of §4.8; a port failure fails the refresh and shows no guess; version conflicts. Acceptance: pgstore and application tests; Today attention items for outdated tree commitments.

**T7. Logistics: open trips and idempotent return line (`logistics`).** Tests first: adding the same reference twice leaves one line; a line on a cancelled or wrong-phase trip is refused; a hold that cannot fit or an unknown volume is refused with the existing messages; concurrent adds are decided one after the other. Acceptance: logistics store tests; the `TripLines` adapter compiles in `internal/app` with a compile-time assertion; an amendment note on ADR 0032.

**T8. HTTP routes and contracts (`planning/adapters/web`).** Tests first: every route needs the session and, for mutations, the token; a foreign workspace id answers not found; error codes are stable; envelopes match the contract files. Acceptance: `contracts/http/routes.csv`, the OpenAPI file and the `internal/app` envelope test updated in the same commit; the web API document updated.

**T9. Web page (`apps/web`).** Tests first per `docs/development/frontend.md`: tree rendering from fixtures, side-by-side figures, unknown shown as unknown, stale greyed, the accept dialog, empty and error states. Acceptance: the test and build commands in that document pass; the page follows `DESIGN.md`.

**T10. End-to-end "build 2 Hulks" and documentation.** Tests first: `internal/app/l03_build_planner_e2e_test.go` over the real modules runs §5 steps 1 to 7 with fixture data, including a replay of the accept. Acceptance: passes with `-race`; `docs/project-status.md`, the expansion roadmap, the production-loop design and the personal-modules note record L03 as built and point here; the limitations (no reactions, hauling off by default, advisory stock elsewhere) are listed.

## 10. Not in L03

Reactions and invention recipes, creating trips, outbound lines for stock elsewhere (D3 b), removing trip lines (D4 c), profit ranking (L04), stockpile targets (L05), and any trading or placing of orders in game. The planner proposes, the pilot confirms, and nothing is bought or sold.
