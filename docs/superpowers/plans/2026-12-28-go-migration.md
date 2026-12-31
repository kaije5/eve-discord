# L02 to L03 · Go backend migration

**Owner direction, 2026-12-28.** Freeze product scope at L02, build Go beside Rust in this repository, retire Rust, then resume the [production loop](../specs/2026-12-23-production-loop-design.md) with L03. The migration is the next delivery cycle. This is a plan. No backend has been replaced and no deployment or data deletion is authorised by this document.

**Start here.** G00 records the baseline and decisions. G01 establishes the [interface specification](../specs/2026-12-28-go-interfaces.md) and executable examples. G02–G04 prove one complete workflow. G05 ports the remaining modules. G06–G08 prove parity, switch once and retire Rust. **L03 stays closed until G08 passes.** *Update 2026-12-31: the owner marked G08 completed with open follow-ups; L03 design is the next product task (see [G08](#g08--retire-rust-and-reopen-the-production-loop)).*

## Scope and baseline

- Use commit `568938508285aac9120ea6911425753304bb5525` on main as the L02 behavioral reference. It includes L01 and [Today](../../adr/0039-today-attention-port.md), twelve feature modules, fourteen PostgreSQL migrations through `0050_today.sql` and 523 entries in the checked SQL manifest. This is a source milestone. Verify the actual deployed image, flags and schema separately.
- Keep the existing web application, personal workspaces, public routes, Discord interactions, PostgreSQL history, Redis Streams, one application process and one operational topology. Rust remains the sole production backend until cutover. Go lives in `backend/` with independent builds and tests. No runtime bridge between languages.
- Preserve business records, valid account relationships, consent restrictions, stock, reservations, commitments, finance history, alerts, snoozes, completion evidence and exact ISK. Users may sign in and grant access again. Old sessions, credentials and pending execution attempts need no continuity. See [cutover](#g07--switch-production-once).
- Freeze new features on both implementations. Security fixes, correctness fixes and release blockers remain eligible. For each exception, record the Rust change, add its regression case to the shared suite and port it before sign-off. Never silently move the reference commit.
- Exclude L03 build trees, hub comparisons and automatic stock selection. Also exclude a Today digest, frontend redesign, corporation features, new infrastructure and a redesign of the database. Keep open live checks and unverified formulas visible.
- The previous 3–6 week estimate is a planning hypothesis. Re-estimate after G04 from review time, integration failures, coverage still unmapped and measured build times. Do not divide effort by agent count or use a date to waive a check.

## Work ownership and dependencies

Each row below can become a sequence of small, independently reviewed changes. Every change names its consumer and provider, files owned, prerequisites, failing case, acceptance evidence and rollback. Work on existing behavior starts from a failing test in Go and a verified example from L02. Mark a box only when its proof is recorded in [project status](../../project-status.md).

| Stage | Depends on | Accountable owner and handoff |
|---|---|---|
| G00 | L02 | Migration lead pins scope, release facts and architecture decisions. |
| G01 | G00 | Interface owner and first consumers freeze shared semantics and examples. |
| G02 | G01 | Platform owner delivers executable services, isolation, SQL checks, jobs and CI. |
| G03 | G01, integrated on G02 | Identity and transport owners supply authenticated actors, grants, ESI and private delivery. |
| G04 | G02 and G03 | Market owner proves the path from shared collection through private notification and measures iteration speed. |
| G05 | G04 | Feature owners deliver the dependency waves below. Integration owner wires each completed provider. |
| G06 | G05 | Verification owner reconciles every scenario and rehearses both cutover and recovery. |
| G07 | G06 and owner release decision | Operator switches a verified image, validates it and records the recovery point. |
| G08 | G07 and stable operation | Migration lead retires the Rust build and opens L03 on Go. *Completed by owner decision 2026-12-31; follow-ups open.* |

Use separate worktrees for independent packages. One integration owner coordinates edits to `backend/go.mod`, its lock data, shared contracts, migrations, route and job registration, CI and release files. Review each shared change with affected consumers first. A blocked consumer may develop against contract-tested doubles in tests. It cannot ship until the actual provider passes the same suite. Keep incomplete modules out of production wiring.

## G00 · Freeze L02 and establish the rules

- [ ] **G00.1** Capture the deployed image digest, migration versions and checksums, configuration key names, enabled features, schedules, routes and Discord registrations. Compare with the pinned source. Rehearse any gap from the deployed database through L02 on a restored copy. Find the supported Rust fallback for each schema.
- [ ] **G00.2** Record the [draft decision](#architecture-decision-for-g00) as the next ADR. Cross-link ADRs 0001, 0003 and 0033. Update `AGENTS.md`, the stack and build guidance, architecture map, dependency graph, testing and release instructions together. Scope Rust rules to the existing backend, Go rules to the replacement, PostgreSQL to both. Preserve historical specifications and state which decisions amend them.
- [ ] **G00.3** Inventory capabilities from `apps/companion/src`, `crates/kernel/src`, `modules/`, `apps/web/src/api.ts`, the SQL manifest and Rust tests. Cover flags, CLI operations, scheduled work, browser redirects, private administration, data deletion and disabled behavior as well as happy paths.
- [ ] **G00.4** Create a versioned coverage table under `contracts/`. For each scenario capture stable ID, originating test or requirement, owner, fixture, expected result and side effects, Go test, status and evidence link. Group equivalent Rust tests only with a rationale. Use separate states for unported, passed, approved reset, blocked, failed and live check pending. CI rejects unmapped cases and unexplained removals.
- [ ] **G00.5** Measure L02 on the intended development machine using the same workflow as G04. Capture operating system, cores, disk, caches, toolchain, flags and contention. Keep Rust cache improvements as a comparison. The earlier 79 s cold and 7.3 s cached checks used a pre-L02 RAM-backed copy and excluded linking. They are not a release benchmark.

**Exit** — An implementer can reproduce the baseline, identify which implementation owns production, name each accepted exception and run a Rust reference scenario without production credentials.

## G01 · Build the reusable contracts first

- [x] **G01.1** Pin the Go toolchain and dependency policy. Create `backend/go.mod`, the initial packages from the [interface design](../specs/2026-12-28-go-interfaces.md), independent CI and package import checks. Prove a forbidden sibling import fails. Compile a genuine first consumer with its provider. Avoid empty package scaffolds.
- [x] **G01.2** Establish IDs, workspace authority, clock, time units, typed errors, cancellation and money. Implement the shared ISK cases first, including signed results, overflow, unknown inputs, rounding, property tests and browser serialization. Test the wrong answer as a negative control.
- [x] **G01.3** Freeze L02 HTTP shapes and shared cases. Begin with sign-in, session identity, Today, snooze, inventory availability and a market quote. Add every route to the inventory. Ratify each remaining contract before its feature work starts. Define job schemas before producers and consumers separate.
- [x] **G01.4** Write the first consumer suites for inventory and attention. Cover reservation identity and concurrency, partial Today failures and stale evidence. Use the same input sets in Rust reference runs and Go tests. Implement concrete PostgreSQL proofs in G05. Demonstrate that changing a result unit or omitting a required field fails CI.
- [x] **G01.5** Set up an isolated comparison runner with a manual clock, deterministic IDs or explicit ID mapping, seeded workspaces, recorded synthetic ESI answers and a recording Discord sink. Keep all secrets, real characters and database dumps outside fixtures. Compare statuses, public responses, resulting business facts and intended external effects.

**Exit** — Two separate consumers can build against narrow capabilities. Changing a contract without updating a consumer fails a named test. A Go-only change can run the Go checks without compiling Rust.

**G01 result (2026-12-28), see [ADR 0041](../../adr/0041-go-contracts-and-wire-forms.md).** Met, with these limits: the comparison runner has a toy Go target and no Rust or production target until G02 adds an HTTP layer; only sign-in, session, Today, snooze and stock have frozen response schemas (the other routes keep method and path, bodies freeze with their module); PostgreSQL proofs for Go inventory are G05, while the Rust reservation runner already runs against PostgreSQL; the Go workflow is separate from `ci.yml`, which still runs on every change and was left untouched; the new GitHub workflow has not yet run on GitHub.

## G02 · Platform and operational foundation

- [x] **G02.1** Add the application entry point, configuration validation, secret redaction, cancellation, graceful shutdown, health, readiness, metrics and protected monitoring. Preserve feature combinations and fail startup on missing mandatory wiring. Establish an independent Go image that can serve the existing web assets.
- [x] **G02.2** Use [one migration history](../../adr/0033-postgresql-and-checked-sql.md). Keep applied SQL immutable. Verify the Go runner against existing SQLx versions, checksums, failed rows and migration locks. Test empty creation, upgrade from a restored database, second run, altered checksum and concurrent startup. Designate one migrator per environment. Verify backup, restore and release scripts still agree.
- [x] **G02.3** Replace the Rust source scanner with equivalent checks for Go queries. Map each old statement to a covered operation or documented retirement. Prepare literal queries on a freshly migrated database, check result and parameter shapes, test actual binding and decoding, and prove execution of every dynamic variant. Fail on unclassified SQL or missing execution evidence.
- [x] **G02.4** Implement bounded pools, lock ordering, guarded updates and replay-safe transaction retries. Persist domain writes and outbox records atomically. No transaction spans a network call. Prove rollback on failure between business write and outbox insertion.
- [x] **G02.5** Implement typed, versioned jobs, scheduler, outbox dispatcher, Redis Streams consumers, leases and completion guards. Specify correlation and idempotency keys, concurrency limits, deadlines, retry classes, rate-limit delays, dead letters, metrics and acknowledgment after commit. Persist delayed work. No sleeping worker or per-user loop.
- [x] **G02.6** Kill workers before and after commit, lose an acknowledgment, expire a lease and wipe a disposable Redis namespace. Confirm replay does not repeat completed effects. Restore the database and recover Go-era work once. Exercise every failure with controlled inputs and clocks.

**G02 result (2026-12-28), see [ADR 0042](../../adr/0042-go-job-engine.md) and [project status](../../project-status.md).** Met for the isolated Go deployment, with these limits: no job type is registered yet, so the shipped supervisor reads no queue (the engine is proved with test job types, including through the whole process in `internal/app`); retention pruning of finished rows is not ported; protected monitoring needs the G03 authorizer; Rust-to-Go migration interop was checked by hand and is not in CI; the in-test database copy is `CREATE DATABASE ... TEMPLATE` while the real `pg_dump` and `restore.sh` path is covered by `scripts/go-smoke.sh`; the Go workflow result is recorded in the pull request.

**Exit** — An isolated Go deployment starts, migrates, restores, exposes work evidence and recovers interrupted work. The Rust production image and default deployment are unchanged.

## G03 · Identity, EVE and Discord

- [ ] **G03.1** Port accounts, workspace resolution, optional Discord attachment, owner transfer, removal and erasers. Test two workspaces, several characters and replay of foreign or expired buttons. Require [identity and session rules](../../adr/0028-web-first-workspaces-and-eve-sign-in.md) on every path including callbacks.
- [ ] **G03.2** Port SSO, single-use actor-bound state, PKCE, callback isolation, session expiry, CSRF and least-privilege grants. Test failed consent, stale generation, refresh races, disconnect during sync and deletion with imports disabled. Protect newly issued credentials per [ADR 0029](../../adr/0029-credential-retention-and-grants-module.md). Never require Go to decrypt a Rust grant.
- [ ] **G03.3** Implement shared ESI adapters with required headers, cache validators, pagination consistency, timeouts, rate limits and typed upstream failures. Test stale snapshots and a failed final page. Prevent credentials from entering logs, errors, traces and fixtures.
- [ ] **G03.4** Verify the Discord client on user installs, DM and guild contexts, private replies, action ownership, command admission and allowed mentions. Inspect the actual outgoing payload for stable nonce and nonce enforcement. Prove no retry on 50007 or 50278, respect rate limits and preserve [unknown delivery outcomes](../../adr/0023-durable-market-notification-attempts.md).
- [ ] **G03.5** Exercise the existing browser sign-in flow using controlled external responses. Verify a returning pilot reaches the correct records after fresh authorisation. Isolate live smoke tests to an explicitly enabled test account and test Discord application.

**Exit** — Fresh consent works, an old session cannot enter, and the same authenticated use case enforces isolation through browser, Discord and worker entry points.

## G04 · First complete workflow and timing decision

- [x] **G04.1** Port [market data](../../architecture/market-data.md) and [market alerts](../../architecture/alert-engine.md). Register demand from multiple holders. Collect one complete snapshot per region and type, calculate history over complete days, evaluate absolute and percentage crossings and persist one durable intent per eligible crossing. Cover stale prices, incomplete pages, missing history, hysteresis, cooldown, one-shot completion and holder release.
- [x] **G04.2** Run the real scheduler → PostgreSQL → Redis → worker → Discord adapter path with controlled external endpoints. Two users watching one market must cause one collection per refresh, with distinct private decisions. Deny consent to one user. Crash after the other send and prove no blind resend. Check restart, guard retention and deletion.
- [x] **G04.3** Benchmark empty build cache with downloads present, fresh worktree with warm cache, a small logic edit plus focused tests, runnable binary, full verification and two simultaneous worktrees. Run at least five repetitions per case. Report median, slowest run, artifact size and cache contention. Force tests to execute. Separate database setup, test execution and compiler time. Compare matched market scenarios now and the whole service in G06.
- [x] **G04.4** Proposed local budgets are 15 s for a cached fresh-worktree check, 5 s for an edited focused test and 10 s for a warm runnable build. Agree the exact commands and host at G00. If improvements disappear under concurrency or the budgets are missed, investigate and record a proceed, adjust or stop decision before porting the remaining modules.

**Result (2026-12-29)** — The flow passes through real PostgreSQL and Redis with controlled ESI and Discord; the evidence, the benchmark table and the proceed recommendation are in [build baseline](../../development/build-baseline.md#decision-g044) and [project status](../../project-status.md). The decision is the owner's: G05 has not started. Open items carried forward are listed in the project status ("Not done or not proved").

**Exit** — One useful flow passes through real internal infrastructure, timing evidence supports continuing and remaining effort has been re-estimated. A smaller Go slice alone cannot establish whole-backend speed.

## G05 · Port the remaining eight modules

Each row includes its feature flags, commands, HTTP routes, jobs, persistence, erasure and monitoring providers. Write the contract cases first, then implement the module and wire it to the real consumers. Complete the source-specific Today tests with the provider. Within a wave, independent owners can work concurrently.

| Wave | Owner and prerequisites | Required proof |
|---|---|---|
| A | [Inventory](../../adr/0030-inventory-and-reservations.md) | Nested locations, floors, missing groups, manual and imported stock, last-unit race and observation after consumption. Run the G01 stock suite against PostgreSQL. |
| A | [Colonies](../../adr/0035-colonies-and-forecasts.md) | Expiry, partial data, collection receipts, forecast distinct from stock and restart of an extractor. |
| A | [Finance](../../adr/0036-finance.md) | Wallet adoption, duplicate journal evidence, FIFO split fees, unresolved basis, transfers, losses and purging imports while retaining manual history. |
| B | [Contracts](../../adr/0031-contracts-and-obligations.md) after inventory and market data | Both perspectives, sealed couriers, partial depth, conflicts, expiry, holds and reminder suppression. |
| B | [Industry](../../adr/0034-industry-plans.md) and [L01](../../adr/0038-fill-in-from-eve.md) after inventory | SDE versions, character-specific observations, overrides, material and install rounding, blueprint limits, recovery of partial holds, install once and output only on delivery. |
| C | [Logistics](../../adr/0032-trips-and-custody.md) after contracts and inventory | Both legs, capacity, custody, partial delivery, idempotent reconciliation, pending releases and planning references. |
| D | [Planning](../../adr/0037-production-planner.md) after logistics, industry, colonies and inventory | Exact need split, competing goals, no double credit for observed receipts, cycle rejection, preserved commitments and guarded replan. Stop at P08 plus L02. |
| E | [Today](../../adr/0039-today-attention-port.md) after all six sources | Real aggregator and snoozes, failed-source isolation, ranking, changed evidence, read-triggered planning refresh and workspace isolation. Verify Industry, Colonies, Planning and grouped Settings with the L02 shell. |

**Exit** — All twelve L02 modules are wired. Repeat the two-workspace deletion test across every module. Verify no feature needs another module's database adapter or concrete service type.

**G05 result (2026-12-29)** — All twelve L02 modules are wired in the Go composition root; the two-workspace deletion repeats across every table that carries a workspace id (it passes partly through foreign-key cascades, which the erasers' own store tests complement); `importcheck` now also refuses a composition-root file that imports another module's database adapter, and found two such uses, now fixed. Open items carried to G06, in [project status](../../project-status.md): the grants per-source sync state (three Today items are not ported), 979 `unported` coverage rows still to be sorted, and the browser journeys that were not exercised. Build re-measurement and the proceed recommendation: [build baseline](../../development/build-baseline.md#g05-exit-measurement). The decision is the owner's; G06 has not started.

## G06 · Prove parity and rehearse recovery

- [x] **G06.1** Run the pinned Rust reference and Go candidate against separate disposable PostgreSQL databases seeded from the same synthetic snapshot. Use separate Redis namespaces, fixed time, isolated ports, synthetic users and no live external delivery. Never mirror production requests. Even Today reads can refresh planning and prune snoozes. *Result (2026-12-30):* harness and 13 scenarios in `backend/internal/parity` and `contracts/parity`; see [testing](../../development/testing.md#parity-harness-g06).
- [ ] **G06.2** (implemented on `feat/g06-browser`, checkbox set at merge; see project status for what ran in a real browser and what did not) Run the existing browser tests, then repeat critical journeys against the real Go endpoints with mocked upstreams. Include sign-in, a second workspace, revoked grants, cross-workspace IDs, disabled modules, stock to trip to receipt, one industry plan, unresolved finance, Today snooze and changed evidence. Confirm grouped settings, help text and accessibility remain usable. Compare command registration, embeds, interactions and intended DM effects as well as HTTP.
- [ ] **G06.3** Compare returned values and durable state after each step and after replay. Normalise only declared incidental fields such as generated request IDs. Preserve identity relationships. Never normalise away differences in ISK, ordering, time boundaries, quantities, ownership, evidence or counts of effects. Investigate every discrepancy. Add an independently verified regression case when the reference is wrong. *Open (2026-12-30):* the comparison runs on every route and module and two Go discrepancies were fixed, but three gaps (G02 to G04 in `contracts/parity/known-gaps.json`) wait for an owner decision, so this item stays unchecked.
- [x] **G06.4** (2026-12-30, [results](../../development/capacity-results.md); open findings for the owner) Run the target population from [capacity testing](../../development/testing.md#capacity-and-recovery-measurements) on PostgreSQL with 1,000 users, 10,000 alerts and 1,000 markets. Record collection counts, backlog recovery, throughput, memory, CPU, pool pressure and work evidence. Check overload, gateway loss, shutdown and cancellation. Compare full-backend iteration and CI times with G00. Resolve missed budgets before release.
- [ ] **G06.5** Build a dry-run and repeatable cutover tool. It must report counts by data class, refuse the wrong database or schema, reject active writers, classify every pending effect and persist a completion marker before Go workers can start. Prove a second run cannot discard new Go work. Test interruption after each phase. Record restore, verification, rollback and downtime on a protected rehearsal copy. *(Tool, tests and draft runbook built 2026-12-29, see [project status](../../project-status.md) and [ADR 0044](../../adr/0044-cutover-ledger-and-retirement.md); the rehearsal copy needs owner approval and is not done, so the box stays open.)*
- [x] **G06.6** (2026-12-30, synthetic data only; [exit report](../../development/g06-exit-report.md), exit NOT met) Rehearse G07 twice, including one abort and one successful switch. Test invalid checksums, missing grant keys for new grants, a failed purge, uncertain send, a job committed before acknowledgment and a fresh Redis recovery after the reset. Demonstrate that a Go-era backup restores without Rust. Publish the exact operator steps in [backup and restore](../../operations/backup-restore.md) and [release](../../operations/release.md) before the live window.
- [x] **G06.7C** (2026-12-30) Port `RunRetention` to Go with the same settings, schedule, bounded rounds, eligibility rules and floors; completion guards kept, unfinished work kept; narrow consumer-owned interfaces, wired in `internal/app`. Parity gap G02 now lists three jobs. See [project status](../../project-status.md).

### Verification required on the candidate commit

| Scope | Required evidence |
|---|---|
| Rust reference while retained | Locked build, formatting, Clippy, workspace tests, integration script with isolated PostgreSQL and Redis, checked SQL and existing security checks. Retain the approved baseline results for reuse. |
| Go | Clean formatting check, static checks, dependency and vulnerability review, reproducible build, unit and property suites, bounded fuzz runs, race detection including integration paths, package graph checks and contract verification. |
| Shared behavior | All coverage entries mapped, no unresolved differences, all verified resets tested, no ignored database scenarios counted as passes. Include exact command, commit, environment, counts and sanitised result for each suite. |
| Web and operations | Existing type, unit, build, browser and accessibility checks, docs check, container smoke, private probe isolation, work verification, restore, rollback and redaction tests. |
| Release | Record live checks separately under the existing release policy. Never report mocked tests as live. Track the outstanding L01 in-game comparison and any owner-accepted limitations explicitly. |

Keep Rust-only, Go-only and web-only checks independent during development. Changes to shared contracts, SQL, fixtures, CI or the web interface trigger affected suites together. Run complete verification on the release candidate. Preserve required check names or coordinate branch protection before splitting workflows. Build once and promote only the image digest that passed verification.

**Exit** — No unexplained parity gap, missing critical test, unclassified data, unresolved ownership risk or duplicate effect. A tested fallback, signed-off comparison report, exact candidate digest and agreed downtime window exist.

## G07 · Switch production once

The following is a runbook outline for a separately authorised release. Only one backend may write, schedule, register live commands or deliver messages at a time.

### Data disposition

| Data | Cutover action | Fail closed if |
|---|---|---|
| Accounts, workspace IDs, owner hashes, Discord relationships, consent and block state | Preserve stable identifiers. Require fresh authentication and recheck ownership. Follow existing transfer and removal rules on mismatch. | A different owner could inherit records, or blocked delivery could resume. |
| Sessions, callback state, access tokens and grants | Use a never-used Redis namespace. In the Go database invalidate all legacy grant generations and remove usable legacy credentials. Require explicit fresh consent for each selected source. | A legacy token can be used or a source syncs before fresh consent. |
| Business records and sync history | Retain eligible records and references. Protect retained imports under the [retention policy](../../security/data-retention.md). Mark stale observations appropriately. Preserve manual entries and historical wallet facts that cannot be fetched again. | A consent reset silently purges records, re-exposes revoked data or treats stale data as fresh. |
| Pending removals, purges and compensations | Carry forward durable obligations including `accounts_pending_removals`, `grants_pending_purges`, reservation releases and unfinished domain transitions. Reconcile from their owning tables under new handlers. | The only remaining record of required cleanup is an abandoned queue message. |
| Legacy outbox, jobs, schedules and Redis | Fence Rust-era publication, retry and recovery paths in PostgreSQL before starting Go. Retire outstanding attempts, preserve audit history and completion keys, recreate recurring work from durable settings and start at a new scheduling boundary. | A Redis rebuild, restart or second cutover run can republish a legacy attempt or lose new work. |
| Alert and reminder delivery | Preserve crossings, cooldown, one-shot state, known results, rejection repairs and nonces. Record pending sends as retired by cutover. Quarantine ambiguous sends for review. | An old event can send again or a fresh crossing is lost because of a reused key. |

**Two required schema checks.** At L02 `grants_grants.refresh_ciphertext` is mandatory and deleting a grant cascades to its feature and sync rows. Design an explicit credential-free reauthorisation state with a forward migration and tested retention rules. Never insert dummy credentials. Keep a means to disconnect and purge during reauthorisation. A new consent must reconcile any omitted scopes. Also, the existing outbox and notification status constraints lack a general retired state. Use an audited migration boundary or explicit retirement records honoured by every dispatcher, scanner and recovery path. Never mark abandoned work as successfully executed. Verify both designs during G02 and G06.

### Operator sequence

1. **Fence writes.** Put ingress into maintenance, stop schedulers and consumers, drain bounded in-flight work, stop Rust and disable restart. Record the last confirmed external effects. Verify no remaining writers. Keep Go offline.
2. **Establish the recovery point.** Take a final verified backup after quiescence. Restore into a new database on the existing server. Keep the original database, image digest, configuration and keys protected and separate. Record migration checksums, reference counts and per-workspace totals without exposing personal data.
3. **Prepare the copy.** Apply the approved forward migrations and cutover tool to the copy only. Compare ownership, row counts, sums in hundredths, reservations, open obligations, commitments, snoozes, alert state, foreign keys and sequences. Require the exact expected differences from the disposition table. Abort on any other difference.
4. **Verify before effects.** Start Go against the copy and a fresh namespace with ingress, external sends, sync and workers gated. Verify schema, readiness diagnostics, internal routes, auth rejection, schedules and the zero-legacy-publication report. Exercise rollback before accepting writes if any check fails.
5. **Open once.** Record the point at which writes or external effects can begin. Enable the verified Go image, controlled sign-in, reauthorisation, scheduler, workers and delivery in stages. Check the first successful sync, new market crossing, private test DM, blocked recipient behavior, Today refresh, backup and worker progress. Confirm no Rust process rejoined.
6. **Observe.** Monitor errors, job lag, duplicate suppression, stale sources, purge backlog, ownership failures and unexpected account creation. Compare to the rehearsal. Require at least one full day and one successful run of each critical recurring workflow before retirement. Extend observation if evidence is missing.

### Abort and rollback

- **Before new writes or external effects**, stop Go, preserve diagnostics, switch to the frozen original database and compatible Rust image with another unused namespace. Reconcile outstanding deliveries before re-enabling workers. Verify probes, ownership and recovery. Keep the failed copy isolated.
- **After writes or external effects**, fence ingress and both worker sets immediately. Snapshot the Go database. Reconcile new records, revoked consent, purges, deliveries and reservations against the recovery point. Prefer a forward fix. Restore Rust only after a rehearsed reverse transfer preserves new facts and suppresses duplicate effects. Never point Rust at the upgraded schema or silently discard user activity.
- Any cross-workspace access, ISK discrepancy, duplicate send, unbounded backlog, lost purge or broken recovery stops rollout. Record the incident, owner decision and recovery proof before resuming.

## G08 · Retire Rust and reopen the production loop

**Status 2026-12-31: completed by the owner's decision, with open follow-ups.** The owner (`kaije5`) decided on 2026-12-31 to mark G08 completed and continue with L03. That decision is not evidence that the gate held; boxes below are ticked only where a check ran, and the rest carry the waiver. Production runs `go-v0.1.0-rc.4` since 2026-12-31 11:35 UTC; Rust is removed from `main` (#77). Record and follow-up list: [G08 retirement gate](../../development/g08-retirement.md#completion-decision-2026-12-31), [project status](../../project-status.md#g08-completed-by-owner-decision-2026-12-31).

- [ ] Verify G07 observation, a new Go backup and restore, and a fresh Redis reconstruction. Confirm the operator can deploy, recover and diagnose using the Go release alone. Keep the approved rollback artifacts for the documented retention window. **Not done; waived by the owner's decision.** Done: one backup, isolated restore and Redis reconstruction at 00:30 CET on `rc.3` data, and a deploy of `rc.4` from the published image. Open: the observation window (ends `2027-01-01 00:15 CET` at the earliest) and the live checks (F1, F2), the repeat of the recovery check (F3) and the retention window (F6). The rollback artifacts are untouched.
- [ ] Preserve independent expected cases, contract suites, schema and migration checks. Remove reliance on the Rust reference runner from continuing CI. Require the new checks before retiring old required checks. **Partly done; open items waived by the owner's decision. Done:** recorded Rust results in `contracts/parity/golden` and `TestGoMatchesRecordedRustReference` (#76), `go-required` green on the `rc.4` tag run. **Open:** 819 of 1,874 Rust tests have no disposition and `go-coverage.sh retire` fails (F4); `go-required` is not yet the required branch check (F7).
- [x] Remove the Rust application, crates, modules, patched vendor dependency and Rust-only toolchain, build and CI files in a dedicated reviewed change. Preserve the web app, SQL history, shared tests, Git history and required audit evidence. Check release packaging, documentation links, setup instructions and agent rules from a clean checkout without Rust. Merged as #77 (`8373ae3`); the clean-checkout checks are listed in the gate document. **Open:** the tag `rust-l02-final` is not pushed (F5).
- [ ] Record the Go release digest, migration and verification evidence, remaining known limitations and the completion decision in project status. Update the roadmap and open **L03 design** as the next product task. A green build or an image deployed without recovery evidence is insufficient. **Recorded** by the change that carries this text (project status, gate document, roadmap line). **Not done:** L03 design has not started; it is the next task. Left unticked until it opens. The decision rests on the owner, not on the gate.

### Handoff to L03

Resume the [build planner](../specs/2026-12-23-production-loop-design.md#l03--build-planner-extends-p08) on the verified Go baseline. Demonstrate existing P08 behavior and list the capabilities it can reuse for recipes, stock, forecasts, delivery evidence and pricing. Record gaps as L03 design work. Its acceptance scenario remains “build 2 Hulks”, expand prerequisites, compare build and buy, then confirm one purchase onto the next Jita trip without retyping. Decide tree bounds, goal mapping, committed suggestions and price freshness during L03.

## Architecture decision for G00

Draft ADR 0040 for the next available number. Record it with the repository ADR headings in G00. This plan sets the product sequence. Existing runtime rules remain in force until the corresponding guidance is updated.

**Status** — The owner selected the same-repository migration after L02 on 2026-12-28. Implementation and cutover are pending.

**Context** — Repeated compilation across worktrees is costly. Reuse improved a Rust check in an experiment, but full iteration and parallel throughput remain unproven. The owner prioritises reusable interfaces and exact ISK ahead of additional features.

**Decision** — Develop one Go modular monolith beside the L02 Rust reference. Amend [ADR 0001](../../adr/0001-rust-and-tokio.md) and the original Rust-only constraint for the replacement. Carry [module boundaries](../../adr/0003-workspace-boundaries.md) into checked Go packages and preserve the [PostgreSQL guarantees](../../adr/0033-postgresql-and-checked-sql.md) with equivalent validation. Freeze features until a single-writer cutover and retirement. Permit fresh authorisation and job scheduling under the disposition rules above.

**Alternatives** — Rust cache tuning costs less and remains the benchmark control, but leaves worktree contention and the existing implementation model. A separate repository isolates builds but splits changes to SQL, fixtures and web contracts. A permanent hybrid enables gradual deployment but gives two runtimes responsibility for private data and delivery. Replacing Rust in place removes the working reference and complicates rollback.

**Trade-offs** — Two build pipelines and duplicated implementation work are temporary costs. Go needs explicit checks for races, missing state cases, overflow and package boundaries. Faster builds are an objective to measure.

**Consequences** — Keep one schema lineage and one active production backend. Maintain contract evidence throughout both builds. Users must reconnect and old pending notifications may never arrive. Publish those effects before the switch.

**Reconsider when** — Pause and revisit the design if measured iteration gains disappear, deployment requires permanent dual writers, the target load cannot be sustained, or behavior, privacy, ISK or recovery guarantees cannot be matched.
