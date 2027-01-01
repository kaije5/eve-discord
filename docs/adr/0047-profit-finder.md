# ADR 0047: Profit finder on the planning module

## Status
Proposed 2027-01-01. Waits for the owner's answers to D1 to D4 of the [L04 design](../superpowers/specs/2027-01-01-l04-profit-finder-design.md#0-owner-decisions): D1 a watchlist item is priced with an assumed blueprint and can never open a goal, D2 the ranking uses the instant sale into buy orders, D3 a material is stock or a hub purchase with no component expansion, D4 at most 600 region-item markets and 100 evaluated products per workspace. Each is recommended as written; the decision below assumes them. It extends [ADR 0046](0046-build-tree-on-the-planning-module.md) and relies on [ADR 0021](0021-idempotent-market-demand-holders.md), [ADR 0030](0030-inventory-and-reservations.md), [ADR 0036](0036-finance.md), [ADR 0038](0038-fill-in-from-eve.md) and [ADR 0039](0039-today-attention-port.md).

## Context
L04 ranks what a pilot can build at a profit: the blueprints they own plus a hand-made watchlist. It absorbs P10's explain, accept-as-draft and dismiss shell for builds. Every figure must be exact ISK in integer hundredths; an unknown part stays unknown and the row is never ranked; a price older than the market limit never ranks; every row carries "formula not yet checked in game" until the owner's in-game comparison is recorded. The finder must not place orders, start jobs or move items, and it must not poll ESI per user or per row.

L03 already holds the rules L04 needs: `Figure` with its unknown, partial and complete states, the ask-ladder walk, stock valuation at the best bid, hauling, the freshness gate and the market holders, in `planning/domain` and `planning/application`. The production loop design sketched L04 in a separate `modules/recommendations`. Three things do not fit as they stand: the finder needs a sale-side walk, fees, job time and ranking (new rules); it needs owned blueprints, skills and fee rates per character, a batch ladder read, a finance read and a holder for its own markets (new ports); and it needs somewhere to keep the pilot's own choices (watchlist, hidden blueprints, dismissals, settings).

## Decision
- **The finder lives in the `planning` module**: pure rules in `planning/domain/profit*.go`, use cases in `planning/application/profit*.go`, store and routes in `planning/adapters`. It calls L03's rules directly and forks none. Modules stay independent; `go run ./cmd/importcheck .` stays the proof. The production loop's `modules/recommendations` is not created. This departs from the sketch in the production loop design and is recorded here for that reason.
- **Shared pricing moves inside `planning`, not to `kernel`.** The unexported `cheapest` and `mustTotal` become exported domain functions, and the memoizing ladder, hauling and offers reader becomes one `quoteBook` in the application layer used by the tree pricer and the finder. The change keeps behaviour and is guarded by the existing L03 tests. The tree (`Expand`, `Compare`, `Verdict`) is not touched and not used.
- **A batch is the unit of evaluation.** One job of R runs (default 10, 1 to 1,000, limited by copy runs left). Materials are exact needs at the blueprint's ME, taken from free stock at the build location (valued at the best bid of the valuation hub) and otherwise bought at the cheapest hub by walking the ask ladder (D3 a: one level, no component expansion). Install cost and job time come from industry for the blueprint owner's character. Exposure is the ISK invested in the batch.
- **Sale side mirrors the buy side.** A new `SellBids` walks the bid ladder for the batch's units; a short ladder is partial and never extrapolated. Instant sale pays sales tax; a listed order at the lowest ask pays sales tax and broker fee. Fee rates come only from the owning character's skills and standings; without them the rate and the row are unknown. **The ranking uses the instant sale (D2 a)**; the listed price is a second figure and a setting.
- **Ranking.** Objectives: profit per hour (default), margin, profit per m³, batch profit. A row is ranked only when every part is complete and fresh, the objective's figure is known and profit is above zero. Unknown, partial, stale, loss and filtered rows go to their own named groups. Order is total: the objective figure, then batch profit, then product type id.
- **Money.** Integer hundredths (`money.Price` for costs, `money.Amount` for signed results); adds and multiplies through the checked functions; `P × 3,600`, `P × 10,000`, `P × 1,000,000` through `MulDiv` with 128-bit intermediates; costs and fees round up, ratios round down; an overflow is `too_large` and the row is unranked; no floats in any money path, including the sort.
- **The formula label is data.** While `FormulaStatusOf(configured)` is `NotYetChecked`, every row that uses a material need, install cost, job time or fee carries `formula` and `label` in the wire form and the page shows a banner. The finder keeps ranking and keeps "Build this" (as L03 does); material need uses ME only, so the cost is never under-stated.
- **Nothing is stored that can go stale.** The list is computed on every read from the ports. Stored: the watchlist (with an assumed ME and TE for a blueprint the pilot does not own, D1 b), hidden blueprints, dismissals, settings and a last-seen row per product that exists only to show what changed. A dismissal ends when the structure fingerprint changes or the objective figure reaches 1.5 times its dismissed value.
- **Market demand** uses the existing holder model: one holder `planning:profit:{workspace}`, replaced whole through `Demand.ReplaceHolds`, holding each `(hub region, type)` once for every product and material of the evaluated rows. Capped at 600 markets and 100 products (D4 a), default one hub (the valuation hub), at most three. Candidates are ordered watchlist first, then blueprint type id; those that do not fit are listed as "not evaluated". No new collector, queue or table in another module.
- **Ports** defined by planning and adapted in `internal/app`: `OwnedRecipes` and `Selling` (industry), `HubPrices` extended with a batch `Ladders`, a generalized `Hold(holder, hubs, types)` and `Baselines` (market data), `Realized` (finance). `Installs` gains the character. All are reads except the holder, which is the existing demand mechanism. No module gains an import.
- **"Build this" opens the L03 planner** with the product and units filled in. It creates nothing; creating the tree is the pilot's confirmation on the existing page. The finder has no write path into another module.
- **Schema:** migration `0038_planning_profit.sql` (planning's range has 0038 and 0039 free) creates `planning_profit_settings`, `planning_profit_watch`, `planning_profit_hidden`, `planning_profit_dismissals` and `planning_profit_seen`. No applied migration is edited.
- **Routes** under `/api/v1/planning/profit` (list, row, watch, hidden, dismiss, seen, settings), Go-only in the parity guard, in `routes.csv` and the OpenAPI file.
- **Not built in L04:** trading or any game action, reactions and invention, component expansion, a Today item or Discord message, combined trips and surplus exports (L06), a market scan.

## Alternatives
- **A new `recommendations` module (the production loop sketch).** Matches the module name and keeps "what can I build" apart from "what should I build". It needs the cost rules in `kernel` or copied, a kernel port to pass a row to the planner, and a second hub list. The L03 package would lose its own rules for a module that has one caller. Rejected for now; revisit when L06 arrives (see below).
- **Move `Figure`, the ladder walks and the freshness gate to `kernel` now.** Clean if a second module needs them. Nothing does; the move would touch every L03 file and test for no reader. Rejected; do it when a second module needs them.
- **Precompute rows in a job and store them.** Fast to read, but a stored price is a stale price, a job is a new moving part, and the results table needs a rule for when it is valid. Rejected; the read is bounded and measured (T7), and a process-local cache is the named remedy if the benchmark fails.
- **A Redis cache of the computed list.** Allowed by the architecture (cache, rebuildable) but adds a key scheme and invalidation for a list that one pilot reads. Rejected until measurement shows a need.
- **Expand components into sub-builds for every row (D3 b).** More accurate for ships; every row becomes a tree, demand multiplies by the tree size and the page stops being a small sum. Rejected for L04; "Build this" gives the per-part comparison for one product.
- **Rank by the listed price, or the higher of the two (D2 b, c).** Higher numbers, but they rest on a guess about how long a listing takes to sell. Rejected as the default; available as a setting.
- **Rank rows with an unknown fee at the base rate.** Would show more ranked rows. It is a guess that can rank a loss as a profit. Rejected: unknown stays unknown, and the row shows profit before fees, labelled.
- **Hide unranked rows.** A shorter list, but the pilot could not tell "not profitable" from "we do not know". Rejected: every unranked row is in a named group with its reason.
- **Scan the whole market or every buildable item.** Rejected by the production loop design (decision 6) and by the ESI budget.
- **A separate hub list per row or the tree's hub list.** The tree's list allows eight hubs and would multiply demand. The finder keeps its own list of at most three.
- **Allow "Build this" only when the formula is checked.** Safer wording, but L03 already lets a pilot create trees with the label, and the label and conservative need already carry the caveat. Kept as an engineering default the owner can veto.
- **A Today item for the best rows.** Fits "Worth a look", but Today reads every source on each load and the finder computes on read. Rejected for L04; revisit with a cached top row.

## Trade-offs
- The planning module grows. Its packages already separate the tree, the goals and the store, and the split point is named below.
- Rows are evaluated alone, so the profits of several rows cannot be added; the page says so and shows no total.
- One-level materials can make a ship look worse or better than a tree would; the row names the parts that have a recipe.
- A short stored ladder (ten levels) makes a large batch partial and unranked although the market might absorb it; the batch setting and the absorbed-units figure are the way out.
- Withholding ranking for stale, partial and unknown rows shows fewer ranked rows than a looser rule would; it never shows a wrong one.
- The finder is the largest requester of market data so far; D4 caps it, and the cap is a constant that a measurement, not a feeling, should move.
- Reading the whole list on every request costs time; a benchmark with a target decides whether a cache is needed.
- Ranking on a formula the owner has not yet checked in game, with the label on every row, is a judgement (section 9 of the design). The bias of the material rule is towards under-stating profit.

## Consequences
- Planning gains ports `OwnedRecipes`, `Selling` and `Realized`, a batch `Ladders` and `Baselines`, a generalized holder and an extended `Installs`. Industry gains a list of owned candidates and a rates-and-time read for a character; market data gains a batch ladder read and a baseline read; finance gains a last-resolved-sale read. Each has tests that fail first and a compile-time assertion in `internal/app`. No module gains an import.
- The L03 tree pricer is refactored onto shared helpers with no change in results; the L03 cases and e2e are the guard.
- Five tables and one migration; the account eraser is extended and tested.
- Eleven routes (list, row, watch add and remove, hide and unhide, dismiss and restore, seen, settings read and write) are added to the contract files; the parity guard lists them as Go-only.
- The ESI budget gains a named consumer with a hard cap.
- The owner sees the unchecked-formula label on every row until the in-game comparison is recorded.
- Until the owner answers D1 to D4, tasks T2, T6, T7 and T9 of the plan wait; T1 and T3 to T5 do not.
- L06 (combined trips and surplus exports) stays a later item; this ADR says nothing about it except that it can reuse the same rules.

## Reconsider when
- The owner chooses a different answer to D1 to D4: revise the decision on the watchlist rule, the ranking basis, the material basis or the budget.
- A second module needs the cost rules (L06, corporation features): move `Figure`, the ladder walks, the freshness gate and the profit rules to `kernel` with an ADR, and consider a separate module.
- The planning module's application package passes a size the owner finds hard to read, or L06 lands: split the finder into its own module then.
- The benchmark of T7 misses its target on the target host: add the process-local cache; if that is not enough, consider a stored results table with its own validity rule.
- Measured collection shows the 600-market cap is too tight or too loose: change the constant with the numbers in hand.
- Only ten ladder levels are stored and batches are often partial: store more levels (a market data decision) or let the batch shrink to what the ladder absorbs.
- The owner records the in-game comparison: the label goes away and rows are then "checked"; revisit whether "Build this" should ever be withheld.
- Reactions or invention are imported: revisit the candidate rule.
- The owner wants a Today item for the best rows: add a source that reads a cached top row.
- Material need starts to apply facility bonuses (lifting the L03 limitation): recheck that the row's cost is still never below industry's own plan.

## Amendment T2: details of the pure rules fixed
Added 2027-01-01 with the pure rules in `planning/domain/profit.go` and `profit_rank.go`. The design left these open; the cases in `contracts/cases/planning-profit` now pin them.
- **Zero profit is not ranked** and goes to the "loses" group (profit of zero or less). The page wording for that group should say "loses ISK or breaks even".
- **Gate order** for the first failing gate: waiting, unknown profit (cannot tell), partial, stale, loses, an unknown figure that the objective or a filter needs (cannot tell again), filtered. A known loss therefore needs no job time or volume.
- **Unranked list order:** cannot tell, stale, partial, waiting, loses, filtered, not evaluated, then product type id.
- **Dismissal return:** a changed structure fingerprint always returns a row. A rise of the figure to 1.5 times, or a figure that was not positive when dismissed, returns it only when the row is ranked now, so a stale price never brings a row back as good news.
- **Reasons added** to the design's list: `no_volume` (profit per m³ needs a volume) and `no_investment` (a margin needs a cost above zero); filter reasons `below_min_margin` and `over_exposure_cap`. `too_large` covers every overflow.
- **Missing rates:** the listed basis needs both the sales tax and the broker rate, the instant basis only the sales tax. A missing rate makes fees, net and profit unknown with `no_fee_rate`; `BeforeFees` (gross minus hauling) stays known and is never ranked.
- **Hauling out** is counted on the units the ladder absorbed, as the sales tax is.
- **Names:** the finder's ranking setting is `RankPolicy`, because `Policy` is the build tree's goal policy.
- **Listed net is not exactly monotone in the ask (found by CI on PR #103).** The listed basis pays sales tax and broker fee, each a separate charge rounded up on its own. Two ceilings can make a fee pair rise by 2 hundredths when the gross rises by 1, so a higher ask can lower the net by 1 hundredth (1,424.52 nets 1,141.04 and 1,424.53 nets 1,141.03 at 1,203 bp tax and 787 bp broker fee). The rule is kept, because rounding the two fees together would understate fees. The true bound, proved in the test over random inputs and pinned by the counterexample: with the two rates together at most 100 %, a higher ask never lowers the net by more than 1 hundredth, and with either rate zero (and for the instant basis, which pays one fee) net is exactly monotone. Ranking is unaffected: the instant basis ranks by default (D2 a), and the listed figure is shown beside it.
