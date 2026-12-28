# Go backend interfaces for the L02 migration

Design target, 2026-12-28. The [migration plan](../plans/2026-12-28-go-migration.md) defines delivery order and release checks. Names below describe proposed capabilities. The first implementation of a consumer fixes its actual method signatures in Go. No package or schema described here has shipped.

## What reuse must prove

1. Planning can ask how much stock is available without receiving any way to reserve or consume it. Industry and logistics use the same inventory rules for mutations.
2. Contracts and alerts can observe different views of the same market without either starting a second collector.
3. Adding a seventh Today source requires a provider, wiring and tests. The ranking algorithm, existing providers and HTTP handler stay unchanged unless the public contract changes.
4. An HTTP action, Discord interaction and scheduled job invoking the same use case reach the same ownership checks and state transition. Each transport verifies its own credentials first.
5. The L02 web application can use the Go service unchanged. A future planner can compose inventory, recipe, price, forecast and trip information without reading another module's tables.

## Package boundaries

Use one Go module under `backend/` and one deployable application. Keep the existing web build, PostgreSQL and Redis. The dependency direction below applies to production packages and their test helpers.

| Proposed location under `backend/` | Owns | Dependency rule |
|---|---|---|
| `cmd/companion` and `internal/app` | Configuration, constructors, routes, source lists, handler registration, supervision and shutdown | Only the composition root knows every module. It adapts mismatched shapes explicitly and contains no business decisions. |
| `internal/kernel/<concept>` | Small, independently importable value packages for identity, ISK, time and genuinely shared messages | Standard library and approved value dependencies only. No application services, infrastructure or registry. |
| `internal/modules/<name>/domain` | Invariants, calculations and state transitions | Own domain and value types. Pure functions take time as input where needed. |
| `internal/modules/<name>/application` | Use cases, narrow interfaces for what this caller needs, typed outcomes | Own domain and shared values. No sibling modules, SQL, transport clients or global configuration. |
| `internal/modules/<name>/adapters` | Its own SQL, external translations and handler bindings | Own application and platform facilities. Convert wire and driver types at the boundary. |
| `internal/platform/<facility>` | PostgreSQL, Redis Streams, ESI, SSO, Discord, HTTP, jobs and telemetry mechanics | No feature imports, ownership decisions or feature-specific queries. |

Enforce the graph in CI by inspecting package imports, including test variants. Check forbidden paths through helper packages as well as direct imports. Exercise the checker with a deliberately invalid fixture outside the application build. Cross-module test scenarios live at the composition boundary. Review table access with the SQL inventory. Document narrow exceptions for platform tables, workspace ownership keys, migrations and deletion orchestration.

### Interface ownership

- The caller owns the smallest interface it uses. A provider exposes concrete operations. Shared request and result types live in a focused kernel package only when independently developed participants must agree on their meaning. A second consumer can require a smaller method set.
- Pass dependencies through constructors. Check each concrete provider against its consumer at build time in the composition package. Test startup with all modules enabled, each optional provider disabled, a missing required dependency and duplicate job or source names. Fail startup on invalid wiring. Never silently substitute a successful empty implementation.
- Split reads from commands. Give the caller only the capabilities needed for the action. Keep storage transactions inside the provider. No generic repository, shared mutable service bag, universal event bus or interface for every struct.
- A bridge in the composition root may translate types. If it decides prices, reservations, consent or retries, move the rule to the responsible use case. For multi-step operations persist progress and compensation in the initiating module.
- Document one owner for every invariant. For instance, inventory computes availability. A planner must not recompute it from eligible units or add a colony forecast to stock.

## Contract inventory

Start with these boundaries. Split a row into distinct interfaces wherever the consumers need different authority. Preserve the behavior specified in the linked decisions and L02 tests. Record a consumer and a concrete test before introducing any additional abstraction.

| Capability | Provider → consumers | Required behavior |
|---|---|---|
| Session actor, workspace lookup, notification policy and command admission | Accounts → HTTP, Discord, grants and senders | Bind the actor to the workspace server-side. Recheck each action. Preserve optional Discord, consent, permanent rejection and owner-transfer behavior. |
| Access token, source sync and purge | Grants ↔ registered feature sources | The grants module alone holds refresh credentials. Bind source, scopes, character, owner and generation. A late commit after revocation cannot restore deleted data. Cleanup works even with imports disabled. |
| Demand, spot quote, depth, history and catalog | Market data → alerts, contracts and catalog consumers | A holder can release only its own demand. Share collection by region and type. Scope, side, observation time, completeness and freshness travel with results. Preserve missing depth and unknown location. |
| Active count, evaluation and private delivery | Alerts → accounts and workers, delivery through policy and Discord adapters | Persist a crossing and its send decision once. Cooldown, hysteresis, one-shot completion and an unknown send outcome survive replay. |
| Stock observation, availability, reservation, release and consumption | Inventory → contracts, logistics, industry and planning | Read a consistent snapshot. Scope holds to a workspace and group. Prevent overselling, preserve floors and expose deficits. See the worked example below. |
| Obligations and trip evidence | Contracts → logistics, logistics → planning | Preserve perspective, custody, sealed cargo, stable line references and cumulative receipts. Record physical movement once. |
| Expected production and collected movements | Colonies → planning | Attach time and evidence. A missed pickup changes advice. A forecast never creates stock. |
| Recipe, job observation, plan status and delivery | Industry → web and planning | Keep recipe version, character, manual overrides and formula confidence. Finished work becomes usable output only after delivery. |
| Goal status, exceptions and replan | Planning → web and Today | Preserve the three-way quantity split and existing commitments. Refresh may perform idempotent writes. |
| Settlement and finance review | Finance → web | Separate signed results from non-negative prices. Preserve unresolved fees, unknown basis, manual records and late wallet reconciliation. |
| Attention source and Today console | Colonies, contracts, logistics, industry, planning and grants → Today → web | Six sources, partial failure, stable ranking and evidence-bound snoozes. No additional digest. |
| Erasure, health and work evidence | Each owner → accounts and monitoring | Cleanup is idempotent across retries and disabled features. Keep work evidence distinct from readiness. No secrets or per-user metric labels. |

## Agreement required before parallel work

For each boundary, add a short entry alongside its canonical artifact. Give it a stable capability name and include the following.

| Question | Required answer |
|---|---|
| Who uses it? | Provider, consumer use cases, owning packages, approver of incompatible changes and tests that exercise it. |
| What crosses it? | Inputs and outputs, ID scope, units, sign, valid ranges, ordering, pagination, nullability, defaults, freshness and source of time. |
| Who may call it? | Authenticated actor or job authority, workspace and character checks, consent, feature flags, and foreign-resource response. |
| What changes? | Read consistency, write owner, atomic operations, request identity, replay result, conflicts, compensation and observable events. Declare writes during reads. |
| What can fail? | Typed outcomes, deadline and cancellation handling, safe user message, retry owner, delay source and ambiguous completion behavior. |
| How can it change? | Version, compatibility rules, contract examples, positive and negative tests, and rollout or retirement order. |

### Failure semantics

Test domain outcomes independently of how each adapter presents them. Preserve the [worker categories](../../../crates/kernel/src/error.rs) and cover every mapping explicitly. A newly added outcome must fail the mapping test until its meaning is defined.

| Condition | Required behavior |
|---|---|
| Invalid input, forbidden action or conflicting replay | No automatic retry. Keep unauthenticated, unauthorised and unknown resources distinct internally. Follow each route's non-disclosure rules externally. |
| No observation, stale observation, confirmed zero or upstream unavailable | Represent four separate outcomes. No implied price, stock or user consent. A stale-data worker error is transient. A missing-data worker error ends that attempt without retry. A future scheduled refresh can still supply evidence. |
| Transient infrastructure failure or rate limit | Exactly one retry owner persists the next eligible time, bounded by the job deadline and attempt limit. Respect a supplied retry delay. |
| Configuration, permanent infrastructure or upstream protocol error | Report a safe category for repair and stop automatic retries. Permanent Discord rejections update delivery policy even if the repair itself needs retrying. |
| Cancellation or response lost after a possible effect | Stop new work. Resolve the persisted outcome before replay. A database command can use its original key. An ambiguous external send must stay unconfirmed. |

### One source of truth per boundary

| Boundary | Authoritative artifact to deliver | How to check it |
|---|---|---|
| In-process calls | Small Go interface next to the caller, shared value definitions and executable conformance cases | Compile the real wiring. Exercise each provider with the same cases as its test doubles, plus real storage races and failure injection. |
| HTTP and browser | `contracts/http/v1.openapi.yaml` derived from [web API](../../integrations/web-api.md), the actual L02 router and browser client | Validate real responses from both servers and fixtures against one schema. Generate or check browser types, exercise the existing client and verify cookies, redirects, CSRF, headers, flags and errors separately. Keep the guide for operational semantics. |
| Persisted job or event | Versioned schema per kind under `contracts/messages/`, plus a registry mapping kind and version to handler | Round-trip producer and consumer examples. Reject malformed or unknown versions safely with diagnostic evidence. Exercise pending messages during the next Go upgrade. Legacy Rust jobs follow the one-time reset plan. |
| Cross-language behavior | Sanitised inputs and expected results under `contracts/cases/<capability>/` | Run an adapter per implementation on identical inputs. Validate independent expected answers as well as differences. Keep examples executable when Rust retires. |

Pin generators and schema checkers. Resolve only repository-controlled references. Review changes to generated files and fail on uncommitted drift. Protect opaque IDs, large integers, decimal text, explicit nulls, omitted fields and empty lists as distinct cases. Treat the L02 wire representation as binding. Fix any conflict between code, documentation and tests in a recorded decision before freezing its example.

**Change sequence.** The consumer proposes the smallest necessary change with a failing case. The provider and affected consumers review meaning and compatibility. Land the contract and tests before dependent work fans out. A change to a Go interface must update all implementers and wiring in one buildable change. For independent clients, prove the old client still works. Version incompatible payloads, retain the previous reader through the rollout and record the removal condition. Adding an enum value or altering ordering, units or absence semantics requires compatibility review even if parsing succeeds.

## Worked contract 1 · stock availability and reservation

Start from [inventory](../../adr/0030-inventory-and-reservations.md) and [the L02 port](../../../crates/kernel/src/inventory.rs). These are example operations, not a requirement to export a single combined interface.

| Operation | Input | Result and obligations |
|---|---|---|
| Available | Verified workspace, group of source, root location and item type | Eligible, reserved, assigned floor, available and deficit from one snapshot. Never a promise to reserve. |
| Reserve | Same scope, positive quantity, owner reference, idempotency key | Recheck availability under the database lock. Commit the hold and replay identity together. Return reservation ID and state or a typed rejection. |
| Release | Workspace and reservation ID | Active becomes released. Repeat safely. A consumed reservation gives wrong state. |
| Consume | Workspace and reservation ID | Active becomes consumed. Repeat safely. A released reservation gives wrong state. Count consumption until a strictly newer observation. |

Every operation accepts caller cancellation and a deadline. An interrupted caller may have committed. Resolve by replaying the same request identity. Never automatically mint a second key. Inventory owns lock ordering and retries of replay-safe transactions. No external call inside a transaction.

Required cases on a disposable PostgreSQL database, with a controllable clock and concurrent callers synchronised by barriers:

- Eligible 10, already reserved 2, assigned floor 3 gives 5 available. Race two distinct requests for 4. One succeeds and one reports insufficient stock with 1 available. A concurrent reader never sees a partial hold.
- Replay the winner with identical fields after losing its response. Return the original ID. Change quantity or owner with the same key and return conflict. Another workspace cannot discover or release that ID.
- Consume at the same millisecond as the snapshot. Stock remains held. A newer observation reflecting consumption clears the temporary hold. Release after consume fails without changing stock.
- Simulate a crash after the first input reservation of an industry plan. On recovery complete or compensate according to [ADR 0034](../../adr/0034-industry-plans.md). No orphaned holds or double subtraction of blueprint runs.

## Worked contract 2 · Today sources

An attention source accepts one verified workspace and returns items with a stable key, source, band, rank, evidence fingerprint, optional due and observation times, title, optional detail and safe destination, or a typed source failure. Today owns merge order and snoozes. Test every implementation through the same source suite, then test the [combined behavior](../../adr/0039-today-attention-port.md).

- Start with a colony extractor due soon. Snooze it, restart the application and confirm it remains hidden. Change the evidence and require it to reappear. A successful empty result can prune the snooze.
- Disable one source and fail a second. Omit the disabled source, report the failed source and retain its snoozes. Other items remain visible. Sort by band, due time with absent times last, kind rank and stable key.
- Refuse a foreign or invented key identically. Check the 200-snooze limit. Run the planning refresh twice. Verify the same commitment, reservation and import counts after both reads.
- Register a test-only seventh provider using an existing band. Prove the aggregator needs no provider-specific branch. Production registers exactly the intended six.

## ISK acceptance cases

The [money rules](../../../crates/kernel/src/money.rs) are part of every boundary. Use checked integer hundredths for stored ISK and exact intermediate arithmetic. Distinguish prices, signed ledger movements, quantities, percentages and basis points. Parse decimal text directly and prohibit binary floating point throughout the money path. Define rounding per operation, including negative values when applicable. Reject overflow without a partial write.

| Case | Expected outcome |
|---|---|
| Price text `0.1`, `0.10`, `180000.50` | 10, 10 and 18,000,050 hundredths. Database and wire round trips preserve the value. |
| Price text `-1`, `1.001`, `1e2`, `92233720368547758.08` | Reject negative, excess precision, exponent and signed 64-bit overflow respectively. The maximum ending in `.07` is accepted. |
| Three units cost 1.00 ISK each with a total lot fee of 0.02 ISK | Three consecutive one-unit FIFO allocations cost 1.00, 1.01 and 1.01 ISK by cumulative floor. A single three-unit allocation totals 3.02 ISK. |
| Sale for 1.00 ISK with known basis 1.25 ISK and confirmed zero fees | Realized loss of 0.25 ISK. Missing fees or basis leaves the result unresolved. |
| Complete daily averages 10 and 20 ISK with volumes 1 and 3 | Weighted baseline 17.50 ISK. No volume gives no baseline. Missing or incomplete data cannot fire an alert. |
| Install cost exactly 1.005 ISK before final rounding | 1.01 ISK by L01 half-up. Missing inputs return reasons. Preserve the unchecked formula label until the [in-game comparison](../../integrations/industry.md) is verified. |

Include property tests for split and recombined costs, replay invariance, rounding boundaries, query and JSON round trips above the browser's safe integer range, and large products whose intermediates exceed storage width. **No tolerance for an ISK difference.** Check hand-derived answers even where Rust and Go agree.
