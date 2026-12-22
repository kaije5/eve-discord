# ADR 0038: Today page and the attention port

## Status
Proposed 2026-12-23 for L02, written without a live owner; the owner confirms at review. Builds on [ADR 0027](0027-companion-web-and-discord.md) (shared services), [ADR 0033](0033-postgresql-and-checked-sql.md) and the [production loop design](../superpowers/specs/2026-12-23-production-loop-design.md). No new infrastructure and no new crate dependency. The number and the migration (`0050`) may be renumbered at merge, because L01 runs in parallel.

## Context
Each module knows what needs the pilot, and none can see the others. The pilot wants one page that answers "what needs me, in what order?". Items must disappear when the world changes, not when someone clicks. A snooze must not hide a worse situation later. Modules may not import each other.

## Decision
- `kernel` gains `AttentionSource` (a module returns typed `AttentionItem`s for a workspace) and `TodayConsole` (what the web layer calls: overview, snooze, unsnooze). A new module `modules/today` depends on `kernel` only. It holds the sources, merges them into three bands (`needs_now`, `blocked`, `worth_a_look`), applies snoozes and ranks.
- Items are **derived on every read** from each module's own data. Nothing stores the feed. An item leaves when its evidence leaves, for example when the next colonies sync shows a restarted extractor.
- **Ranking inside a band:** due time ascending (overdue first), items with no due time last, then a fixed kind rank, then the key. No ISK weighting: unknown values must not become zero.
- **Snooze** lives in PostgreSQL (`today_snoozes`, migration `0050_today.sql`, workspace-owned, cascade delete). An item is hidden while a row exists with the same `evidence` fingerprint as the item now has. A different fingerprint shows the item again. A row is removed when a source that answered no longer lists its key. Snoozing a key that is not a current item of the workspace answers `NotFound`. There is no timer. At most 200 per workspace.
- **Failure is partial.** A source returning `Unavailable` is reported in the response and the others still show. `Disabled` omits the source.
- **Authorization** is in `TodayService`: every call takes the session's workspace; sources receive only it.
- **Discord digest is deferred** (see Alternatives); the port is what it would read.
- **Planning's source calls the console refresh** (an idempotent write defined by [ADR 0037](0037-production-planner.md)), because exceptions are only true after a refresh.

## Alternatives
- **The browser merges module APIs.** Ten requests, ranking in the frontend, nothing Discord could reuse. Rejected.
- **A feed table every module writes.** A second copy of state that can drift, and a write on every sync. Rejected; reconsider if reads get slow.
- **Merge inside `accounts`' web layer.** Puts ranking and snooze rules in the wrong module and leaves no reuse. Rejected.
- **Snooze in Redis.** A snooze is a decision, not a cache; AGENTS.md says Redis must be rebuildable from the database. Rejected.
- **Snooze in the browser.** Forbidden by the frontend rules (no workspace data in storage) and lost across devices. Rejected.
- **Snooze with a timer only.** Hides a problem that worsens during the timer. Rejected as the default; a timer can be added later.
- **Rank by ISK at risk.** Most items have no known value and unknown would have to count as zero. Rejected.
- **A "done" click.** Lets the page disagree with the evidence. Rejected by the owner's rule.
- **Send a Discord digest now.** Repeats existing reminders, needs its own consent, cadence and outbox design. Deferred.

## Trade-offs
- Each Today load calls every enabled module. Cheap for a personal workspace; the planning refresh writes. If this grows, cache per workspace for a few seconds or move to a feed table.
- Evidence fingerprints are chosen per item kind; a wrong choice would hide too much or too little. Tests pin them for each kind.
- A snooze row can outlive its item if the source was down when it resolved; the next successful read prunes it.

## Consequences
- Migration `0050_today.sql`. `kernel` gains `attention.rs`. Colonies, contracts, logistics, industry, planning and grants each add an `AttentionSource` implementation. `accounts` gains `with_today`, `with_industry`, `with_colonies`, `with_planning` and the routes `/api/v1/today`, `/api/v1/industry`, `/api/v1/colonies`, `/api/v1/planning`. The web app opens on Today.
- `me.modules` reports `today`, `industry`, `colonies` and `planning`.
- No new configuration key: Today exists when at least one source is on (`TODAY__ENABLED` defaults to true).

## Reconsider when
- A Discord digest or push is wanted (read the same port).
- Loading Today takes long enough to notice.
- The owner wants a snooze timer or per-kind rules.
- Corporation features (stage C) need items for several workspaces or roles.
