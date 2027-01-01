# L04 profit finder: design

Status: design only, 2027-01-01. No production code in this change. Four decisions (D1 to D4, section 0) wait for the owner; everything else is an engineering default listed in section 10. [ADR 0047](../../adr/0047-profit-finder.md) is **Proposed**.

Sources: [production loop design, L04](2026-12-23-production-loop-design.md#l04--profit-finder-absorbs-p10) (scope, decision 9 about the "formula not yet checked in game" label), the P10 text in [personal modules](2026-12-17-personal-modules.md#p10--recommendations), [L03 build planner design](2026-12-31-l03-build-planner-design.md) and [ADR 0046](../../adr/0046-build-tree-on-the-planning-module.md) with its amendments, [ADR 0021](../../adr/0021-idempotent-market-demand-holders.md), [ADR 0030](../../adr/0030-inventory-and-reservations.md), [ADR 0036](../../adr/0036-finance.md), [ADR 0038](../../adr/0038-fill-in-from-eve.md), [market data](../../architecture/market-data.md), [PRODUCT.md](../../../PRODUCT.md). The code was read on `main` at `13bdb16`. Paths are relative to `backend/internal/` unless they start with `docs/`.

## 0. Owner decisions

Four questions need the owner. Each has options and a recommendation. Until the owner answers, the design below assumes the recommendation, and the ADR stays Proposed.

| ID | Question | Options | Recommendation |
|---|---|---|---|
| D1 | What blueprint does a **watchlist** item use? (L03 decision D2 said "revisit with L04".) | (a) Only owned blueprints are ever evaluated; the watchlist can only pin or order them. (b) A watchlist item has no owned blueprint: it is priced with an assumed ME and TE (default 0 and 0, editable), labelled "not owned", and it can never open a goal. (c) As (b), and "Build this" is offered on an unowned row too, creating a goal from the assumed blueprint (this reverses L03 D2 for goals). | **(b).** The point of a watchlist is "is this worth buying a blueprint for?". The row is a what-if: it carries the label "blueprint not owned, cost of getting one not included", has no "Build this", and leaves the owned-blueprint rule of L03 (D2) untouched. **Owner decision after T10 (D1 b extended, section 12):** an unowned row borrows one character's skills for fee rates and job time, so it can be priced after fees and ranked; it is still labelled "not owned", still has no "Build this" and can never open a goal. |
| D2 | Which sale price **ranks** a row? | (a) Instant sale into buy orders, tax only. (b) A sell order listed at the current lowest ask, tax and broker fee. (c) The higher of the two. | **(a).** It is the only figure that needs no guess about how long a listing takes to sell, and exposure is then only the cost of the batch. The listed price is shown beside it as a second figure with its own profit per hour, and a setting switches the ranking basis to it. (c) would rank by the more optimistic and less certain number. |
| D3 | What does a **material** cost when the part can itself be built? | (a) One level: a material is taken from free stock (valued at what it would sell for) or bought at the cheapest hub. Components are not expanded. (b) Per part, the cheaper of building and buying, using the L03 tree rules recursively. | **(a).** It keeps every row a small, explainable sum and bounds the work. The row says which materials could be built ("3 parts have a recipe"), and "Build this" opens the L03 planner, which does the per-part comparison on one product at a time. (b) is a follow-up if the owner finds one-level costs misleading for ships; it multiplies the market demand by the tree size. |
| D4 | How much **market data** may the profit finder ask CCP for? A region-item market costs about 6 tokens per 15 minutes of a reserve that fits about 1,900 one-page markets ([market data](../../architecture/market-data.md#polling-cost)). | (a) At most 600 region-item markets per workspace (about a third of the budget) and at most 100 evaluated products. (b) 1,000 and 100. (c) 300 and 50. | **(a).** One hub (the valuation hub) with about 300 distinct items is about 300 markets ([measured by T4](#t4-measured-figures): median 300, p95 326 for 100 random real products), so (a) fits 100 products at one hub, about 100 at two hubs in two regions only when the recipes share many materials, and 40 to 60 at three. The cap is a constant with a test, and T4 measures the real cost before anyone raises it. A larger budget is cheap to change later; a collector starved by one greedy feature is not. |

Not asked, because the production loop design already settled them: the default objective is ISK per hour of job time (the L04 text); the finder covers owned blueprints plus a hand-made watchlist and never scans the market (decision 6); "Build this" turns a row into an L03 goal; a row with an unknown cost is never ranked as profitable.

## 1. Goal and what the pilot sees

**Goal.** Answer "which of my blueprints, and which items I am watching, make the most ISK for the time and money they use, and how sure are we?", with every figure traceable to its inputs. The finder proposes. It places no order, starts no job and moves no item. The pilot confirms every step in the game and on the existing pages.

**The page** is `/app/planning/profit`, next to the build planner. One list, most useful first:

1. **Ranked rows.** One row per product: the product name, which character's blueprint it uses (with ME, TE and runs left), the batch (runs and units), the ISK invested, the sale hub and price basis, net profit for the batch, profit per hour, margin, profit per m³, how many units the market can absorb, and a data-quality badge. The label "formula not yet checked in game" sits on every row while the formula is unchecked. The default order is profit per hour.
2. **Unranked groups, with reasons.** "Can't tell yet" (an unknown part, each named: no price, no skills, no facility profile, no cost index), "Stale" (a price older than the market limit, greyed with its age), "Partial" (the market cannot absorb the batch), "Waiting for first prices" (a new hub or item whose collection has not delivered yet), "Loses ISK", "Filtered out" (by the pilot's minimum margin or exposure cap), "Not evaluated" (over a limit, with the limit named). Nothing is silently dropped.
3. **Row detail** (drawer). Every input: the materials with their quantity at the chosen ME, where each comes from (free stock valued at the best buy order, or the cheapest hub with the ladder walk), the install cost and job time, the ladder used for the sale, each price's observation age, the fee rates and the character they come from, and the last realized margin for this item from finance when one exists. It also shows what changed since the pilot last looked.
4. **Actions.** "Build this" opens the L03 planner with the product and units filled in (the pilot still confirms creating the tree there). "Dismiss" hides a row until its evidence changes. "Watch an item" adds a product to the watchlist. "Hide blueprint" removes a blueprint the pilot never builds from the list, which also frees budget.
5. **Settings** (grouped, each with an information bubble, as the L02 rule requires): objective, price basis, batch runs, hubs, build location, facility profile, minimum margin, a cap on ISK invested. They are described in section 6.

Each row is evaluated **alone** ("if I built this now"). Stock and market depth are not shared between rows, and the page says so. The total of several rows is not a plan.

## 2. What exists and what L04 reuses

### 2.1 L03 exports L04 needs, and what must move

L04 lives in the `planning` module (section 5, ADR 0047), so it calls L03 code directly, not through a port, and **forks nothing**. The table names each piece and whether it is usable as it stands.

| Need | L03 code | State |
|---|---|---|
| A cost that may be unknown, partial or complete, fresh or stale, with reasons | `planning/domain/cost.go`: `Figure`, `CompleteFigure`, `PartialFigure`, `UnknownFigure`, `Sum`, `Scale`, the `Reason` set | Exported, used as is. L04 adds reasons (`no_job_time`, `no_fee_rate`, `no_bids`, `batch_not_absorbed`, `no_blueprint_runs`, `over_limit`). |
| Walk an ask ladder, partial on a short ladder, never extrapolated | `PriceAsks`, `QuoteHub`, `HubOffer` | Used as is for materials. The mirror for the sale side (walk the bid ladder) is new (section 4.3). |
| Own stock valued at what it would sell for | `ValueStock` | Used as is. |
| Hauling in hundredths per m³, off without a rate | `Hauling.Cost` | Used as is; applied to materials in and to the product out. |
| Exact material need with ME | `Materials` port (`planning/application/treeports.go`) over `industry/domain.MaterialNeed` | Used as is. |
| Install cost, stale flag, job time | `Installs` port and `InstallQuote` (`treeprice.go`) | **Must extend**: L03 passes no character, so it returns no job time (ADR 0046, T6b). L04 needs a character and the runs of the batch (T3). |
| Recipes with the owned blueprint's ME and TE | `Recipes.RecipesFor` | **Must extend**: it answers by product type. L04 must list every owned manufacturing blueprint and say which character owns it (T3). |
| Hub ladders | `HubPrices.Ladder` (one read per hub and type) | Used as is in the first cut; **must add** a batch read, because a 100-product list needs hundreds of ladders and one query each is too slow (T4). |
| Market holds | `HubPrices.HoldTree(tree, hubs, types)`: holder key `planning:tree:{tree}` | **Must generalize** to `Hold(holder, hubs, types)` so the finder can hold `planning:profit:{workspace}` (T4). The tree keeps its key. |
| Ladder memo, hauling memo, cheapest hub, cheapest figure | unexported `pricer` in `planning/application/treeprice.go` (`ladder`, `hauling`, `offers`, `cheapest`, `mustTotal`) | **Must move**: `cheapest` and `mustTotal` into `planning/domain` as exported functions; the memoizing reader (ladder, hauling, offers) into one exported `quoteBook` in `planning/application` used by the tree pricer and the finder. Behaviour-preserving, proved by the existing L03 tests (T1). |
| Free stock by type | `StockGroups.FreeByType` | Used as is. |
| Item volumes | `Volumes` | Used as is. |
| Default hubs and the valuation hub | `DefaultHubStations`, `HubCatalog` (fixed station ids, T6c) | Used as is for the finder's defaults. The finder keeps its **own** hub list (D4): the tree's list can hold eight hubs and would multiply the finder's demand. |
| Attention items | `planning/application/attention.go` | Not used in L04 (section 8). |

What **does not** move: the tree (`Expand`, `Compare`, `Verdict`, `BuildOrder`) stays tree-only. L04 does not expand trees (D3 a).

If a second module ever needs these rules, they move to `kernel` then, with an ADR (ADR 0047, reconsider). Moving them now, for a module that does not exist, would break the L03 package for no reader.

### 2.2 Neighbours

| Need | Capability | Gap |
|---|---|---|
| Owned blueprints | `industry.BlueprintView` (`Kind`, `RunsRemaining`, `CommittedRuns`, `ME`, `TE`, `Owner`); L01 observed blueprints per character | A list of all owned, manufacturing-capable blueprints with their recipes in one read (G1). |
| Recipes | `industry_sde_recipes`, `_materials`, index on product (0046) | None. |
| Job time | `industry/domain.JobSeconds(base, te, facilityBP, industry, advancedIndustry)` | Not exposed to planning; needs a character's skills (G2). |
| Fees | `industry/domain.SalesTaxBP(accounting)`, `BrokerFeeBP(brokerRelations, factionMilli, corpMilli)` | Exist in the domain and are called nowhere outside it. They need an industry read that answers rates for a character, or "unknown" without the skills scope (G2). |
| Install cost | `industry.Installs.Estimate`, half-up rounding (ADR 0046) | Takes no character; no time. |
| Market | `DepthReader.Depth`: ten best levels per side per NPC station, `Fresh`/`Stale`/`Unavailable`, truncation flags; `Demand.ReplaceHolds(prefix, holds)` | Batch read; baseline read for the outlier flag (G3). Time to a first price after a hold is about 1.1 s locally; the live ESI cache age is unmeasured. |
| Stock | `inventory` free units per group net of reservations | None. |
| Realized results | `finance` sales with `TypeID`, `Quantity`, `Gross`, `Profit` (nil when unresolved), `SoldAt`; `money.Realize` | A read "last resolved sale per item type" (G4). |
| Dismissal rule | Today's snooze keeps `(key, evidence)` and holds while the evidence is equal (`today/application/service.go`) | The finder needs the same idea for its own rows, with an evidence value that is meaningful for prices (section 4.8). |

## 3. Gaps

| # | Gap | Resolved in |
|---|---|---|
| G1 | No read that lists every owned manufacturing blueprint with its recipe, runs left and owning character | T3 |
| G2 | No job time or fee rates for a character | T3, section 4.3 |
| G3 | No batch ladder read; no generalized holder; no baseline read for the outlier flag | T4 |
| G4 | No finance read of the last realized result per item | T5 |
| G5 | No sale-side walk (bids), no fee arithmetic, no profit figures, no ranking | T2 |
| G6 | L03's pricing helpers are unexported or in the application layer | T1 |
| G7 | No storage for the watchlist, hidden blueprints, dismissals, settings, last-seen figures | T6 |
| G8 | No routes or page | T8, T9 |
| G9 | Planning's migration range (0030 to 0039) has two numbers left (0038, 0039) | section 6 |

## 4. Design

### 4.1 What is evaluated

**Candidates.** (1) Every blueprint the pilot owns whose recipe is a manufacturing recipe in the imported SDE tables, except blueprints the pilot hid. One product can have several owned blueprints (several characters, original and copy): the row uses the one with the best ME, then best TE, then the lowest blueprint id, and says whose it is, as L03 does for a tree. (2) Every watchlist item (D1 b). Reactions and invention are not imported (same limitation as L03): such a product is not a candidate and the page says "no manufacturing recipe".

**Evaluation unit: a batch.** One manufacturing job of `R` runs, `R` = the pilot's "batch runs" setting (default 10, 1 to 1,000), limited for a copy to its runs left minus the runs committed to a live plan (`CommittedRuns`). The row states `R` and the units made (`R × product_per_run`). A blueprint with no runs left is `no_blueprint_runs`. The batch is the unit for profit, profit per hour and exposure. It does not affect margin, which is a ratio.

**Order and limits** (D4): the watchlist first, in the order it was added; then owned blueprints by blueprint type id. The first 100 candidates that fit the market budget are evaluated; the rest are listed as "not evaluated" with the limit named. The pilot frees budget by hiding blueprints. The order is deterministic and the page states it.

### 4.2 Cost of a batch

All values are integer hundredths of ISK (`money.Price` for costs, `money.Amount` for signed results); every division names its rounding; an absent value is unknown, never zero.

- **Materials.** For each recipe input, the need is `Materials.Need(base, R, me)`. The units are covered in this order: free stock at the pilot's **build location** (a setting; with none set, no stock is used and the row says "stock not considered"), valued at the best buy order of the valuation hub (`ValueStock`: an owned input is not free, P07's requirement); the rest bought at the cheapest hub by walking its ask ladder (`PriceAsks`), plus hauling in when a rate is set. A ladder can be short, so a material can be partial; a partial or unknown material makes the whole materials figure partial or unknown (`Sum`). Free stock is never counted above what `FreeByType` says.
- **Install cost and job time.** From `Installs` with the owning character, the facility profile of the finder's settings (same rule as L03: the named profile, else the only profile, else `no_facility_profile`), the blueprint TE and the batch runs. Rounding is industry's half-up rule, as in L03.
- **Invested** = materials + install cost. It is the ISK the pilot puts in before the first sale, and it is the row's **exposure**.
- **Material need uses blueprint ME only**, as L03 does (ADR 0046, T8): facility bonuses are not applied to need, so the cost is never lower than industry's own plan would give. The bias is towards showing less profit, never more.

### 4.3 Sale, fees and profit

The sale side mirrors the buy side. A new pure rule, `SellBids`, walks a **bid** ladder from the highest price down for the batch's units and returns the proceeds of the priced part and the units left over. A ladder shorter than the batch is **partial** (`batch_not_absorbed`), never extrapolated at the last price; a quote with no usable bids is unknown (`no_bids`). Bid levels that are not sorted descending or carry a zero price make the quote unknown, as `PriceAsks` does for asks.

Per sale hub `h` in the finder's hub list:

- **Instant (D2 a).** Gross `G_h` = `SellBids` over the product's bid ladder at `h`. Fees: sales tax `= ceil(G_h × SalesTaxBP / 10,000)`.
- **Listed.** Gross `= units × lowest ask at h`, the price the pilot would match, not undercut. Fees: sales tax and broker fee `= ceil(G_h × BrokerFeeBP / 10,000)`. The row says "assumes the order sells at this price; time to sell unknown". Relisting fees are not counted.
- **Hauling out** of the product to `h`, when the pilot set a rate and the volume is known: `Hauling.Cost(units)`, else "hauling not counted". The product's volume comes from the catalog.
- **Net** `= G_h − fees − hauling`. **Profit** `= net − invested` (`money.Amount`, may be negative).

The headline is the best hub, chosen by the highest profit among hubs whose figure is complete and fresh; ties go to the lowest station id. Every hub stays visible in the detail.

**Fee rates** come from the owning character's Accounting and Broker Relations skills and standings through the industry read (T3). Without the skills scope for that character the rate is unknown. (A watchlist row has no owner: it borrows a character's skills, section 12.) A row whose only unknown part is a fee rate shows **profit before fees**, clearly labelled, and is unranked: it is never ranked and never called profitable (section 4.4). No fee is assumed at the base rate.

### 4.4 Figures and ranking

Every ranked figure comes from the same exact profit `P` (hundredths, signed), invested `C`, job seconds `T`, and total product volume `V` (units × volume in millionths of m³):

| Figure | Formula | Rounding |
|---|---|---|
| Profit per hour | `P × 3,600 / T` | floor (towards negative infinity, so a loss is never understated) |
| Margin (basis points) | `P × 10,000 / C` | floor; `C = 0` is unknown |
| Profit per m³ hauled | `P × 1,000,000 / V` | floor; a volume of 0 or unknown is unknown |
| Profit of the batch | `P` | exact |
| Exposure | `C` | exact |

Objectives: **profit per hour** (default, the owner's choice of 2026-12-23), **margin**, **profit per m³** and **batch profit**. The objective decides which figure sorts the list. A row is ranked only if **all** of these hold: every part of cost and sale is complete (no unknown, no partial), the whole row is fresh (section 4.5), the figure the objective needs is known (`no_job_time` for the hourly objective), and profit is greater than zero. A row with a known loss is shown in its own "Loses ISK" group and is not ranked. Ties in the sort value go to the larger batch profit, then the lower product type id, so the order is total and repeatable. The exposure cap and minimum margin (settings) move rows out of the ranked group into "Filtered out", with the reason.

**Data quality** is a badge derived from the same facts, not an extra score: `complete` (all parts complete and fresh), `stale` (a part is complete but old), `partial`, `unknown`, and a flag `outlier` when the product's average instant price differs from the region baseline by more than 50 % (T4 reads the baseline; it flags, it does not gate).

### 4.5 Freshness and unknown

The rules are L03's (section 4.9 there; D5 decided: the existing market limit, `MARKET__FRESHNESS_LIMIT_SECS`, default 900 s). L04 adds no second clock.

1. Every price and the install cost carry an observation time and an age.
2. Unknown, unavailable or not-collected prices are "no price", never zero. A row whose item or hub has no collected price shows "waiting for first prices", not a loss.
3. A row is ranked only when every price and the install cost behind it is fresh. A stale part removes the row from the ranking and the page names the stale part.
4. A figure is never estimated from another: a missing bid ladder is not filled from asks, a missing skill is not filled from the base fee, a missing install cost is not filled with zero, a missing volume is not filled with a default.
5. The whole list is recomputed on every read; no price is stored (section 4.10).
6. **Age counts from the last confirmation (added after T10, [ADR 0048](../../adr/0048-a-304-confirms-a-price.md)).** "Fresh" is the reader's answer; it counts a price's age from the later of ESI's `Last-Modified` and the last `304` that confirmed the book, so a quiet market stays rankable while ESI keeps confirming it. The observation time the finder stores and shows ("price as of", "what changed") is still `Last-Modified`. T10 found the gap: before the fix a quiet market left the ranking after 900 s.

### 4.6 The "formula not yet checked in game" label

`kernel/industry.FormulaStatusOf(configured)` is `NotYetChecked` until the configured version equals `FormulaVersion` ("l01-1"). While it is unchecked, every row that uses a material need, an install cost, a job time or a fee carries the label from `FormulaStatus.Label()`, and the page shows one banner above the list that says the ranking rests on formulas the owner has not compared with the in-game dialog. The label is data on each row in the wire form (`formula`, `label`), not a page-only string, so no client can drop it. It goes away only when the configured version matches, which is the owner's recorded comparison (L01's closing check). The finder has no switch of its own.

The finder still ranks and still offers "Build this" while the label shows, as L03 does (an engineering default, section 10). The risk and the way it points (need over-stated, profit under-stated) are in section 9. The P07 rule that forbids recommending quantities before the rounding is confirmed is met by the label and by the fact that a quantity goes onto a goal only after the pilot confirms it in L03.

### 4.7 Integers and overflow

- ISK is `money.Price` or `money.Amount` (int64 hundredths). No floats anywhere in a money path, including the sort.
- Every add goes through `Price.Add`, `Amount.Add` or `Amount.Sub`; every multiply through `Price.Total(units)` or `MulDiv(num, den, rounding)`, which use 128-bit intermediates and return an error instead of wrapping. The products `P × 3,600`, `P × 10,000` and `P × 1,000,000` are `MulDiv` calls, never int64 multiplications.
- Units are limited to `MaxQuantity` (2,147,483,647). `R × product_per_run`, a material need and a volume total are checked; an overflow makes that figure unknown with `too_large` and the row unranked. It never wraps and never clamps.
- Rounding in the user's disfavour: costs and fees round up (`Ceil`), derived ratios round down (`Floor`). The install cost keeps industry's half-up rule (recorded in ADR 0046; at most one hundredth per job).
- The sort key is the rounded integer figure. There is no comparison of floating ratios.

### 4.8 Dismiss, "why it changed", and the finance tie-in

**Dismiss** hides a product until the evidence behind it changes. The evidence is split in two so that a price tick does not bring a row back and a real change does:

- *Structure:* a fingerprint of the blueprint used (type, ME, TE, runs left, owner), the recipe version, the facility profile and the finder settings that change the result (basis, batch runs, hubs, build location). Any change returns the row.
- *Size:* the objective's figure (profit per hour by default) at the moment of dismissal. The row returns when its current figure is at least 1.5 times that value (`now × 2 ≥ dismissed × 3`, integers), or when the dismissed figure was not positive and the row is now ranked.

Both are stored per workspace and product. Restoring a dismissed row is explicit.

**Why it changed.** A small row per workspace and product keeps the figures the pilot last saw: invested, gross sale, fees, profit, profit per hour and the observation time. The page sends "seen" after it has rendered, a POST with the mutation token, at most once per product per hour; a GET never writes. The detail view shows each figure's change against the last seen row ("sale +4.1 %, materials +2.0 %") and says "no earlier view" the first time. These rows are the pilot's own view history, not a price cache: nothing reads them to compute a ranking.

**Finance tie-in.** For each item, finance is asked for the last resolved sale (the latest sale with a known profit). The row shows it beside the estimate: date, units, realized margin in basis points (`profit × 10,000 / gross`, floor), with "last realized sale of this item, any origin". A sale with no known profit is not shown as zero; an item with no sale shows nothing.

### 4.9 Market demand

The finder holds markets through the existing demand holders and never polls. One holder, `planning:profit:{workspace}`, is replaced whole (`Demand.ReplaceHolds`, prefix `planning:profit:{workspace}`) whenever the candidate set, the hub list or the hidden list changes, and restored at start after market data's `Reconcile` (as `RestoreHolds` does for trees). It holds each `(region of a hub, type)` once for every type of every evaluated row: the products and their materials. The count is the distinct pairs; it is the number D4 caps. When the cap would be crossed, products are dropped from the end of the order of section 4.1 until it fits, and they are reported as "not evaluated: market budget". Removing the last candidate releases the holder. Collection runs once per region and item however many rows or workspaces ask ([ADR 0008](../../adr/0008-market-subscription-dedup.md), [ADR 0021](../../adr/0021-idempotent-market-demand-holders.md)).

### 4.10 Limits, performance, caching

| Limit | Value | Reason |
|---|---|---|
| Evaluated products per workspace | 100 (D4) | Bounds work and demand |
| Watchlist items | 50, counted inside the 100 | The watchlist is small by intent |
| Region-item markets held | 600 (D4) | Share of the ESI budget |
| Hubs in the finder's list | 3 (default: the valuation hub alone) | One hub is about 300 markets, measured; each region added is another set, so three regions are about 900 and do not fit the 600 cap at 100 products (T4 figures) |
| Materials per recipe | 50 | The existing line limit |
| Batch runs | 1 to 1,000 (default 10) | Bounds arithmetic and job length |
| Units of one figure | 2,147,483,647 | Inventory bound; overflow is `too_large` |
| Dismissals, hidden blueprints | 500 each | Bounds storage |
| Seen rows | one per product, at most 150 | Bounds storage |

**When it runs.** On read, per request, in memory: the list is a pure function of the owned blueprints, recipes, skills, facility profile, free stock, the ladders and the settings, read through the ports in section 5. Nothing is computed in the background and nothing is stored but the pilot's choices (watchlist, hidden blueprints, dismissals, settings, last seen). This is L03's rule, "a stored price is a stale price".

**Cost.** The worst case is 100 products with about 10 materials each. Distinct `(hub, type)` pairs are about 300 for one hub and about 900 for three hubs in three regions (T4 measured it on the real recipe table, [figures](#t4-measured-figures); the first estimate of 250 and 750 was low), far fewer than 100 × 11 × 3 because materials are shared; a real recipe has 5.5 distinct materials on average, not 10. The list reads them in **one batch** query (T4), does integer arithmetic for 100 rows, and reads each neighbour once. The target is a p95 under one second on the target host with a fixture of 100 products and 3 hubs; T7 carries a benchmark and records the number, and T10 measures the list over the real adapters. The market-volume figures above are now measured (T4); the list time is measured by T7 over in-memory ports ([figures](#t7-measured-figures)) and by T10 over the real adapters ([figures](#t10-measured-figures)).

**Caching without new infrastructure.** None in the first cut. If the benchmark misses the target, the first remedy is a process-local cache of the computed list per workspace, keyed by the version of every input (settings version, blueprint sync time, the oldest ladder observation time) and valid for at most 60 seconds. It is derived data, lost on restart and rebuilt by the next read, so nothing has to be recovered. A Redis cache, a stored results table or a job that precomputes rows are **not** part of this design (ADR 0047, alternatives). A cache entry never outlives the freshness limit, so it cannot make a stale price look fresh.

### T4 measured figures

Measured on 2027-01-01 by T4. These replace the estimates of the first draft. Method and limits are stated so the numbers are not read as more than they are.

| Question | Estimate | Measured | How |
|---|---|---|---|
| Materials per recipe | about 10 | mean 5.5, median 5, p90 10, max 24 (4,906 products, 1,613 distinct material types) | Every manufacturing recipe of SDE release `20261217T111834Z`, read with the industry SDE reader; counting distinct material types per product |
| Distinct markets for 100 products, one hub | about 250 | **median 300, p95 326, range 229 to 345** | 500 random draws of 100 products from the real recipe table (seeded), counting the products and all their materials once. A player's 100 are not random; this is the best available proxy |
| The same, the 100 products with the most materials | - | 280 | They share the mineral and component base |
| The same, the worst case by construction | - | 640 | Greedy choice of 100 products, each adding the most new types. Not a realistic pilot; it shows 640 is above the 600 cap |
| Markets for three hubs in three regions | under 750 | about 900 | 3 × 300; hubs of one region count once |
| ESI cost of one market | 6 tokens per 15 minutes | 2 tokens per `200` (counter 11998 to 11920 over 40 requests); **all 40 sampled markets were one page** | 40 random material types, The Forge, one live request each, 300 ms apart, with the pinned `X-Compatibility-Date` and a generic User-Agent. Public endpoint, no credentials |
| ESI latency | - | p50 36 ms, max 2,049 ms (one outlier) | Same sample, from this host |
| Age of a fresh ESI answer | - | `Date - Last-Modified` p50 184 s, max 295 s; time to `Expires` 5 to 300 s | Same sample. ESI caches five minutes, so a first price can already be up to about five minutes old when fetched; the 900 s freshness limit still holds |
| Empty answers | - | 3 of 40 lists were `[]` (nobody sells that type in the Forge) | A held market with no orders still costs a poll |
| Batch ladder read | "one query each is too slow" | **1,000 pairs in 10 to 14 ms in one read (4 statements) against 400 to 500 ms for 1,000 single reads** | `TestLevelsManyReadsAThousandPairsWithinABudget`, PostgreSQL 17 in a container on the host network, 250 markets with 4 stations each |
| Registering 600 markets | - | first hold 2.2 s, a repeat of the same hold 1.4 s, 1,200 markets 3.4 s, release of 100 markets 0.2 s | `TestHoldingSixHundredMarketsIsOneReplaceAndItsCostIsRecorded`; about 2 to 3 ms a market because `ReplaceHolds` runs its statements per market inside one transaction |
| Time to a first price | - | about 1.1 s in wall time with a local ESI and a 1 s scheduler interval | `TestTheFirstHubPriceAfterAHoldNeedsNoClockMovementAndIsFresh` (L03). In production add the scheduler interval (default 5 s), the ESI latency above and the rate budget |

### T7 measured figures

Measured on 2027-01-01 by T7 on an Intel Core i7-8665U at 1.9 GHz, Go 1.26, Linux, `go test` without `-race`. **What the numbers are:** the whole `Profit.List` use case (candidate choice, limits, batch ladder read, stock read, 100 rows of exact integer arithmetic, ranking, dismissal split) over in-memory ports. They are **not** the request time of the real system: the cost of the real adapters is added by their own reads (the batch ladder read is 10 to 14 ms for 1,000 pairs, measured by T4 on PostgreSQL 17; industry's candidate, rate and install reads and the inventory read were not measured here). Live ESI is not in the path at all: the list reads what was collected.

| Fixture | Rows evaluated | p50 | p95 | max |
|---|---|---|---|---|
| 100 blueprints, 5 to 9 materials each from a shared pool of 250, 3 hubs in one region (300 markets held) | 100 of 100 | 3.98 ms | 4.23 ms | 4.99 ms |
| The same, 3 hubs in 3 regions (the 600-market cap stops the list) | 38 of 100, 62 "not evaluated: markets" | 1.58 ms | 1.77 ms | 1.91 ms |

`go test -bench ProfitList100ProductsThreeHubs`: 4.3 ms and 9,562 allocations (4.4 MB) per list. The test `TestTheListP95StaysUnderTheTarget` runs the list 100 times per fixture, logs these figures and **fails at one second**, so a regression of the use case over the target cannot pass. Consequences:

- The use case is about 200 times under the target. The target is decided by the adapters' reads (about 10 queries per list: settings, watch, hidden, dismissals, candidates, recipes of the watched items and of the materials, one ladder batch, one stock read, baselines, realized, plus an install quote per row), not by the arithmetic. **No cache is added**; the process-local cache of section 4.10 stays the named remedy, and the T10 acceptance run, which runs over the real modules, is where the end-to-end time is measured.
- Every row calls industry once for its install cost (100 calls at 100 rows). That is the largest number of round trips in a list and the first thing to batch if T10 finds the page slow.
- Not measured: the same list over the real PostgreSQL adapters and a real inventory (T10), the first price after a hold, a list with thousands of orders per ladder (ladders hold ten levels).

What follows from them:

- **The 600 cap fits 100 products at one hub** (p95 326) **and at two hubs only for about half of the draws** (median about 600). Three hubs in three regions are about 900: a pilot who picks three regions with 100 products gets "not evaluated (over the market limit)" rows, as section 4.10 says. D4 is not reopened; the cap stays 600 and the limit is visible. Raising it to 1,000 (D4 option b) would fit 100 products at three hubs in two regions. The price is the budget: a market costs 2 tokens per poll and three polls per 15 minutes, so 600 markets use 3,600 of the 12,000 tokens of the `market-order` group per 15 minutes (30 %) and 1,000 markets use 6,000 (50 %), before alerts and trees.
- **Hold when the inputs change, not on every read.** A 600-market `Hold` is a 1 to 2 second transaction. The finder calls it when the settings, the watchlist or the set of owned blueprints change, and `Reconcile` repairs it at start; the list read only reads ladders.
- **Not measured:** the drain of 600 new order jobs by the worker pool against the live rate budget, a first price from a live collection (only the local fake ESI), pages of items with thousands of orders (none of the 40 sampled had more than one page; a market with `P` pages costs `P` times as much), and the list time (T7).

### T10 measured figures

Measured on 2027-01-01 by T10 on the same Intel Core i7-8665U at 1.9 GHz as T7, Go 1.26.12, `go test` without `-race`, PostgreSQL 17 and Redis 7 in containers on the host network (a published port would add about 200 ms to every large result, see [testing](../../development/testing.md#running-everything)). **What the numbers are:** the whole list over the **real adapters**: `TestTheProfitListTimeOverTheRealAdaptersAt100Products` in `internal/app` seeds 100 owned blueprints with 5 to 9 materials each from a pool of 250 (about 350 distinct markets at one hub, the real collector filling them from a fake ESI), the owner's skills and a facility profile, then reads the list 50 times over HTTP (session, JSON of 100 rows) and 50 times as a use case. Each read does the real industry candidate, recipe, rate and install reads (**one install quote per row, 100 per list**), the inventory read, the finance read, the batch ladder read and the settings reads. Live ESI is not in the path.

| Read | p50 | p95 | max |
|---|---|---|---|
| Over HTTP, three runs | 141.7 ms, 144.1 ms, 337.8 ms | 192.0 ms, 212.6 ms, 411.0 ms | 203 ms, 283 ms, 446 ms |
| As a use case, three runs | 133.4 ms, 138.6 ms, 323.0 ms | 157.6 ms, 188.4 ms, 365.5 ms | 187 ms, 239 ms, 391 ms |
| Over HTTP with `-race` (one run) | 284.3 ms | 340.1 ms | 430 ms |

The third run was on a busier host (every figure about twice as high); the range is stated instead of the best run. The list of 100 rows was priced 8.8 to 9.2 s after the settings were saved (collection of 350 markets with a 1 s scheduler interval and the local fake ESI), with 39 ranked rows and the rest in their groups.

- **The p95 target of one second is met** in every run, over HTTP, by a factor of 2.4 to 5.2. No cache is added and the section 4.10 remedy (a process-local cache of the computed list) stays unused.
- The real adapters cost about 30 times the in-memory arithmetic of T7 (4.2 ms): the time is the 100 install quotes and the ten or so queries. **If a future host or a larger list misses the target, the first remedy is the one T7 named: batch the install quotes** (one industry call for all rows of a list), and only then the process-local cache of 4.10.
- The test asserts only a bound five times the target, so a loaded runner or `-race` cannot fail the suite for noise; a miss of the target is read from the log line and reported, not hidden.
- Not measured: the drain of 600 new order jobs against the live rate budget, a first price from live ESI, ladders of items with thousands of orders (ladders hold ten levels), and a list on a host other than this one.

## 5. Interfaces and module boundaries

**Where it lives.** In `modules/planning`, in the same packages as the tree: pure rules in `planning/domain/profit*.go`, use cases in `planning/application/profit*.go`, store and routes in `planning/adapters`. The production loop design sketched `modules/recommendations`. That module would need the cost rules in `kernel` (or copies), a kernel port to hand a row to the planner, and its own copy of the hub list; section 2.1 shows why that costs more than it returns today. ADR 0047 records the choice and when to reverse it. `go run ./cmd/importcheck .` stays the proof that no module imports another.

New and extended ports, all **defined by planning** (`planning/application/ports.go`, `treeports.go`) and adapted in `internal/app`; no method returns a storage or transport type:

| Port | Methods | Provider |
|---|---|---|
| `OwnedRecipes` (new) | `Candidates(ctx, ws, limit) ([]Candidate, error)`: each owned manufacturing blueprint with product, recipe (base materials, base seconds, units per run), ME, TE, runs left, committed runs and the owning character; `ForProducts(ctx, ws, types)` for watchlist recipes without ownership | industry service (T3) |
| `Selling` (new) | `Rates(ctx, ws, character) (FeeRates, error)`: sales tax and broker fee in basis points, or unknown with the reason and the freshness of the skills; `Skills(ctx, ws, character)` for job time | industry (T3) |
| `Installs` (extended) | `Install` gains `Character id.Character`; the quote gains `Seconds` for that character | industry (T3) |
| `HubPrices` (extended) | `Ladders(ctx, pairs) (map[Pair]market.DepthQuote, error)`; `Hold(ctx, holder, hubs, types)`; `Baselines(ctx, pairs)` | market data (T4: built as `HubMarkets.Ladders`, `Hold`, `Release`, `Baselines` in `internal/app`; planning adds the methods to its own `HubPrices` port when the finder consumes them) |
| `Realized` (new) | `LastResolved(ctx, ws, types) (map[id.Type]RealizedSale, error)` | finance (T5) |
| `Materials`, `StockGroups`, `Volumes`, `HubCatalog` | unchanged | as in L03 |

A type that two modules must agree on goes to `kernel`; a type only planning uses stays in planning. `RealizedSale` (type, units, gross, optional profit, time) is planning's; finance returns plain values that `internal/app` maps.

**Failure behaviour** is L03's: a neighbour that cannot answer fails the read with a typed error and the page says which source is down; it never treats a failed read as empty stock, empty prices or "no skills". A neighbour that is switched off gives the matching unknown reason for the rows that need it, not a failure of the whole list.

**Security and isolation.** Every method takes the session actor; the workspace always comes from the session and never from a request body. Every write needs the mutation token and the version the pilot saw. The finder reads blueprints, skills and stock only for the actor's workspace. Skills and standings are read only when the pilot enabled their scope (L01); a missing scope is an unknown, not an error. No secret, token or hostname reaches a log, a figure or an error message.

## 6. Persistence, routes, page

**Migrations.** One shared history in `migrations/postgres/`; planning's range is 0030 to 0039 and 0038 and 0039 are free. L04 takes **0038** for all its tables and keeps 0039 in reserve. If a second migration is needed after that, the ADR assigns planning a new range (0060 to 0069; 0050 to 0059 belongs to Today). Because 0038 is below versions that databases already hold (0050), T6 proves it applies on a history that ends at 0050, as L03 did for 0032 to 0036.

| Table | Purpose |
|---|---|
| `planning_profit_settings` | one row per workspace: objective, price basis, batch runs, hub list (≤ 3), valuation hub, build location (nullable source and location), facility profile name (nullable), minimum margin (basis points, nullable), exposure cap (hundredths, nullable), version |
| `planning_profit_watch` | watchlist: product type, assumed ME and TE, added time; unique per workspace and product |
| `planning_profit_hidden` | hidden blueprint types |
| `planning_profit_dismissals` | product, structure fingerprint, dismissed figure, time |
| `planning_profit_seen` | product, last seen figures, observation time |

Every table references `accounts_workspaces ON DELETE CASCADE`, every query filters on the workspace, `PlanningEraser` is extended with its test, and the SQL goes through the checked-SQL manifest (`sql/`), regenerated in the same task. Prices are never stored except the few figures in `planning_profit_seen`, which exist to show a change.

**Routes** (all need the session; every write needs the mutation token and the version; the workspace is the session's), added to `contracts/http/routes.csv` and `v1.openapi.yaml` with their tests in the same commit ([ADR 0041](../../adr/0041-go-contracts-and-wire-forms.md)), Go-only in the parity guard like the L03 routes:

| Route | Purpose |
|---|---|
| `GET /api/v1/planning/profit` | the evaluated list with groups, reasons and the formula label; query: objective and basis overrides for this view |
| `GET /api/v1/planning/profit/{product}` | one row in full, with inputs and changes since last seen |
| `POST /api/v1/planning/profit/watch` and `DELETE /api/v1/planning/profit/watch/{product}` | add or remove a watchlist item with its assumed ME and TE |
| `POST /api/v1/planning/profit/hidden` and `DELETE /api/v1/planning/profit/hidden/{blueprint}` | hide or unhide a blueprint |
| `POST /api/v1/planning/profit/dismissed` and `DELETE /api/v1/planning/profit/dismissed/{product}` | dismiss or restore a row (T8 moved these from `/{product}/dismiss`: that `DELETE` is ambiguous with `DELETE /profit/watch/{product}`, and the router refuses it) |
| `POST /api/v1/planning/profit/{product}/seen` | record what the pilot saw |
| `GET` and `PUT /api/v1/planning/profit/settings` | read and replace settings, with the lists the pilot can choose from (profiles, hubs) |

Error codes are stable, carry no cause and reuse L03's words where they exist (`conflict`, `not_found`, `unavailable`); new: `profit_limit`, `invalid_watch`.

**Page outline** (`apps/web`, built per [frontend.md](../../development/frontend.md) and [DESIGN.md](../../../DESIGN.md), with names from the L03 names read): a header with the objective switch and the formula banner; the settings drawer (grouped, each option with its information bubble); the ranked table; the unranked groups; the row drawer; the "Watch an item" box (the L03 item search); empty and error states (no blueprints observed yet, no hub set, neighbour down, waiting for first prices). "Build this" links to `/app/planning/build?product={type}&units={units}` and the build page must read those two parameters (a small T9 change to the L03 page; it still previews before the pilot creates anything).

## 7. Acceptance scenario "what pays best"

Figures in tests are invented type ids and numbers with the same shape; they are not SDE data or market prices.

1. A pilot owns blueprints on two characters, watches one item whose blueprint they do not own, and has a facility profile and the valuation hub set. The page lists every evaluable product; the unowned one is labelled "blueprint not owned" and has no "Build this".
2. Product A: materials from a mix of free stock and hub asks, install cost and time, sale by walking the bid ladder, sales tax from the owner's Accounting level. Every figure equals the hand-computed value to the hundredth. It is ranked first by profit per hour.
3. Product B has a material with no price: it appears under "Can't tell yet", names the material, and is never ranked.
4. Product C's bid ladder absorbs only 6 of 10 units: "Partial", with the 6 shown, unranked.
5. Product D's price is older than the limit: greyed with its age, unranked. Moving the manual clock so a new collection arrives ranks it.
6. Product E is a loss: in "Loses ISK".
7. The pilot dismisses A and reloads, and it stays away; a later blueprint ME change, or a profit per hour at least 1.5 times the dismissed value, brings it back.
8. Finance has a resolved sale of A: its date, units and realized margin show beside the estimate. A sale with unknown profit shows nothing.
9. "Build this" on A opens the build planner with A and its units filled in; creating the tree there is the pilot's act and is the existing L03 path.
10. Every row carries the label "formula not yet checked in game" while the configured formula version differs.
11. Another workspace sees none of this.

T10 runs it over the real modules in `internal/app`, as `TestThePlannerAcceptanceScenarioAcrossTheRealModules` does for P08 and the L03 e2e does for the tree.

## 8. Not in L04

- Trading of any kind: no buying, no selling, no placing, changing or cancelling an order, no starting a job, no moving an item, no automation of a game action. The finder proposes a goal; the pilot confirms every step.
- Scanning the market or every buildable item (production loop decision 6); hub-to-hub hauling and "sell smarter" advice.
- Reactions, invention and research; components built from sub-blueprints (D3 a).
- Combined trips and surplus exports (the rest of P10): **L06**. L04's design finds them not small: they rank trips against capacity and due dates, which this list does not model. The P10 table in [the production loop design](2026-12-23-production-loop-design.md#where-the-unbuilt-p07-p08-and-p10-requirements-go) stands; L04 takes "explain, accept as draft, dismiss" and "suppress stale or infeasible advice" for builds.
- A "Worth a look" item on Today and any Discord message. Today reads every source on each page load and the finder computes on read, so a feed item would run the whole list on every Today view. A later change can add a source that reads a cached top row (reconsider in ADR 0047). There is no public notification and no sharing.
- Sharing or comparing several pilots' rows (stage C).
- A persisted history of profitability over time.

## 9. Risks

| Risk | Effect | Mitigation |
|---|---|---|
| The formulas (install cost, job time, fees) are not yet checked in game | The ranking can be wrong by a small amount in either direction | The label on every row and a banner; material need uses ME only, so cost is over-stated and profit under-stated; the owner's in-game comparison stays the closing check; no row is ever described as verified |
| ESI budget: the finder is the first feature that asks for hundreds of markets | Starves alerts and trees | D4 cap, one hub by default, hold count visible in settings, T4 measured the live cost: 2 tokens per one-page market per poll, see [T4 measured figures](#t4-measured-figures) |
| Rows are evaluated alone | Several top rows cannot all use the same free stock or the same bid depth; their profits do not add | Stated on the page and in the row; no total is shown |
| Thin or manipulated books | A single absurd order makes a row look great | The walk prices only real volumes at real prices; a short ladder makes the row partial and unranked; the outlier flag against the region baseline; the batch setting |
| Only ten ladder levels are stored | A large batch shows as partial although the market could absorb it | The row shows absorbed units; the batch setting; stated limitation |
| First prices arrive late after adding a hub or a watch item | Many rows "waiting" | A distinct state with a timestamp, not an error or a loss; T4 measured the delay (about one scheduler interval plus the ESI cache age, see [T4 measured figures](#t4-measured-figures)) |
| The owning character's skills are missing or stale | Fees and time unknown; few rows rank | Reasons named per row; profit before fees is shown labelled; no assumed rates |
| Several characters | The wrong skills used for time or fees | The row states the character; rates and time come from the blueprint's owner only. A blueprint with no owner (a watchlist row) borrows the skills of a chosen or default character and says so (section 12) |
| Listed-price optimism | The second figure over-promises | It never ranks by default (D2), it carries the wording about time to sell, and relisting is not counted |
| Read-time cost grows with the list | Slow page | Batch read, in-memory arithmetic, a benchmark with a target, the process-local cache as the named remedy |
| The planning module grows | Harder to read | Separate files and package boundaries already exist; ADR 0047 names the split point |

## 10. Engineering defaults

Decided here; the owner may veto any of them by commenting on the PR.

1. Lives in `planning`, not a new module; cost rules stay where they are and are extended (section 2.1, ADR 0047).
2. Evaluation on read, in memory, no stored prices, no job, no Redis (section 4.10).
3. Batch of 10 runs by default (1 to 1,000), limited by copy runs left.
4. Every row alone; no shared stock or depth across rows.
5. One hub (the valuation hub) by default; up to 3.
6. Materials bought at the cheapest hub or taken from free stock at the build location valued at the best bid; with no build location set, no stock is used.
7. Fees only from the owning character's skills; never a base rate.
8. Profit per hour sorted descending, ties by batch profit then product id; ranking needs complete and fresh; losses and unknowns are separate groups.
9. Costs round up, ratios round down; `too_large` on overflow.
10. A dismissal ends on a structure change or a 1.5× rise of the objective figure.
11. "Why it changed" from the last-seen row written by an explicit POST.
12. The finance tie-in is read-only and shows the last resolved sale of the item.
13. "Build this" opens the L03 planner prefilled; it does not create goals itself.
14. "Hide blueprint" is the way to free budget; the order of evaluation is watchlist, then blueprint id.
15. No Today item, no Discord message; reconsider later.
16. The finder keeps its own hub list and facility profile name, separate from the tree's.
17. The outlier flag uses a 50 % deviation from the region baseline and never gates ranking.
18. Labels: the formula label on every row while unchecked; "blueprint not owned" on every watchlist row.
19. Migration 0038 only; the rest of planning's range is left.

## 11. Test-first implementation plan

Each task is one thread. Each starts with a failing test, then the minimum code, then refactor. Each ends with `gofmt -l .` empty, `go vet ./...`, `go run ./cmd/importcheck .` printing `importcheck: ok`, `go test -race -count=1 ./...` on throwaway PostgreSQL and Redis containers, `bash scripts/check-docs.sh`, and the document updates it names. This change starts none of them.

Order: the owner answers D1 to D4 first (T2, T6, T7 and T9 depend on the answers; T1 and T3 to T5 do not). **T1 to T6 can run in parallel.** T7 needs T1 to T6. T8 needs T7. T9 needs T8. T10 needs T8 and T9.

**T1. Shared pricing helpers, no behaviour change (`planning/domain`, `planning/application`).** Tests first: the existing L03 cases, property tests and the `internal/app` L03 e2e stay green unchanged (they are the guard); new tests for the exported `domain.Cheapest` (lowest complete, else the partial with fewest unpriced units, else unknown with every reason, `no_hub` on none) taken from the current unexported function's cases. Then move `cheapest` and `mustTotal` to the domain and extract the memoizing ladder, hauling and offers reader into `quoteBook`, used by the tree pricer. Acceptance: no diff in any recorded contract result; the diff shows moves, not rule changes.

**T2. Pure profit rules (`planning/domain`).** Tests first, as table cases in new `contracts/cases/planning-profit/*.json` read by `domain/profit_cases_test.go`: `SellBids` (full, partial, empty, unsorted, zero price, overflow); sales tax and broker fee rounding up; instant and listed net; hauling out counted and not counted; profit, profit per hour, margin and per-m³ rounding (including negatives and a zero cost); ranking gates (complete, fresh, positive, objective known, unknown, partial, stale, loss, filtered); the total order and ties; the dismissal return rule at the boundary (`now × 2 = dismissed × 3`); the fingerprint change cases; the outlier flag. Property tests: no overflow wraps (`too_large` instead), ranking is independent of input order, a stale part never ranks, an unknown part never ranks, profit is monotone in the sale price. Acceptance: all pass with `-race`; no I/O or clock in the package; `go test ./internal/parity` unchanged.

**T3. Industry: owned candidates, fees, job time with a character (`industry`).** Tests first: `Candidates` lists owned manufacturing blueprints with recipe, ME, TE, runs left, committed runs and owner, bounded and deterministic, excluding a spent copy; `Rates` gives `SalesTaxBP` and `BrokerFeeBP` for a character's skills and standings and unknown with a reason when the skill scope is missing or the data is stale; `Install` with a character returns job seconds from `JobSeconds` with that character's skills, and unknown seconds without them; another workspace sees nothing; the install cost rule is unchanged. Acceptance: industry store and service tests; industry documentation updated; the `Selling` and `OwnedRecipes` adapters compile in `internal/app` with compile-time assertions.

**T4. Market data: batch ladders, generalized holder, baseline (`marketdata`, `internal/app`).** Tests first: `Ladders` returns the same quotes as one `Depth` call each, for 1,000 pairs in one round trip and within a measured budget; the generalized `Hold(holder, hubs, types)` registers each `(region, type)` once however many hubs share a region, replaces whole, releases on empty, and survives `Reconcile` after a Redis wipe; the tree's own holder key and behaviour are unchanged; the baseline read answers unknown for an item without history; a structure hub answers `unknown_location`. Records the distinct-market count for 100 fixture products and the time to a first price after a hold, the inputs to D4. Acceptance: `internal/app` e2e passes; demand rows match; the measured numbers are written into [market data](../../architecture/market-data.md). **Done** (PR for T4); the figures are in [T4 measured figures](#t4-measured-figures).

**T5. Finance: last resolved sale per item (`finance`).** Tests first: `LastResolved` returns, per item type, the latest sale with a known profit; a sale with unknown profit is skipped and never returned as zero; a type with none is absent; bounded input (at most 150 types); another workspace sees nothing. Acceptance: finance store tests; the adapter compiles in `internal/app` with a compile-time assertion.

**T6. Planning schema and store (`planning/adapters/pgstore`).** Tests first: migration 0038 applies on a database that already holds 0050 (by version, as for 0032 to 0036); settings default row, version guard and bounds; watchlist unique per product and capped; hidden and dismissal caps; seen rows capped; `PlanningEraser` removes every profit row of a workspace and only that workspace's, whatever the order of removal; another workspace cannot read or change any row. Acceptance: pgstore tests; the SQL manifest regenerated; [database](../../architecture/database.md) updated.

**T7. Use cases (`planning/application`).** Needs T1 to T6 and D1 to D4. Tests first: `Evaluate` over fakes reproduces the acceptance cases of section 7 (A to E) to the hundredth; a port failure fails the read and is never read as empty; a switched-off neighbour gives the matching unknown reason; the limits of section 4.10 (products, markets, hubs) with the order of section 4.1 and the "not evaluated" report; watchlist rows carry "not owned" and never a build action (D1); the holder is replaced whole on a change and restored at start; dismiss, return and restore; "seen" writes once per hour per product and a read writes nothing; the finance tie-in; workspace isolation; a benchmark with 100 products and 3 hubs records the p95 and fails over the target. Acceptance: application and pgstore tests; the benchmark number recorded. **Done** (PR for T7); the figures are in [T7 measured figures](#t7-measured-figures) and the decisions the work fixed are in [ADR 0047, amendment T7](../../adr/0047-profit-finder.md#amendment-t7-use-cases).

**T8. Routes and contracts (`planning/adapters/web`).** Needs T7. Tests first: every route needs the session and, for writes, the token and the version; a foreign workspace id answers not found; error codes are stable and carry no cause; every answer validates against the OpenAPI file; the formula label is present in every row; ISK and quantity fields are text, as the other planning routes do. Acceptance: `contracts/http/routes.csv`, the OpenAPI file, the parity guard list and the `internal/app` envelope test updated in the same commit; [web API](../../integrations/web-api.md) updated.

**T9. Web page (`apps/web`).** Needs T8. Tests first per [frontend.md](../../development/frontend.md): rendering from fixtures; unknown shown as unknown; stale greyed with its age; partial with absorbed units; the formula banner and the per-row label; the watchlist add with ME and TE and the "not owned" row; dismiss and restore; the settings drawer with its information bubbles; empty and error states; "Build this" opens the build page prefilled, and the build page reads `product` and `units`. Acceptance: the test and build commands in that document pass; the page follows `DESIGN.md`. **Done** (PR for T9); see [frontend](../../development/frontend.md#profit-finder-l04-t9) and [ADR 0047, amendment T9](../../adr/0047-profit-finder.md#amendment-t9-web-page).

**T10. End-to-end "what pays best" and documentation (`internal/app`).** Needs T8 and T9. Tests first: `internal/app/l04_profit_finder_e2e_test.go` runs section 7 over the real modules (real PostgreSQL and Redis, a manual clock, a fake ESI serving invented books) through the HTTP routes, including an account deletion with profit rows. Acceptance: passes with `-race` three times in a row; a mutation of each of three product rules (the fee rounding, the freshness gate, the partial-sale gate) makes it fail; [project status](../../project-status.md), the roadmap, the production loop design and the personal-modules note record L04 as built and point here, with the limitations of section 9 listed and the live checks not run named.

## 12. Amendment T11: a watchlist row borrows a character's skills

Decided by the owner after the T10 acceptance run, which showed that a watchlist row could never rank (no owner, so no fee rate and no job time). "Is this worth buying a blueprint for?" needs a figure after fees. D1 (b) is otherwise unchanged. Recorded in [ADR 0047, amendment T11](../../adr/0047-profit-finder.md#amendment-t11-a-watchlist-row-borrows-a-characters-skills).

- **What is borrowed.** The sales tax and broker fee from the character's Accounting and Broker Relations skills (`Selling.Rates`) and the job time from its Industry and Advanced Industry skills (the install quote names the character). Nothing else: the blueprint, ME and TE stay the assumed ones.
- **Which character.** The pilot's choice, a new setting `fee_character_id` ("Skills for items you do not own" in the settings drawer, a list of the workspace's characters). With no choice, the default is the first of: the build place's character (when the build source is a character), then the owners of a manufacturing blueprint in ascending character id, whose rates are known and fresh. The default is computed from all owned blueprints, not from the rows evaluated, so the list and the detail of a row name the same character.
- **A choice is the pilot's word.** A chosen character is used as it is. With no skills it gives `no_fee_rate`, with stale skills `stale_skills` (fee exact, row never ranked). The finder never moves a chosen item to another character. With no choice and nobody with known, fresh skills the row keeps `no_fee_rate`, is unranked and shows profit before fees, as in T10. A default whose skills are all unknown or stale is named anyway (the first candidate), so its reason is the one shown.
- **Honest labelling.** The row still says "Not owned", "Blueprint not owned, cost of getting one not included" and has no "Build this" (`can_build` false, `owned` false, `character_id` null). A new row member `borrowed_from_character_id` names the lender and the page says "Fees and job time borrowed from X's skills", never "X's blueprint". An owned row keeps its owner's skills whatever is chosen and has `borrowed_from_character_id` null.
- **Dismissals.** The borrowed character is part of the structure fingerprint of an unowned row (the fingerprint version is now 2), so changing the choice returns a dismissed row.
- **Storage.** Migration `0039_planning_profit_fee_character.sql` adds the nullable `fee_character_id` to `planning_profit_settings`; no foreign key (characters belong to another module; a gone character simply has no skills).
- **Acceptance.** A ranked watchlist row to the hundredth in the T10 run: see [testing](../../development/testing.md#l04-profit-finder-acceptance-run-t10).
