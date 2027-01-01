# L05 stockpile targets: design

Status: design only, 2027-01-02. No production code in this change. Five decisions (D1 to D5, section 0) wait for the owner; everything else is an engineering default listed in section 10. [ADR 0049](../../adr/0049-stockpile-targets.md) is **Proposed**.

Sources: [production loop design, L05](2026-12-23-production-loop-design.md#l05--stockpile-targets-later) (scope: targets per location, one replenishment per shortfall, open orders and the mining ledger as expected supply, nothing placed in game), [L04 profit finder design](2027-01-01-l04-profit-finder-design.md) and [ADR 0047](../../adr/0047-profit-finder.md) (the pattern this design follows: compute on read, labelled unknowns, consumer-defined ports), [L03 build planner design](2026-12-31-l03-build-planner-design.md) and [ADR 0046](../../adr/0046-build-tree-on-the-planning-module.md) (the build and trip-line handoffs), [ADR 0030](../../adr/0030-inventory-and-reservations.md) (availability, floors, reservations), [ADR 0035](../../adr/0035-colonies-and-forecasts.md) (a forecast is never stock), [ADR 0037](../../adr/0037-production-planner.md) (suggestions, commit, never cancel), [ADR 0038](../../adr/0038-fill-in-from-eve.md) (jobs and skills observations), [ADR 0039](../../adr/0039-today-attention-port.md) (Today), [personal modules](2026-12-17-personal-modules.md) (P03 floors). The code was read on `main` at `89ca9f0`. Paths are relative to `backend/internal/` unless they start with `docs/`.

## 0. Owner decisions

Five questions need the owner. Each has options and a recommendation. Until the owner answers, the design assumes the recommendation and the ADR stays Proposed.

| ID | Question | Options | Recommendation |
|---|---|---|---|
| D1 | Does a target **protect** its stock from goals, as a floor does? | (a) No. A target only watches a level and proposes a refill; the planner, industry and trips may still use the units, and the shortfall then shows up. (b) Yes. A target at a location also acts as a floor there, so other features see that stock as not available. | **(a).** P03's floor is per type for the whole workspace and is taken from the groups with the most free units first ([domain model](../../architecture/domain-model.md)); it cannot say "at home". Making a target protect stock means a per-location floor inside inventory's availability rule and changes every figure the planner, trips and reservations show. That is a change to ADR 0030, not a feature of L05. Under (a) nothing in inventory changes, and the pilot who wants protection keeps setting a floor (which may be the same number). Revisit with a new ADR if the pilot finds goals eating the reserve. |
| D2 | Do **estimates** (PI forecast, mining rate) lower a shortfall? | (a) Yes, only for a target that lists that method, only inside the horizon (default 7 days), labelled "estimate", and at most half of the gap that confirmed supply leaves. (b) No. Only confirmed supply counts (open buy orders, running jobs, trip lines); PI and mining are shown beside the target but never change the number. (c) Yes, in full. | **(a).** A PI-fed target that nags every hour although 5,000 units are due at the next pickup is noise, and a proposal that ignores a running extractor is wrong. But a forecast is assumed, the P08 planner may claim the same forecast for a goal, and ADR 0037 says to under-promise. The one-half cap bounds the double count at half the gap. (c) would hide a real shortfall behind an estimate. (b) is the fallback if the owner finds the cap confusing. |
| D3 | Does a **buy proposal show a price**? | (a) No. The proposal has a quantity and hands over: a return line on a trip, or the build planner, where prices already live. L05 asks CCP for no market data. (b) Yes, for the valuation hub, through a demand holder of at most 100 region-item markets. | **(a).** It keeps L05's market budget at zero ([section 4.9](#49-budgets)), and the trip and planner pages already show prices with their freshness rules. (b) adds a holder, a freshness gate and a "waiting for first prices" state for one number the pilot can read one click later. Reconsider when targets are used for things the pilot buys without a trip. |
| D4 | Which stock counts at a location? | (a) Every source the pilot has at that root location: all characters with a fresh asset snapshot plus manual entries, summed. A target may optionally name one source. (b) One source per target, required. | **(a).** "Keep 20k fuel blocks at home" means at home, not in one alt's hangar. The page lists which sources were summed and their ages, so an alt's hangar is never hidden. (b) is more exact about whose hangar but makes the common case a chore. |
| D5 | Is the **mining ledger** in L05? | (a) Yes, as the roadmap says: a per-character ledger read and a mining rate as an estimate for ore targets. (b) Not yet: open orders now, mining later. | **(a)**, with the cut line kept clean: mining is one task (T4) and one method flag, and dropping it touches nothing else. The ledger is a 30-day history, not a pending delivery, so its only honest use is a rate (rule R6), matched to the same item type only (mined ore to an ore target). If the owner sees little use in ore targets, choose (b) and T4 moves to a later item. |

Not asked, because the production loop design already settled them: nothing is placed, changed or cancelled in game; orders and the mining ledger count as expected supply, never as stock; a shortfall proposes one replenishment and never one per sync; stale, unknown, unavailable and zero stay distinct.

## 1. Goal and what the pilot sees

**Goal.** Let the pilot say "keep N of this item at this place" and be told, without effort, when that level is in danger, how much is already on the way, and what to do about the rest. L05 proposes. It places no order, starts no job and moves no item. The pilot confirms every step.

**The page** is `/app/stockpile`, in the Production menu. One list, most urgent first:

1. **Target rows.** Item, place (with its private name or the NPC station name), the level (target, reorder point, lot), what is on hand, what is on the way split into confirmed and estimate, the position after both, and a state: `ok`, `short`, `can't tell` (with the reason), or `off` (paused by the pilot).
2. **A short row** shows the proposal: the quantity to replenish (rule R3), the methods the pilot allowed (buy, build), and the evidence: which sources were summed with their ages, which open orders, jobs and trip lines were counted, which estimates were counted and how much of each. A caution appears when a source that could hide supply was not read (R5).
3. **Actions on a proposal.** "Add to a trip" (buy): pick an open trip and hold, confirm, and a return line with the reference `stockpile:{target}:{seq}` is added through the existing trip port. "Open in planner" (build): opens the L03 planner prefilled with the product and the quantity; it creates nothing. "Not now": hides the proposal until its evidence changes (R8).
4. **Target editor.** Add a target from the items and places the pilot already has stock or names for; the form shows exactly what the numbers do, with an information bubble on each option (the L02 rule in [frontend.md](../../development/frontend.md)).
5. **Settings** (one section, one option): the estimate horizon in days. Which characters' open orders and mining ledgers are read is the existing per-character enable on the grants page, not a second switch.

**On Today:** a short target appears as an item (section 6.3). No Discord message in L05.

## 2. What exists and what L05 reuses

| Need | Exists | State |
|---|---|---|
| Stock at a place, and what is free | `inventory` computes per group `Eligible`, `Reserved`, `Floor`, `Available`, `Deficit` (`kernel/inventory.Availability`). Free units are `Available + Floor`: the floor is not removed from the place, it is only withheld from reservation. | Usable as it stands through a new narrow read (section 5). No inventory rule changes (D1 a). |
| Where stock is observed | Character snapshots with `ObservedAt`, synced hourly (`SyncInterval`), and manual entries with `UpdatedAt`. | Usable. |
| A reorder level per place | P03 has only a per-type workspace floor (`inventory_floors`, primary key `(workspace_id, type_id)`). | Gap: targets are a new concept and a new table, in a new module (section 5). |
| Running jobs | `industry_character_jobs` (job id, product type, runs, `facility_id`, status, `ends_at`), observed every 30 minutes (`IndustryInterval`). No output location is stored, only the facility. | Usable with a stated assumption (rule R4). |
| Forecasts | `colonies.ExpectedLine` (type, assumed quantity, `Until`, observed time), never stock. | Usable. It has no destination place (rule R6). |
| Open trip lines | Logistics trip return lines with `requirement_ref`, and `kernel/trips.ReturnLines` to list open trips and add a line. | The write exists. A read of open lines by reference prefix does not: planning's `Trips.Delivered` reads delivered lines only (T5). |
| Open market orders | Nothing. The scope `esi-markets.read_character_orders.v1` is named only in the roadmap. | Gap: new source (T3). |
| Mining ledger | Nothing. The scope `esi-industry.read_character_mining.v1` is named only in the roadmap. | Gap: new source (T4). |
| Today | `kernel/attention` with bands `NeedsNow`, `Blocked`, `WorthALook`, and a source per module. | Usable. |
| Build and buy handoffs | L03: `/app/planning/build?product=&units=` opens the planner prefilled without writing; accepting a purchase adds a return line with a planning reference. | Reused; L05 adds a `stockpile:` reference and nothing else. |
| Money | `kernel/money` (`ParsePrice`, checked multiply). | Used for order values (rule R7). |

## 3. Gaps

1. No place-level level per item. P03 floors are per type and withhold stock; targets watch it. They are different things and both stay (D1).
2. No supply the pilot has already set in motion: buy orders are unread, and no read lists open trip lines by reference.
3. Mining data is unread, and a ledger is history, not a delivery.
4. Jobs do not store an output location, and PI forecasts have no place.
5. No rule stops a proposal from reappearing on every read and every sync. Section 4.4 is that rule.

## 4. Design

### 4.1 Vocabulary

A **target** is `(type, location, target quantity Q, reorder point R, lot L, methods, optional source)`: keep Q of `type` at the root `location`. `R` is the level below which L05 acts, `1 <= R <= Q`, default `R = Q`. The **lot** is a rounding step (default 1, at most Q). **Methods** are a subset of `{buy, build}` (the actions the pilot allows) plus the supply flags `pi` and `mining` (supply the pilot says feeds this place). A target needs at least one action method. The **location** is a root location id exactly as inventory groups use it (an NPC station, a structure, a system, or a private id for manual stock).

Names used below: `onHand` is free units at the place; `confirmed` is supply backed by something the game or the trip records show; `estimate` is supply backed by a forecast or a rate; `P` is the **position** after supply; `gap` is what is missing.

### 4.2 Rules, with exact integers

All quantities are unsigned integers up to `MaxQuantity = 2,147,483,647` (ESI's limit, as inventory uses). Sums of at most 10,000 such terms cannot overflow 64 bits, and a result above `MaxQuantity` is `too_large`. Nothing is a float. Time is `clock.Millis` from the injected clock.

**R1. On hand.** For a target with source scope S (all sources, D4 a, or the one the pilot named):

`onHand = sum over groups g at (location, type, in S) of (Available_g + Floor_g)`

which equals `Eligible - min(Reserved, Eligible)`: units reserved for a goal or plan are already promised and do not count, units protected by a floor still stand at the place and do count. `onHand` is **known** only when every character source in S that has the assets grant enabled has a snapshot observed within `StockMaxAge = 3 hours` (three sync intervals), and at least one source in S exists. A character whose grant is off is not a source; the page lists which sources were counted. A manual entry counts at its age and never makes stock stale. If no source exists the state is `can't tell: no stock data`; if any enabled source is older than `StockMaxAge` the state is `can't tell: stock is N hours old`. **Unknown stock never makes a proposal**, because a lower bound over-buys.

**R2. Confirmed supply.** Each is counted at the target's location and type only:
- **Open buy orders** (R5 lists what is needed to trust them): an order with `is_buy = true`, `location_id = target location`, `type = target type`, not expired (`issued + duration_days > now`), counts `volume_remain`. A sell order counts nothing (those units are already out of the assets and are leaving).
- **Jobs** (R4): each active, paused or ready manufacturing job whose product is the target type and whose facility is the target location counts `runs * units_per_run`. A delivered or cancelled job counts nothing.
- **Trip lines:** each return line whose reference starts with `stockpile:{target}:`, on a trip that is not cancelled, counts `quantity - delivered` (never below zero). When the units are delivered and observed, they are in `onHand`, and the line counts zero, so a unit is never both. A delivered line whose goods inventory has not yet observed counts zero and leaves a short window where the unit is in neither; this is stated, and it errs towards proposing a little early, never towards hiding a need.

`confirmed` is the sum. Confirmed supply is never stock: it appears in `P`, never in `onHand`.

**R3. Position, trigger, proposal.** Let `gap0 = max(0, Q - onHand - confirmed)`.

- `estimateCounted = min(estimate, floor(gap0 * 5000 / 10000))` (D2 a: at most half the gap that confirmed supply leaves, rounded down).
- `P = onHand + confirmed + estimateCounted`.
- State is `ok` when `P >= R`, and `short` when `P < R`.
- For `short`, `n = min(MaxQuantity, ceil((Q - P) / L) * L)`. Since `R <= Q` and `P < R`, `Q - P >= 1`, so `n >= L >= 1`. The proposal may overshoot `Q` by less than `L`; the page says so.

Worked example (invented ids, same shape as real data). Target: 20,000 fuel blocks at the home station, `R = Q`, `L = 100`, methods `buy`, `pi`. Character A holds 8,500 there with 2,500 reserved for a plan: free 6,000. A manual entry adds 1,000. `onHand = 7,000`. Confirmed: a buy order with 3,000 remaining, a running job of 50 runs of 40 units (2,000), a trip line with 1,000 left. `confirmed = 6,000`. `gap0 = 20,000 - 7,000 - 6,000 = 7,000`. The PI forecast inside the horizon is 5,000; `estimateCounted = min(5,000, floor(7,000 * 5000 / 10000)) = min(5,000, 3,500) = 3,500`. `P = 7,000 + 6,000 + 3,500 = 16,500 < 20,000`: `short`. `n = ceil((20,000 - 16,500) / 100) * 100 = 3,500`. With `L = 1,000` the same position gives `n = ceil(3.5) * 1,000 = 4,000`.

**R4. Jobs and their place.** Industry stores the facility of a job, not the output location. A manufacturing job delivers to the output location the pilot chose, which in the common case is the hangar at the same station or structure as the facility, whose root id is the facility id. L05 counts a job at `facility_id` and says so on the row ("counted at the facility"). A job whose product is unknown (`product_type_id` null) counts nothing and is named as unreadable. Jobs are known only when observed within `JobsMaxAge = 2 hours`; otherwise R5's caution applies. The in-game check that the facility id equals the delivery root for the owner's facilities is a live check listed in section 9 and T10.

**R5. Cautions, not silence.** A supply source that could hide supply and was not read never becomes "zero supply" and never blocks a proposal. It adds a named caution to the proposal, and the pilot still confirms any action:
- `orders_not_read`: no character has the orders grant enabled, or the observed set is truncated (more than the cap of 1,500 orders).
- `orders_stale`: the latest observation is older than `OrdersMaxAge = 90 minutes` (ESI caches orders for 20 minutes; the source runs at the cache expiry).
- `jobs_not_read` and `jobs_stale`: as for orders, with `JobsMaxAge = 2 hours`.
- `estimate_unknown`: a method `pi` or `mining` is listed but its source is disabled or stale (stale-layout flag for PI, ledger older than 3 hours for mining). The estimate counts zero and the row says so.

A `can't tell` state (R1) is different and does suppress: without stock there is no baseline.

**R6. Estimates.** Only for a target that lists the method, and only as `assumed` values.
- **PI:** the sum of `colonies.ExpectedLine` of the target type whose `Until`, when present, is after `now`, and whose forecast lands inside the horizon `H` (default 7 days, 1 to 30). A forecast has no destination place, so it counts for a target only when the pilot set the `pi` flag, meaning "my PI output ends up here". The quantity counted is the forecast as the colonies module states it, never recomputed here. The P08 planner may claim the same forecast for a goal; the one-half cap in R3 bounds the overlap, and the limit is stated on the page.
- **Mining:** the ledger gives ore mined per day, system and type for the last 30 days. It is history: ore already mined is in the assets once synced. So only a **rate** is an estimate: `rate = floor(mined in the last 7 complete days / 7)` per day, and `estimate = rate * H`, for the same item type as the target only. Compressed ore, minerals and reprocessing are not matched. The ledger does not say where the ore was taken to; a target that lists `mining` is saying "my mining ends up here".
- A forecast or rate older than its staleness limit counts zero and raises `estimate_unknown`.

**R7. Order values.** An open buy order carries its price from ESI as a JSON number. It is read as the text of the number through `money.ParsePrice` into integer hundredths; a price with more than two decimals, or a negative or absent price, makes that order invalid: it counts no supply, it is counted in `skipped_invalid` for the sync, and the row says so. An order's open value is `price_hundredths * volume_remain` by the checked multiply; on overflow the value is unknown (`too_large`), never zero or a wrapped number. Example: 525 hundredths (5.25 ISK) and 3,000 remaining give 1,575,000 hundredths, shown as 15,750.00 ISK. The total of a target's order values is a sum of known values; if any order has an unknown value the total is unknown. The value is shown and never used in a rule.

**R8. Dismiss ("Not now").** A dismissal stores the target id, the proposal's fingerprint, the proposed quantity `n` and the time. A dismissal hides the proposal until any of these: the target is edited (its version changes); the current `n` reaches 1.5 times the dismissed `n` (`n_now * 2 >= n_dismissed * 3`); or 7 days pass (`DismissDays = 7`). The page lists dismissed proposals with "Restore". The dismissed target row is still shown with its true state.

### 4.3 States

| State | Meaning | Proposal? |
|---|---|---|
| `ok` | `P >= R` | No |
| `short` | `P < R`, stock known | Yes, unless dismissed |
| `can't tell` | no stock data, or stock older than 3 hours, or an arithmetic overflow (`too_large`) | No, with the reason named |
| `off` | the pilot paused the target | No |

### 4.4 One proposal, never one per sync

The proposal is a **pure function of current state**: the same inputs give the same `n` and the same fingerprint, however often the page is read and however often a sync runs. Nothing is written on read and no job creates proposals. What is stored is the pilot's act:
- An acceptance `(target, seq)` with `seq = target.accept_seq + 1` is written in one transaction that also bumps `accept_seq`; the unique key makes a repeat of the same click a no-op. The return line carries `stockpile:{target}:{seq}`, and the trip port adds one line per `(trip, reference, type)`.
- Once the line exists it counts as confirmed supply (R2), so the proposal shrinks or disappears on the next read. If the pilot cancels the trip the line stops counting and the proposal comes back, by the same function. L05 never cancels anything.
- A second acceptance is possible only for what is still missing, and it gets the next `seq`.

The fingerprint is a digest of `(target version, onHand, confirmed, estimateCounted, n, cautions)`. Today uses it as `Evidence`; a snooze holds only while it stays equal (ADR 0039).

### 4.5 Accepting a purchase

The accept call carries the target id, the target version, the quantity the pilot saw, and the chosen trip, its version and hold. The service recomputes the proposal. If `n` or the fingerprint differs it answers `changed` and the page reloads: the pilot never confirms a number that has moved. Otherwise, in two steps so that no transaction spans another module (AGENTS.md):

1. Insert the acceptance row `(target, seq, state = pending)` and bump `accept_seq`, in one transaction.
2. Call `ReturnLines.AddReturnLine` with the reference. It is idempotent per `(trip, reference, type)`. On success mark the row `placed`. On failure leave `pending` and return the port's typed error; a retry by the pilot reuses the same `seq`.

A `pending` row whose line does not exist counts no supply (only existing trip lines count), so a crash between the steps cannot hide a need. Rows beyond 50 acceptances per target are pruned oldest first at insert.

### 4.6 Build handoff

"Open in planner" is a link to `/app/planning/build?product={type}&units={n}` (the L04 handoff). It writes nothing. The pilot creates the tree there; when a job is installed it shows up as confirmed supply (R2). Between the tree and the job the proposal stays, and the pilot can use "Not now". This gap is stated and is a reconsideration trigger (ADR 0049).

### 4.7 PI and mining as methods

`pi` and `mining` are never actions. They say where supply comes from and feed R6. A proposal for a target that lists `pi` and `buy` offers buy.

### 4.8 Failure and stale-data behaviour

- A neighbour that cannot answer (inventory, industry, colonies, trips) fails the whole read with a typed error naming the source; a failed read is never treated as empty stock or empty supply. A neighbour that is switched off gives the matching caution, or `can't tell` for stock.
- A sync that fails leaves the last observation with its `observed_at`; the rules age it out (R5). The source stores a whole new set per character in one transaction or nothing, as industry's observations do.
- A character removed or its grant revoked: its orders, ledger rows and sync marks are deleted with it (the listener pattern inventory and industry use), and its stock leaves R1, which can turn a target `can't tell` or `short`, never silently `ok`.
- An `ok` target whose sources have all gone stale becomes `can't tell`, not `ok`: a stale read is not a full stockpile.
- Every error shown to the pilot is a fixed sentence without internals.

### 4.9 Budgets

| Budget | Limit | Basis |
|---|---|---|
| Targets per workspace | 100 | Cap with a typed `target_limit`; at most one per `(location, type)` |
| Market data | **0 extra markets** | D3 a: L05 holds no demand and reads no price |
| Read time | p95 at most 50 ms for 100 targets, 2,000 stock groups and 1,500 orders, over in-memory ports | Measured by a T6 benchmark, recorded in this document when it exists; Today evaluates on every view, so the bound matters |
| Neighbour reads per evaluation | 6 (stock, jobs, trip lines, forecasts, orders, mining), each one batch | No per-target read |
| Orders stored | at most 1,500 per character; more marks the set truncated (`orders_not_read`) | Expected to exceed any normal pilot's open orders |
| Mining rows stored | at most 5,000 per character | 30 days of `(date, system, type)` entries |
| ESI (per character, only when the scope is enabled) | orders at the ESI cache expiry (20 minutes, about 3 requests an hour), mining about once an hour | The two sources are new polls per character. They are private data, not shared market data, so the "never poll per user for shared data" rule is unaffected. T3 and T4 measure the real request count per hour and the token cost; the numbers here are expectations, not measurements |
| Acceptances kept | 50 per target | Oldest beyond that pruned at insert |

### 4.10 Integers and overflow

A sum above `MaxQuantity` or a multiply that overflows 64 bits is `too_large`: the target is `can't tell` with that reason and no proposal. A target, reorder point or lot outside `1 .. MaxQuantity` (with `R <= Q` and `L <= Q`) is refused at write time with `invalid_target`.

## 5. Interfaces and module boundaries

**Where it lives: a new module `modules/stockpile`.** Pure rules in `stockpile/domain`, use cases in `stockpile/application`, store, ESI sources and routes in `stockpile/adapters`. Reasons, against the alternatives in ADR 0049: inventory is a leaf today (it reads no other module) and would have to read industry, colonies, logistics and market orders through ports; planning's application package is already large and ADR 0047 names L06 as the moment to split it; a new module makes the boundary `go run ./cmd/importcheck .` checks. It depends on `kernel` and platform packages only.

All ports are **defined by stockpile** (`stockpile/application/ports.go`) and adapted in `internal/app`; none returns a storage or transport type. Types two modules must agree on already live in `kernel/inventory`, `kernel/colonies`, `kernel/trips` and `kernel/attention`; L05 adds **no kernel package**.

| Port | Methods | Provider |
|---|---|---|
| `Stock` | `Read(ctx, a, wants []Want) ([]Position, error)`. A `Want` is `(type, location, optional source)`. A `Position` is the free units per source (`Available + Floor`), each with its kind (character or manual) and `ObservedAt`, and names the enabled character sources that have no fresh snapshot | inventory service (T5) |
| `Jobs` | `Incoming(ctx, ws, types []id.Type) ([]JobOutput, error)`: product, quantity (`runs * units_per_run`), facility, state, character, `EndsAt`, with the observation time of the set and whether the source is enabled | industry (T5) |
| `TripLines` | `OpenLines(ctx, a, prefix string) ([]TripLine, error)`: reference, type, quantity, delivered, trip state | logistics, adapted like planning's `Trips` (T5) |
| `Forecasts` | `Expected(ctx, ws) ([]colonies.ExpectedLine, error)` | colonies (same shape as planning's port) |
| `ReturnLines` | the existing `kernel/trips.ReturnLines` (`OpenTrips`, `AddReturnLine`) | logistics |
| `Names` | item and location names, and private aliases | inventory catalog and aliases |
| `Store` | targets, settings, acceptances, dismissals, orders, mining, all scoped to a workspace | stockpile's own pgstore |
| `attention.Source` | implemented by stockpile (`Module() = "stockpile"`, `Items`) | the existing Today port |

Stockpile owns the orders and mining observations and their two grants sources (T3, T4), as inventory owns asset snapshots, because nothing else consumes them.

**Failure behaviour, security and isolation.** As L04 (section 5 there): every method takes the session actor; the workspace always comes from the session and never from a body; every write needs the mutation token and the version the pilot saw; a foreign id is `not_found`; a missing scope is an unknown, not an error; no secret, token or hostname reaches a log, a figure or an error. The two new scopes are requested only when the pilot enables the source on the grants page (P02). A pilot who never enables them gets `orders_not_read` and no mining estimate, and every other part of L05 works.

## 6. Persistence, routes, page

### 6.1 Migrations

One shared history in `migrations/postgres/`. The numbers in use are 0001 to 0003, 0010, 0020, 0030 to 0039 (planning, full), 0040 to 0046 (industry), and 0050 to 0052 (Today 0050; market data 0051 and 0052). Planning's own overflow range stays reserved as ADR 0047 left it (0060 to 0069). **Stockpile takes 0070 to 0079**, so it collides with nothing reserved and leaves industry's free 0047 to 0049 and the free 0053 to 0059 untouched. L05 uses 0070, 0071 and 0072 and keeps 0073 to 0079 free. Each is numbered above 0052, so the runner applies them in order on any existing history; T2 proves it applies on a history that ends at 0052.

| Migration | Tables |
|---|---|
| `0070_stockpile_targets.sql` | `stockpile_settings` (one row per workspace: horizon days, version); `stockpile_targets` (id, type, location, target quantity, reorder point, lot, methods, optional source, paused, `accept_seq`, version, timestamps; unique `(workspace_id, location_id, type_id)`); `stockpile_acceptances` (target, `seq`, type, quantity, trip reference, state `pending` or `placed`, time; unique `(target, seq)`); `stockpile_dismissals` (target, fingerprint, dismissed `n`, time) |
| `0071_stockpile_orders.sql` | `stockpile_orders` (workspace, character, order id, type, location, `is_buy`, remaining, total, price in hundredths, issued, duration days); `stockpile_order_syncs` (workspace, character, `observed_at`, `truncated`, `skipped_invalid`) |
| `0072_stockpile_mining.sql` | `stockpile_mining` (workspace, character, date, system, type, quantity); `stockpile_mining_syncs` (workspace, character, `observed_at`) |

Every table references `accounts_workspaces ON DELETE CASCADE`, carries a `workspace_id` check and filters on it in every query, and is removed by a `StockpileEraser` registered like the others, with its test. SQL goes through the checked-SQL manifest (`sql/`), regenerated in the same task. Module tables carry the prefix `stockpile_`. Quantities and prices are `BIGINT` integers; timestamps are UTC milliseconds.

### 6.2 Routes

All need the session; every write needs the mutation token and the version; the workspace is the session's. Added to `contracts/http/routes.csv` and `v1.openapi.yaml` with their tests in the same commit ([ADR 0041](../../adr/0041-go-contracts-and-wire-forms.md)), Go-only in the parity guard. ISK and quantity fields are text on the wire, as the other planning routes do.

| Route | Purpose |
|---|---|
| `GET /api/v1/stockpile` | every target evaluated: state, numbers, evidence, cautions, proposal, and the sources counted with ages |
| `POST /api/v1/stockpile/targets`, `PUT` and `DELETE /api/v1/stockpile/targets/{id}` | create, replace (with the version), delete |
| `POST /api/v1/stockpile/targets/{id}/accept` | accept a buy: trip, trip version, hold, quantity seen; answers `changed` when the proposal moved |
| `POST /api/v1/stockpile/dismissed`, `DELETE /api/v1/stockpile/dismissed/{target}` | "Not now" and restore |
| `GET` and `PUT /api/v1/stockpile/settings` | the horizon, and the list of characters with the orders and mining grants enabled |

Error codes are stable, carry no cause and reuse the existing words (`conflict`, `not_found`, `unavailable`); new: `target_limit`, `invalid_target`, `changed`.

### 6.3 Today

`stockpile.Source` returns at most one item per short target, key `stockpile:{target}:short`, source `stockpile`, title naming the item and place, link `/app/stockpile`, `ObservedAt` the oldest stock observation used, `Evidence` the fingerprint. **Band:** `NeedsNow` when `onHand + confirmed = 0` (out of stock and nothing on the way: running out costs ISK); otherwise `WorthALook`. A `can't tell` target gives no item: Today already reports a source that cannot be read through the sync-error item of `grants`. Items resolve from evidence, never from a click; a snooze follows the existing rule.

### 6.4 Page outline

`apps/web`, built per [frontend.md](../../development/frontend.md) and [DESIGN.md](../../../DESIGN.md), with names from the L03 names read: the target table; the proposal panel with the evidence list and cautions; the target editor (item search, place picker from the pilot's stock and aliases, the three numbers with bubbles, methods); the accept dialog (trip and hold pickers, the recomputed quantity); the dismissed list; empty and error states (no target yet, a neighbour is down, no stock data, "orders not read").

## 7. Acceptance scenario "keep the home station stocked"

Invented type and location ids and numbers with the same shape; they are not SDE data or market prices.

1. The pilot has two characters and a manual entry at the home station. A target of 20,000 fuel blocks, `R = Q`, `L = 100`, methods `buy` and `pi`. Stock, one buy order (525 hundredths, 3,000 remaining), one running job (50 runs of 40), one trip line (1,000 left) and a PI forecast of 5,000 are arranged as in the R3 example. The page shows `onHand = 7,000`, confirmed 6,000, `estimateCounted = 3,500`, `P = 16,500`, `n = 3,500`, and the order's open value 15,750.00 ISK, each to the unit.
2. Reading the page ten times, and running the asset sync ten times, changes nothing and creates no row: one proposal.
3. The pilot accepts a purchase on an open trip. Exactly one return line with `stockpile:{target}:1` appears on that trip. Repeating the request adds no second line. The next read counts the line as confirmed supply and shows the new position.
4. The trip is cancelled: the line stops counting and the proposal returns at the same `n`. Nothing was cancelled by L05.
5. The pilot dismisses a proposal of 3,500. It stays away at a later 3,500 and 5,249, returns at 5,250 (`5,250 * 2 >= 3,500 * 3`), after a target edit and after 7 days, each tested with the manual clock.
6. The newest snapshot of character A is 4 hours old: the target is `can't tell` with the reason, no proposal, no Today item, and it is not shown as `ok`. A fresh snapshot restores it.
7. The orders grant is off: the proposal appears with `orders_not_read`. With it on and a synced order the caution is gone and the supply counts.
8. A sell order of the same item counts nothing. An order with a three-decimal price is skipped and counted in `skipped_invalid`. An order whose price times remaining overflows shows an unknown value and still counts its units.
9. Stock of 0 with nothing on the way gives a Today item in `NeedsNow`; stock of 6,000 with confirmed supply 0 gives `WorthALook`.
10. "Open in planner" opens the L03 planner with the item and `n` filled in; it creates nothing.
11. Another workspace sees none of this, and deleting the account removes every stockpile row.

T10 runs it over the real modules in `internal/app`, as the L03 and L04 end-to-end tests do.

## 8. Not in L05

- Placing, changing or cancelling a market order, starting a job, moving an item or any game action. No automation of any.
- Prices or profit on a proposal (D3 a); build-versus-buy comparison (that is L03); choosing a hub.
- A target that protects stock from goals (D1 a): a per-location floor is a change to ADR 0030.
- Corporation stock, hangars of other pilots, contracts as supply (P04 obligations stay obligations).
- Matching compressed ore, minerals or reprocessing outputs to an ore target.
- Counting an open planner goal as supply before its job exists (section 4.6).
- Discord messages or digests. Reconsider with a Today digest.
- Combined trips and surplus exports (L06).
- A history of stock levels over time.
- Any new infrastructure: no new database, queue, broker or service.

## 9. Risks

| Risk | Effect | Mitigation |
|---|---|---|
| A job's delivery place differs from its facility (R4) | Supply counted at the wrong place, so a target looks covered or short | The row says "counted at the facility"; a live in-game check of the owner's facilities is named in T10 and not claimed until run |
| PI forecast claimed by both a P08 goal and a target | The same 5,000 units lower two shortfalls | The one-half cap, the `estimate` label, the note on the page; not coordinated with planning (reconsider in the ADR) |
| Orders or jobs unread | A proposal duplicates an order that exists | Cautions (R5) on the proposal, and the pilot confirms each action; never counted as zero silently |
| The pilot builds from the proposal and the proposal stays until a job exists (section 4.6) | A proposal the pilot already acted on | "Not now"; named limitation; reconsider trigger |
| A delivered trip line not yet in the snapshot (R2) | A short window where a unit is in neither stock nor supply | The error is towards proposing early; at most one sync interval (1 hour) |
| Two new ESI scopes | More consent for the pilot, more polls per character | Opt in per character; measured in T3 and T4; failure of either source leaves every other part working |
| Mining ledger as rate | A rate can mislead after a change of habit | Basis `assumed`, labelled, one-half cap, same-type only, cut line D5 (b) |
| Today runs the evaluation on every view | A slow Today | A bound of 50 ms at the largest size, a benchmark, and a process-local cache named as the remedy, not built |
| Three stock numbers (floor, reservation, target) confuse the pilot | Wrong expectation of what is protected | The editor's information bubbles and the row state the difference; D1 (a) stated on the page |

## 10. Engineering defaults

Decided here; the owner may veto any of them by commenting on the PR.

1. A new module `stockpile`, not inventory and not planning (section 5, ADR 0049).
2. Computed on read, in memory; nothing is stored that can go stale except the order and mining observations, which are the source's own data with an `observed_at`.
3. `R` defaults to `Q`; the lot defaults to 1; proposals round up to the lot.
4. Stock that counts is free units: `Available + Floor`.
5. `StockMaxAge` 3 hours, `OrdersMaxAge` 90 minutes, `JobsMaxAge` 2 hours, mining ledger 3 hours.
6. Estimates: horizon 7 days (1 to 30), one-half cap, same-type mining match only.
7. Dismissal ends at a target edit, 1.5 times the dismissed quantity, or 7 days.
8. At most 100 targets per workspace, one per `(location, type)`; 50 acceptances kept per target; orders capped at 1,500 and mining rows at 5,000 per character.
9. Migrations 0070 to 0072; 0073 to 0079 reserved; planning's 0060 to 0069, industry's free 0047 to 0049 and the free 0053 to 0059 untouched.
10. The buy handoff is an acceptance row plus the existing trip port, in two steps; the build handoff is a link.
11. Today: `NeedsNow` at zero on hand and zero confirmed, `WorthALook` otherwise; no item for `can't tell`.
12. No Discord message in L05.
13. Routes under `/api/v1/stockpile`, Go-only in the parity guard; error codes `target_limit`, `invalid_target`, `changed`.
14. The orders and mining sources live in stockpile, registered as grants sources, with scopes enabled per character on the grants page.
15. The reference on a trip line is `stockpile:{target}:{seq}`; planning's `planning:` references are untouched.
16. An invalid order price skips that order and is counted, never rounded.

## 11. Test-first implementation plan

Each task is one thread. Each starts with a failing test, then the minimum code, then refactor. Each ends with `gofmt -l .` empty, `go vet ./...`, `go run ./cmd/importcheck .` printing `importcheck: ok`, `go test -race -count=1 ./...` on throwaway PostgreSQL and Redis containers, `bash scripts/check-docs.sh`, and the document updates it names. This change starts none of them.

Order: the owner answers D1 to D5 first. D1 and D3 add no code under the recommended answers; D2 and D4 shape T1; D5 decides whether T4 is built now. **T1 first (skeleton and pure rules). Then T2, T3, T4 and T5 run in parallel** (they touch separate packages; the wiring in `internal/app` is the only shared file, and each adds one block). **T6 needs T1 to T5** (T4 only when D5 is (a)). **T7 and T8 need T6 and run in parallel. T9 needs T7. T10 needs T7, T8 and T9.**

**T1. Module skeleton and pure rules (`stockpile/domain`).** Tests first, as table cases in new `contracts/cases/stockpile/*.json` read by `domain/cases_test.go`: `OnHand` (free units, floor counted, reserved not counted, stale and absent sources); confirmed supply per rule R2 (expired order, sell order, delivered job, cancelled trip, line with delivered units); `Position` with the R3 example to the unit and with `L = 1,000`; the estimate cap at zero, at exactly half and above; `ceil` to the lot and the `MaxQuantity` cap; states and reasons; the fingerprint change cases; the dismissal return rule at the boundary (`n_now * 2 = n_dismissed * 3`) and at 7 days; order values (525 x 3,000; overflow to unknown; three-decimal price invalid). Property tests: no overflow wraps (`too_large`), the result is independent of input order, more confirmed supply never raises `n`, more stock never raises `n`, unknown stock never yields a proposal, a stale estimate counts zero. Also: the module directory, its config switch (`STOCKPILE__ENABLED`), eraser registration stub, and `go run ./cmd/importcheck .` green. Acceptance: all pass with `-race`; no I/O or clock in the package; [adding-modules](../../development/adding-modules.md) followed.

**T2. Targets store (`stockpile/adapters/pgstore`, migration 0070).** Tests first: the migration applies on a database whose history ends at 0052; target unique per `(location, type)` and capped at 100; bounds checks (`1 <= R <= Q`, `L <= Q`); version guard on update and delete; `accept_seq` bump and acceptance unique per `(target, seq)` in one transaction; `pending` to `placed`; pruning beyond 50; dismissals; `StockpileEraser` removes every row of one workspace and only that workspace, in any order; another workspace cannot read or change any row. Acceptance: pgstore tests; SQL manifest regenerated; [database](../../architecture/database.md) updated.

**T3. Open market orders source (`stockpile/adapters/esi`, `.../pgstore`, migration 0071).** Tests first against a fake ESI: reads `/characters/{id}/orders/` with the scope `esi-markets.read_character_orders.v1`; replaces a character's whole set in one transaction; an order with a three-decimal, negative or absent price is skipped and counted; more than 1,500 orders marks the set `truncated` and stores none beyond the cap; sync marks carry `observed_at`; the source reports the ESI cache expiry through `grantsync.Report`; a missing or revoked scope is a disabled source, not an error; secrets never reach a log or an error; another workspace sees nothing. Acceptance: source and store tests; the scope added to the grants catalog and to the scope lists in [eve-esi](../../integrations/eve-esi.md) and [authentication](../../security/authentication.md); a measured request count per hour for one character recorded in this document.

**T4. Mining ledger source (`stockpile/adapters/esi`, migration 0072).** Only if D5 is (a). Tests first: reads `/characters/{id}/mining/` (paged) with `esi-industry.read_character_mining.v1`; replaces the set atomically; caps at 5,000 rows; a malformed entry is skipped and counted; the seven-day rate rule of R6 over a fixture (`floor(sum of 7 complete days / 7)`), including a gap day, a partial current day that is excluded, and ledgers shorter than seven days. Acceptance: source and store tests; scope documented; measured page count recorded.

**T5. Neighbour adapters (`internal/app`, with the three providers' tests).** Tests first: `Stock.Read` over inventory returns free units as `Available + Floor`, per source with `ObservedAt`, and names enabled sources that have no snapshot; `Jobs.Incoming` over industry returns `runs * units_per_run` with the facility, excludes delivered and cancelled jobs, and reports an unreadable product; `TripLines.OpenLines` over logistics lists lines by reference prefix with `quantity` and `delivered`, excludes cancelled trips, and matches the prefix exactly (`stockpile:ab:` must not match `stockpile:abc:`); another workspace sees nothing; compile-time assertions that each adapter satisfies its port; `importcheck` green (no module imports another). Acceptance: provider conformance tests; no change to inventory, industry or logistics rules.

**T6. Use cases (`stockpile/application`).** Needs T1 to T5. Tests first: `Evaluate` over fakes reproduces section 7 steps 1, 2 and 5 to 9 to the unit; a port failure fails the read and is never read as empty; a switched-off neighbour gives the matching caution or `can't tell`; reading ten times writes nothing; `Accept` is two-step and idempotent (a repeat adds one line; a crash after step 1 leaves `pending` that counts no supply; a moved proposal answers `changed`); dismiss, return and restore; the 100-target limit; workspace isolation; a benchmark with 100 targets, 2,000 groups and 1,500 orders records the p95 and fails over 50 ms. Acceptance: application and pgstore tests; the benchmark number recorded here.

**T7. Routes and contracts (`stockpile/adapters/web`).** Needs T6. Tests first: every route needs the session and, for writes, the token and the version; a foreign id answers not found; error codes are stable and carry no cause; every answer validates against the OpenAPI file; quantities and ISK are text. Acceptance: `contracts/http/routes.csv`, the OpenAPI file, the parity guard list and the envelope test updated in the same commit; [web API](../../integrations/web-api.md) updated.

**T8. Today source (`stockpile/application`, `internal/app`).** Needs T6; parallel with T7. Tests first: one item per short target with the stable key; band `NeedsNow` at zero on hand and zero confirmed and `WorthALook` otherwise; no item for `can't tell`, `ok`, `off` or a dismissed proposal; `Evidence` equals the fingerprint, so a snooze holds until the evidence changes; a port failure is `attention.ErrUnavailable` with no cause text; the Today view over the real console lists it. Acceptance: attention tests; the source list of [ADR 0039](../../adr/0039-today-attention-port.md) updated.

**T9. Web page (`apps/web`).** Needs T7. Tests first per [frontend.md](../../development/frontend.md): rendering from fixtures; unknown shown as unknown and never as zero; `can't tell` with its reason; the evidence list with ages; cautions; estimates labelled; the editor with information bubbles on every option; the accept dialog with the recomputed quantity and the `changed` reload; "Open in planner" opens the build page prefilled with `product` and `units` (the build page has read them since L04 T9); the dismissed list with Restore; empty and error states. Acceptance: the document's test and build commands pass; the page follows `DESIGN.md`.

**T10. End-to-end and documentation (`internal/app`).** Needs T7, T8 and T9. Tests first: `internal/app/l05_stockpile_e2e_test.go` runs section 7 over the real modules (real PostgreSQL and Redis, a manual clock, a fake ESI) through the HTTP routes, including an account deletion with stockpile rows; passes with `-race` three times in a row; a mutation of each of three rules (the estimate cap, the stale-stock gate, the confirmed-supply subtraction) makes it fail. Then [project status](../../project-status.md), the roadmap, the production loop design and the personal-modules note record L05 as built and point here, with the limitations of section 9 and the live checks not run named (the job-facility check of R4, and one real order and one real ledger read).
