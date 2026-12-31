# ADR 0046: Build tree on the planning module

## Status
Accepted 2026-12-31. Decider: the owner (kaije5), who accepted open decisions D1 to D5 of the [L03 design](../superpowers/specs/2026-12-31-l03-build-planner-design.md) as recommended: D1 tree row plus one goal per built node, D2 a build node needs an owned blueprint, D3 stock away from the build location is advice only, D4 a committed purchase is left and flagged, D5 the existing 15-minute freshness limit. It extends [ADR 0037](0037-production-planner.md) and relies on [ADR 0030](0030-inventory-and-reservations.md), [ADR 0032](0032-trips-and-custody.md), [ADR 0034](0034-industry-plans.md) and [ADR 0021](0021-idempotent-market-demand-holders.md).

## Context
L03 expands a product through SDE recipes into a tree of parts, compares building with buying for each part, picks stock, and turns one accepted purchase into a trip return line. P08 already has goals, lines, the needed-now / expected-locally / still-to-buy split, commit-but-never-cancel suggestions, the trip reference `planning:{goal}:{line}:{revision}` and the industry plan link, all in `backend/internal/modules/planning`. Three things do not fit it as it stands. A part that a child plan builds is neither stock, forecast nor purchase, so no existing amount can hold it. Planning is read-only towards other modules (ADR 0037), but accepting a purchase must put a line on a trip. And the tree must live somewhere that other modules need not import.

## Decision
- **The tree lives in the `planning` module**, in its `domain` (pure expansion and cost rules), `application` (use cases) and `adapters` (store, web). It reaches recipes, free stock by type, hub prices, open trips and volumes only through ports that planning defines and `internal/app` adapts. No module imports another; `go run ./cmd/importcheck .` stays the proof.
- **A third line policy `build`** and a **fourth amount `to_build`**. For a `build` line, `needed_now = min(quantity, max(received, in stock))`, `to_build = quantity − needed_now`, and the other two amounts are 0. For every line `needed_now + expected_locally + still_to_buy + to_build = quantity`. Existing lines have `to_build = 0`, so the recorded planning rules and results stay valid; new cases are added to the contract files in the same change.
- **One idempotent write from planning to logistics.** Planning may add a return line with the planning reference to an open trip, only after the pilot confirms, through a narrow port. Logistics makes the call idempotent per `(trip, requirement_ref, type, leg)`. This replaces "planning reads and never writes" in ADR 0037 for this one action. Planning still cannot reserve, consume, buy, cancel a plan or remove a trip line.
- **The tree maps onto goals (D1, decided).** One goal per node set to build, plus a `planning_trees` row that groups them and holds the version, the pilot's picks and the market demand holder. A `build` line names its child goal. Goals of one tree are created leaves-first.
- **Committed suggestions are never touched by a flip** between buy and build. A raised line revision makes the old commitment `committed_outdated` (existing behaviour); a flip to buy is refused while the child plan is running or later.
- **Money is integer hundredths of ISK** with explicit rounding (`Up` for costs); an unknown figure is unknown, never zero; a "cheaper" mark needs both sides complete and fresh against the existing market freshness limit. No price is stored with the tree.
- **Bounds:** depth 8, 150 distinct nodes, 30 nodes set to build, 10 active trees per workspace; `MaxActiveGoals` rises from 100 to 200. A tree over a bound is refused before anything is written.
- **Market demand** uses the existing holder model: `planning:tree:{tree}` holds each `(hub region, type)` once through `Demand.ReplaceHolds`. No new collector, queue or table in another module.
- **Schema:** tables `planning_trees`, `planning_tree_goals`, `planning_tree_picks`, `planning_tree_settings` and the `build` policy in `planning_lines` come from migrations 0032 to 0039 (planning's own range). Industry's product index takes 0046 in its range. No applied migration is edited.

## Alternatives
- **A new `buildplanner` module.** Cleaner name, but it would need kernel types for goals, lines, suggestions and receipts, or copies of them, and would split the one source of "what is still to buy" in two. Rejected.
- **Fold built parts into the lines of one goal (option A of D1).** Smallest change, but a built part has no goal, so no industry plan link, receipts or suggestions of its own, and a wide tree overflows 50 lines. Kept as an option in D1, not recommended.
- **Count a built part as `expected_locally`.** Reuses an amount, but ADR 0037 and ADR 0035 say a forecast is never stock and never owned; a job's output is neither. Rejected; a fourth amount says what it is.
- **Planning writes through a general logistics client.** Convenient, and it would let planning change anything on a trip. Rejected for one named, idempotent method.
- **Reserve stock for tree nodes.** Would stop two goals counting one stack, but industry already reserves at plan creation and a second reservation owner double-holds inputs (ADR 0037 rejected the same idea). Rejected; nodes read availability and compete in creation order.
- **Store prices with the tree.** Faster to show, but a stored price is a stale price. Rejected; the tree is re-priced on every read.
- **A new infrastructure component for pricing.** Not needed; the shared market holders and depth ladders exist. Rejected.

## Trade-offs
- A fourth amount touches the wire form of a line and the planning contract cases, for the sake of a state that is otherwise misnamed.
- The tree needs more goals than P08 had; `MaxActiveGoals` doubles, which raises refresh work per workspace. The per-tree bounds keep it finite.
- "Cheaper" is withheld for stale or partial prices, so the page marks fewer parts than a looser rule would.
- Matching a trip to a hub is by destination label, because logistics stores labels. The pilot confirms the trip every time.
- Stock at another location is advisory (D3 option a), so the planner can show a part as to-buy while another location holds it.

## Consequences
- Planning gains one write port and logistics gains an idempotent return-line method; both have tests that fail first and a compile-time assertion in `internal/app`.
- Industry gains a read of recipes by product and an index; inventory gains a free-by-type read. Neither gains a new import.
- The goal page can show each part's source and state (in stock, reserved, building, on a trip, expected from PI, to buy) from existing evidence.
- Reactions and invention are not in the imported SDE tables, so parts that need them are buy-only leaves until a later change imports them.
- ADR 0037, ADR 0030 and ADR 0032 get amendment notes in the tasks that change them; none is rewritten.

## Reconsider when
- The owner chooses option A or B for D1, or a fifth amount for stock elsewhere (D3 c): revise the decision on schema and amounts.
- Measured hub price age regularly exceeds the freshness limit, so "cheaper" is rarely shown: revisit D5.
- A tree of 30 built nodes makes refresh slower than the page can bear on the target host: revisit the bounds or move refresh to a job.
- Another module needs the same write into logistics: replace the single port with a shared kernel port.
- Reactions or invention recipes are imported: revisit the leaf rule for `no_recipe`.

## Amendment: tree use cases (T6, 2026-12-31)
Built in `planning/application` (`Trees`: `Preview`, `Create`, `Get`, `Flip`, `SetPick`, `ClearPick`, `AcceptBuy`, `Cancel`, `Settings`, `SetSettings`, `RestoreHolds`) and `adapters/pgstore` (`ApplyTree`, `Trees`, `WritePick`, `DropPicks`, `Settings`, `PutSettings`, `ActiveTrees`). The calls that the design left open:
- **A tree is its set of built nodes.** `planning_tree_goals` is the state; every read expands the tree again from the root and that set, so a part that stopped being buildable shows as bought and the goals are not guessed. A flip expands the tree again with the new set and writes the difference in one transaction (`ApplyTree`): new goals leaves first, edits of the goals whose units or inputs changed, cancels of goals no longer built. A goal that did not change is not touched, so its line revisions and version stay. A line the pilot set to `wait` keeps its policy.
- **Stock pick key.** One override per node, as T5 stored it. An automatic pick may name several groups (the build location first, then the most free units, then the lowest location); an override names one group and replaces them. A group is not a second key: a pilot who needs two groups for one part takes the automatic pick. A pick away from the build location is advice (D3) and never counts as needed now. An override is dropped by the next read when its group has fewer free units than when it was chosen, or is gone; more free units never drop it.
- **Creation order.** Goals of one tree are created in one millisecond; the snapshot order is `created_at`, then the goal's place in its tree, then the id, so leaves are claimed first whatever the ids are.
- **Cancel and flip to buy.** Cancelling a tree cancels its active goals and keeps committed suggestions, receipts and trip lines; it never touches an industry plan. Flipping to buy is refused with `ErrPlanStarted` while a goal that would be dropped has a plan that is running, finished or delivered, or is itself completed; a plan that only holds inputs does not stop it.
- **Accepting a buy** commits the shopping suggestion of every goal that needs the part (a part used by two built parts has two lines and two references), then adds one return line per suggestion through `kernel/trips`. The delivered-lines view lists a line with nothing delivered, and the accept reads it before adding, because logistics refuses a repeat of a line once the trip is in transit. The default hold is the first that takes the item; logistics' own sentence reaches the pilot when none fits.
- **Market holds.** `hold` runs after a create, a flip, a cancel and a change of the hub settings; a failure is logged and the tree stays. `RestoreHolds` runs at start (after market data's `Reconcile`), because `Reconcile` rebuilds schedules from stored holders and does not recount them. The account eraser releases the holders of the workspace's trees before it deletes their rows.
- **Prices.** Every read prices the tree again; nothing is stored. A built part costs its materials plus its install cost: a part built by its own goal at its share (rounded up), units free at the build location at the best bid of the valuation hub, the rest at the cheapest hub that is complete. The install cost and job time come from an optional `Installs` port; **industry has no read of them without a plan, so the port is not wired and every build figure is unknown with `no_facility_profile` until it is**, which means no "cheaper" mark is shown yet. Material needs use blueprint ME only; facility bonuses are not applied. A part that is bought shows its offers and no build figure. Hub settings have no default: a workspace that saved none has no hubs and shows `no_hub`.
