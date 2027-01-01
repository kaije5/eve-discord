# Production loop (L01–L05) · design

**Status:** proposed 2026-12-23, from a brainstorm with the owner; awaiting the owner's approval. Once approved it is added to the [expansion roadmap](../../product/expansion-roadmap.md) as a new stage. Each L item then gets its own design, ADR and plan, as P01–P09 did. These are plans, not shipped features.

## Intent

A pilot should open EVE Companion and see straight away what needs doing across everything they run: production, planetary industry (PI), stock, trips and money. Today each module works on its own: industry has no page, PI only sends reminders, and nothing connects industry, PI, planning and finance. The production loop connects them:

> a goal or a profitable idea → a build plan → stock, jobs, PI and trips supply it → finance shows the result

The owner's words: "something you open and immediately you see what should be done", "all modules talk to each other", "a harmonious system".

## Decisions made with the owner

1. **Two ways in, one plan.** The pilot usually starts from *what I want to build*; sometimes from *what is profitable right now*. Both are offered. A profitable idea the pilot picks becomes a normal goal in the same planner, with the same reservations and trips. There are never two separate planning paths.
2. **A "Today" home page with three bands, most urgent first:**
   - **Needs you now:** something breaks or costs ISK if ignored (extractor expiring, job finished but not delivered, contract deadline).
   - **Blocked goals:** a goal is stuck on something the pilot can fix, with the options beside it (for example, buy at a hub or build it, with both prices).
   - **Worth a look:** optional opportunities, kept apart so they never bury urgent items.
3. **Fill in from EVE; ask only what EVE cannot tell us.** Recipes, blueprints (ME, TE, runs), jobs, assets, skills, standings, cost indices and prices come from ESI and CCP's static data (SDE). Manual entry stays available as an override, never as the default. Each feature still requests its ESI scope only when the pilot enables it.
4. **Settings are grouped into clear categories, and every option has an information bubble** that says what it does and what it changes. This becomes a frontend rule for every page.
5. **The profit finder starts with building for profit.** Hauling between hubs and "sell smarter" are later ideas, not part of this stage.
6. **The profit finder covers owned blueprints plus a watchlist** the pilot adds to by hand. It does not scan every buildable item, so market data stays collected once per region and item ([ADR 0008](../../adr/0008-market-subscription-dedup.md)) with no bulk market feed.
7. **Order updated by the owner on 2026-12-28.** P08 → L01 → L02 → [Go backend migration G00–G08](../plans/2026-12-28-go-migration.md) → L03 → L04 → L05 (→ L06). Pause product work at L02 until G08 closes. The production loop precedes the corporation stage (C01–C06).
9. **In-game verification:** when L01 lands, the owner compares a blueprint they already own, over one or more production lines, against the in-game install dialog. That comparison is L01's closing check.
8. **Roadmap shape:** a new stage "Production loop" with IDs L01–L05. P08 stays as built and L03 extends it. P10 is absorbed into L04, the same way P01 absorbed W01.

## Goals

- One home page that answers "what needs me, in what order?" across all modules.
- A build planner that expands a blueprint into its full tree. For each part it shows where it comes from (own stock, own build, buy at a hub, expected PI output) and shows build and buy side by side.
- Auto-select stock for a plan, overridable by the pilot.
- A purchase the pilot accepts becomes an import line on a trip with no retyping.
- A profit finder that ranks what the pilot's own blueprints and watchlist can build at a profit, with the inputs of each figure visible.
- Near-zero typing: data the API or SDE can supply is prefilled.

## Non-goals (this stage)

- Scanning the whole market or every buildable item.
- Hub-to-hub trading and "sell smarter" recommendations.
- Reactions, invention and research (still separate later recipes, as [ADR 0034](../../adr/0034-industry-plans.md) states).
- A whole-workspace flow map. L03's goal view shows the flow per goal; a combined map is reconsidered after L05.
- Corporation features (stage C).

## Anti-goals (failure even if it technically works)

- The product turns into a market scanner and the goal-driven plan becomes secondary.
- Anything executes in game, places an order, or cancels a trip or purchase the pilot committed to.
- A forecast, an expected pickup or a finished-but-undelivered job is shown as owned stock.
- An unknown fee, price or quantity is shown or summed as zero.
- A settings page full of unexplained toggles.
- ESI polled per user or per goal for shared market data.

## Constraints

All [shared module rules](2026-12-17-personal-modules.md#shared-rules) and [AGENTS.md](../../../AGENTS.md) apply. **Several characters per workspace** ([PRODUCT.md](../../../PRODUCT.md): one player, several alts): blueprints, jobs, skills, standings and fees belong to a character, so L01 stores them per character and L04 states for each row which character's blueprint and skills it uses. In particular: modules depend only on `kernel` and platform crates; ISK in integer hundredths; every proposed action needs the pilot's confirmation; no new infrastructure without an ADR; least-privilege scopes per enabled feature; stale, unknown, unavailable and zero are distinct states.

## Approaches considered

**Roadmap shape**
- **A. New stage L01–L05 (chosen).** The numbers follow the build order, and each item gets its own design and plan. Cost: a third set of IDs next to P and C. Chosen because P08's spec would need a rewrite anyway and the project already absorbs superseded items (W01 into P01).
- B. Expand P08 and P10 in place and add P11–P13. No new ID scheme, but the numbers stop matching the build order.
- C. A standalone design document with the roadmap unchanged. Dropped: the owner wants the idea in the plan.

**How the Today page gathers items** (architecture proposal, confirmed in L02's ADR)
- **Kernel port implemented by each module (proposed).** A new `kernel` port, say `AttentionSource`, returns typed items for a workspace. A Today service merges them. Authorization stays in services, the web calls one endpoint, and Discord can reuse it for a daily digest. No module imports another.
- The web calls every module's API and merges the results in the browser. Rejected: ten requests per page, ranking logic in the frontend, nothing reusable for Discord.
- A stored feed table written by every module. Rejected for now: a second copy of state that can drift. Reconsider if reading on demand becomes slow.

**Where the profit finder lives:** in `modules/recommendations` (the P10 module), reading industry, market data and planning through kernel ports. Putting it in `industry` would mix "what can I build" with "what should I build".

## Stage items

Each item lists scope, the proof for the pilot, what it depends on, and what its own design must still settle.

### L01 · Fill in from EVE

Extends `industry` ([ADR 0034](../../adr/0034-industry-plans.md), whose "reconsider when" names exactly these triggers) and `platform-eve`.

- **Recipes from the SDE.** Add the blueprints table (manufacturing activity only: materials, products, quantity per run, time) to the existing SDE reader (`crates/platform-eve/src/sde.rs`). `recipe_version` names the SDE build; manual entry becomes an override.
- **Blueprints and jobs from ESI.** `esi-characters.read_blueprints.v1` (original or copy, ME, TE, runs, location) and `esi-industry.read_character_jobs.v1` (live jobs), as grant sync sources like assets. Jobs get their own observation table, reconciled against plans.
- **Install cost.** Use public ESI data (system cost indices from `/industry/systems/`, adjusted prices from `/markets/prices/`) plus the pilot's facility profile (structure type, rigs, tax). The formula is checked against an in-game preview with P07's existing [comparison procedure](../../integrations/industry.md#comparing-with-an-in-game-preview). Unknown parts stay unknown.
- **Skills and standings.** `esi-skills.read_skills.v1` for job time and slots; standings and the Accounting and Broker Relations skills for sales tax and broker fee. Each is optional and the result stays "unknown" without it.
- **Proof:** pick a blueprint you own. The plan arrives prefilled (ME, TE, runs, materials, install cost) and matches the in-game install dialog.
- **Until the owner's in-game comparison has passed** (decision 9; P07's comparison is still open too), material and install-cost figures carry a visible "formula not yet checked in game" label, and L04 shows that label on every row that uses them (my call; P07's spec forbids recommending quantities before previews confirm the rounding).
- **Its design settles:** which facility data ESI can supply versus what the pilot enters once; the exact install-cost and fee formulas and their verification; the job observation model; the refresh cadence and data size of the SDE blueprints table.

### L02 · Today page, module pages, settings rule

- **Today page** with the three bands above, fed by the attention port. First sources: PI extractor expiry (colonies), contract deadlines (contracts), trip state (logistics), finished-but-undelivered jobs (industry), planning exceptions (`GoalView::exceptions`, P08) and sync errors or stale data (grants). Each item carries its band, a due time, a title, the source module, a link to the detail page and the observation time of its data.
- **Pages for industry, colonies and planning.** Their console ports exist; none has a web route yet.
- **Settings rework:** group settings by category (proposal: Account, EVE access, Industry, Planetary industry, Market and hubs, Notifications) with an information bubble on every option. Write the rule into [frontend.md](../../development/frontend.md) and [DESIGN.md](../../../DESIGN.md) so later pages follow it.
- **Proof:** an extractor about to expire appears under "Needs you now" with a link. Once a sync shows it restarted, it leaves by itself.
- **My calls:** an item resolves from evidence (the next sync or a recorded action), not from a "done" click. The pilot may snooze an item; a snooze survives refresh until the evidence behind it changes, the rule P10's spec already sets for dismissals. **Its design settles:** the ranking inside a band, snooze storage, and whether Discord gets a digest in L02 or later.

### L03 · Build planner (extends P08)

**Built 2026-12-31.** Design: [L03 build planner design](2026-12-31-l03-build-planner-design.md); decision record: [ADR 0046](../../adr/0046-build-tree-on-the-planning-module.md); status, evidence and limitations (no reactions, hauling off by default, advisory stock elsewhere, facility bonuses not applied to material need, names pending): [project status](../../project-status.md#l03-build-planner--built-awaiting-owner-review-2026-12-31). The text below is the scope as approved; the design settles the points it lists at the end.

P08 already provides goals, the needed-now / expected-locally / still-to-buy split, commit-but-never-cancel suggestions, trip references and the industry plan link. L03 adds:

- **Build tree.** Expand a goal's product through the SDE recipes into all levels ("build with prerequisites"). Lines are no longer typed by hand. Cycles stay refused (P08).
- **Stock, build or buy for each part.** For every part, show the cost of building (materials, install cost, time) and of buying at each configured hub. Show both side by side and mark the cheaper one. The pilot picks; expanding a part into "build" adds its subtree.
- **Auto-select stock.** Proposal: prefer stock at the build location, then the location needing the fewest trips. Respect existing reservations ([ADR 0030](../../adr/0030-inventory-and-reservations.md)); the pilot can override any pick. Only inventory decides availability.
- **Hub comparison.** Station-specific prices at a configurable hub list (default Jita, Amarr, Dodixie, Rens, Hek), from shared market data. Show volume and the destination; an ISK-per-m³ hauling rate is an optional setting, and without it hauling cost shows as not counted.
- **Accept becomes an import.** Accepting a "buy" creates the trip return line with the planning reference P08 already defines (`planning:{goal}:{line}:{revision}`), after the pilot confirms.
- **PI as a source.** Colony forecasts feed "expected locally" as in P08, never as owned stock.
- **Flow per goal:** the goal page shows the tree with each part's source and state (in stock, reserved, building, on a trip, expected from PI, to buy). This is the "visualize our movements" view, per goal.
- **Proof:** "build 2 Hulks" expands the full tree, auto-picks stock, shows build versus buy for each part, and one accepted purchase appears on the next Jita trip with no retyping.
- **Its design settles:** tree depth and size limits, how a tree maps onto P08's goals and lines (one goal per tree, or one per built node), what happens to committed suggestions when a node flips from buy to build, and the price freshness rules.

### L04 · Profit finder (absorbs P10)

**Designed 2027-01-01; the backend (T1 to T8) and its acceptance run (T10) are built, the page (T9) is built too.** The acceptance run and its figures: [T10 figures](2027-01-01-l04-profit-finder-design.md#t10-measured-figures), [ADR 0047 amendment T10](../../adr/0047-profit-finder.md#amendment-t10-acceptance-run). Design: [L04 profit finder design](2027-01-01-l04-profit-finder-design.md) (owner decisions D1 to D4 at its top); decision record: [ADR 0047](../../adr/0047-profit-finder.md), Proposed. The design settles the points listed at the end of this section: the watchlist holds at most 50 items inside a cap of 100 evaluated products and 600 region-item markets; prices are read on every request and never stored; combined trips and surplus exports stay in L06. It places the finder in `modules/planning`, not `modules/recommendations`, and the ADR says why. The text below is the scope as approved.

- **What it checks:** every blueprint the pilot owns (from L01) plus a watchlist they add to by hand.
- **Cost per run:** materials at the cheapest configured hub, or from own stock valued at what it would sell for (owned inputs are not free; P07's spec already asks for this), plus install cost, sales tax and broker fee. Unknown parts are marked; a row with an unknown cost is never ranked as profitable.
- **Sale price:** both "sell instantly to buy orders" and "list a sell order", per hub.
- **Ranking:** ISK per hour of job time by default, margin % beside it; ranking by margin is a setting.
- **One click:** "Build this" turns a row into an L03 goal. "Dismiss" survives refresh until the evidence behind it changes. Every row shows its inputs and why it changed. This is P10's explain / accept-as-draft / dismiss shell.
- **Finance tie-in (my call):** where P09 has realized results for the same product, show the last realized margin beside the estimate.
- **Market data:** demand for product and material prices at the configured hubs goes through the existing idempotent demand holders ([ADR 0021](../../adr/0021-idempotent-market-demand-holders.md)), shared across users.
- **Proof:** the list shows the owned blueprints that build at a profit, with the figures behind each. "Build this" opens a prefilled goal.
- **Its design settles:** the watchlist size cap and the market-data budget it implies, how often prices refresh, and whether combined trips and surplus exports (the rest of P10's spec) belong here or later.

### L05 · Stockpile targets (later)

**Designed 2027-01-02.** Design: [L05 stockpile targets design](2027-01-02-l05-stockpile-targets-design.md) (owner decisions D1 to D5 at its top); decision record: [ADR 0049](../../adr/0049-stockpile-targets.md), Proposed. It places targets in a new module `stockpile`, keeps P03's floor as it is, and reads no market data. The text below is the scope as approved.

Extends P03's stock floors into targets per location ("keep 20k fuel blocks at home"). A shortfall proposes one replenishment (build, buy order, PI or mining) without creating a new proposal per sync. Open market orders (`esi-markets.read_character_orders.v1`) and the mining ledger (`esi-industry.read_character_mining.v1`) count as expected supply, never as stock. Nothing is placed in game. This gets its own brainstorm when it is reached.

### L06 · Combined trips and surplus exports (later)

The rest of P10's ranking: combined trips and exports of delivered surplus (P08 already records exportable surplus), ranked by objective, capacity, value exposure, due dates and data quality. Folded into L04 if L04's design finds it small; otherwise its own item after L05.

## Where the unbuilt P07, P08 and P10 requirements go

No requirement is dropped. Each one has a home (my call, to be confirmed by the owner):

| Requirement (source) | Home |
|---|---|
| Buy versus build using the same market context (P07) | L03: build and buy side by side for each part |
| Opportunity cost of owned inputs (P07) | L03 and L04: own stock valued at what it would sell for |
| Daily exceptions on web (P08) | L02 Today page |
| Private reminders in Discord for exceptions (P08) | L02, or a Discord digest named in L02's design if it is deferred |
| Explain, accept as draft, dismiss until evidence changes (P10) | L04 |
| Rank combined trips and surplus exports (P10) | L06 (later), unless L04's design takes them |
| Suppress stale or infeasible advice; no public notifications or unattended trading (P10) | L04, and L02 for Today items |

## Roadmap and document changes when approved

- [expansion-roadmap.md](../../product/expansion-roadmap.md): add the "Production loop" stage table (L01–L06 with their proofs). Mark P08 "built (PR #43), extended by L03" and P10 "absorbed into L04".
- [personal-modules.md](2026-12-17-personal-modules.md): note at P08 and P10 that L03 and L04 extend or absorb them.
- [PRODUCT.md](../../../PRODUCT.md): name the production loop and the Today page under planned capabilities.
- [project-status.md](../../project-status.md): record the new stage, that it starts after P08 merges, and that it precedes stage C.
- The roadmap places the Production loop stage between the first release (P01–P09) and the corporation stage.

## Left to each item's own design

Module boundaries beyond those named here, ADR numbers, migrations, scopes per item, the exact formulas and their verification, page layouts (through the [impeccable](../../../DESIGN.md) design flow), test plans, and the live checks each item needs.
