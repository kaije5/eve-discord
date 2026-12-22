# L02 · Today page, module pages, settings rule · design

**Status:** written 2026-12-23 without a live owner. The calls the [production loop design](2026-12-23-production-loop-design.md#l02--today-page-module-pages-settings-rule) left to L02 are made here as proposals, each with its alternatives, and are recorded in [ADR 0038](../../adr/0038-today-attention-port.md). The owner confirms or changes them at review; open questions are at the end. This is a plan for work on branch `feat/l02-today-page`, not a shipped feature until it merges.

## Intent

A pilot opens EVE Companion and sees, in order, what needs them: an extractor about to stop, a job finished but not delivered, a contract deadline, goods in their custody, a goal stuck on a missed pickup, data that stopped syncing. Today every module has its own page or none. L02 adds one home page that merges what each module says needs attention, plus the missing pages for industry, colonies and planning, and a settings layout in which no option is unexplained.

## Goals

- `/app/` opens on **Today** with three bands: **Needs you now**, **Blocked goals**, **Worth a look**.
- Every item carries its band, a due time (or none), a title, the source module, a link to the detail page and the time its data was observed.
- An item leaves **by itself** when the evidence changes (the next sync or a recorded action). There is no "done" button.
- A pilot can **snooze** an item. The snooze survives refresh and stays until the evidence behind the item changes.
- Web pages for **industry**, **colonies** and **planning** over the console ports that already exist.
- **Settings** grouped by category, every option with an information bubble; the rule is written into `docs/development/frontend.md` and `DESIGN.md`.

## Non-goals

- A Discord digest (decided later, see D3).
- Goal creation or the build tree in the UI (L03), blueprints from ESI (L01), a profit list (L04).
- Every console action on the new pages. L02 ships the actions that resolve a Today item (see D8); the rest stay console-only and are listed as limitations.
- New ESI scopes. Every source reads data the modules already keep.

## Anti-goals

- A "done" or "dismiss forever" click that hides a problem the evidence still shows.
- An unknown shown as zero, a forecast as stock, a finished-but-undelivered job as delivered. Items say "unknown" in words.
- A source failing silently: if a module cannot answer, Today says so and still shows the others.
- One module importing another. One user seeing another workspace's item or snoozing a foreign key.
- Notification noise: Today never sends anything.

## Constraints

[AGENTS.md](../../../AGENTS.md) and the [shared module rules](2026-12-17-personal-modules.md#shared-rules). Modules depend on `kernel` only. Authorization sits in services and uses the session's workspace; a key from another workspace answers `NotFound`. Migrations 0050 to 0059 (PostgreSQL history). L01 runs in parallel and touches `wiring.rs`, config, the docs index and `project-status.md`, so L02 keeps edits there small and expects a rebase that renumbers the ADR and migrations.

## Approaches

**A. Port implemented by each module (chosen, as the production loop design proposed).** `kernel` defines `AttentionSource` and `TodayConsole`. Each of colonies, contracts, logistics, industry, planning and grants implements `AttentionSource` over its own data. A new module `modules/today` merges, ranks and applies snoozes. One endpoint. Trade-off: each module must keep a cheap read path.

**B. The browser calls every module and merges.** Rejected in the parent design: ten requests, ranking in the frontend, nothing reusable for Discord.

**C. A stored feed table every module writes.** Rejected for now: a second copy of state that can drift and a write on every sync. Reconsider if the read is slow.

**D. Put the merge inside `accounts`' web layer.** Fewer files, but accounts would hold ranking and snooze rules and no other channel could reuse them. Rejected.

## Decisions

### D1 · Item shape

```
AttentionItem { key, source, band, due, title, detail, link, observed_at, evidence }
```

- `key` is stable and unique per workspace (`colonies:extractor:{character}:{planet}:{pin}`). It contains no secret and is never shown.
- `evidence` is a short fingerprint of the facts the item rests on (for an extractor: the expiry time and its state; for a contract: the deadline and phase). The snooze is bound to it.
- `link` is a path under `/app/`. `detail` is plain text. Text never shows an id (frontend copy rule), so titles use names the module already holds (plan name, goal name, trip name, contract title) or plain words ("An extractor"), and the link leads to the row.
- `observed_at` is when the underlying data was read (layout read, contract sync, sync run). `None` for facts the module itself holds (a job's end time recorded by the pilot).

### D2 · Bands and first sources

| Source | Item | Band | Due | Evidence |
|---|---|---|---|---|
| colonies | Extractor program ends within 24 h, or has ended and no sync showed a restart | Needs you now | expiry | expiry and state |
| colonies | Unrouted extractor, missing factory input, stale layout | Worth a look | none | the flag set |
| contracts | Accepted or open obligation with a deadline within 24 h, or overdue | Needs you now | deadline | deadline and phase |
| contracts | Contract ESI no longer lists, disagreeing acceptance records, reconciliation needing review | Worth a look | none | the condition |
| logistics | Trip with goods in the pilot's custody (collected, not delivered, returned or lost) | Needs you now | none | phase and units in custody |
| industry | Plan `Finished`: job ended, output not delivered | Needs you now | end time | status and end time |
| planning | Each `GoalView::exceptions` entry (`MissedPickup`, `CommittedOutdated`) | Blocked goals | none | exception kind and line revision |
| grants | Grant needs reauthorization | Needs you now | none | grant status |
| grants | A sync source stale, rate limited or failing | Worth a look | none | source state and last completion |

The 24-hour horizon is a constant of the colonies and contracts sources, not a setting (a setting without a user need is an unexplained toggle). The existing reminder runners keep their own lead times; Today is the pull view and sends nothing.

### D3 · Discord digest: later (not in L02)

Colonies and contracts already send private reminders; a digest would repeat them in a third form. A digest needs its own consent, cadence and quiet-hours rules and a place in the outbox, which is a design of its own. The `AttentionSource` port is what a digest would read, so deferring costs nothing. **The P08 requirement "private reminders in Discord for exceptions" keeps its home as a later item** (name it L02b if the owner wants it). Open question 1.

### D4 · Ranking inside a band

Order by due time ascending (overdue first, because an earlier due time is a smaller number), items without a due time after those with one; then a fixed rank per item kind (the order of the table above, top first); then the key, so the order never flickers between refreshes. No score, no ISK weighting: most items have no known ISK value and unknown must not become zero.

### D5 · Snooze storage and semantics

- Table `today_snoozes (workspace_id, item_key, evidence, snoozed_at)`, primary key `(workspace_id, item_key)`, deleted with the workspace. PostgreSQL, because a snooze is the pilot's own decision and Redis holds only what can be rebuilt.
- An item is hidden while a snooze row exists **and its stored evidence equals the item's current evidence**. When the evidence differs (the extractor ended, the contract moved) the item shows again and the stale row is replaced the next time the pilot snoozes it.
- Snoozing has no timer in L02. "Until the evidence changes" is the rule the owner set.
- A snooze row is deleted when its item is gone from a source that **answered** (the problem resolved), so a later recurrence is not hidden by an old click. A source that failed prunes nothing.
- Snoozing needs the key to be among the workspace's current items; otherwise `NotFound` (foreign and invented keys look the same). At most 200 snoozes per workspace.
- Snoozed items are listed under a collapsed "Snoozed (n)" with "Show again", never silently gone.

### D6 · Failing sources

A source that errors with `Unavailable` makes the response carry `sources: [{module, state: "unavailable"}]` and Today shows "Colonies could not be read. Items from it are missing." A source that answers `Disabled` is left out (module off). A source never blocks another.

### D7 · Read paths

Each source reads through the module's own service. Planning's console `overview` refreshes goals (an idempotent write that P08 defined) so the planning source calls it too: the exceptions are only true after a refresh. Loading Today therefore refreshes planning goals; this is stated in the ADR.

### D8 · Pages and actions

Industry, colonies and planning get read pages: list, status words, data age. Actions limited to those that resolve a Today item by a recorded action: **industry: record delivery**, **planning: replan a missed line**. Everything else stays in the console ports for later work. A page for a module that is switched off shows the standard notice, as the other pages do.

### D9 · Settings

Categories in the order Account, EVE access, Industry, Planetary industry, Market and hubs, Notifications. A category renders only when it holds at least one real option; none is invented to fill the list. Today: **Account** (character selection, sign out), **EVE access** (permissions), **Notifications** (Discord). Each option has an information bubble: a real button, named "About <option>", that opens a short text saying what it does and what it changes. The rule, the component and its accessibility are written in `frontend.md` and `DESIGN.md`.

## Left to the plan

Rust API names inside `modules/today`, SQL, the JSON shapes, component structure, the exact page layouts (impeccable flow against DESIGN.md), test lists.

## Open questions for the owner

1. Discord digest: confirm "later", or ask for L02b now.
2. Are the 24-hour horizons right for extractors and contracts?
3. Should a snooze also have an optional timer (for example "until tomorrow")?
4. Should a trip with goods in custody count as "Needs you now", or only after a time limit?
5. Which of the other console actions (add blueprint, create plan, install, goals) should the next UI pass add, given L03 will replace goal entry?
