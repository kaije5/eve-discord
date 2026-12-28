# ADR 0041: Go contracts, wire forms and the comparison method

## Status
Accepted 2026-12-28 for G01 of the [Go migration plan](../superpowers/plans/2026-12-28-go-migration.md). Builds on [ADR 0040](0040-go-backend-migration.md).

## Context
G01 has to leave two teams able to build against narrow capabilities, and a changed contract must fail a named test. The Rust code at tag `v0.1.0-rc.6` is the only complete statement of behavior, so the contracts must be checked against it, not written from memory. Three places could silently drift: ISK arithmetic, the JSON the browser reads, and the job messages. The owner's priorities are exact ISK and reusable interfaces.

## Decision
**Shared cases are the contract, and Rust is the oracle.** Cases live in `contracts/cases/**` as strict JSON. A Rust runner (`contracts/rust-reference`, `modules/accounts/src/http/web_tests/contract_tests.rs`, `apps/companion/tests/job_contracts.rs`) and a Go runner read the same file. A case is only accepted once Rust agrees with it. One money case was wrong when first written (uneven fee partition) and Rust corrected it.

**ISK.** `Price` is a non-negative int64 of hundredths. `Amount` is signed and excludes `MinInt64`. Add, subtract and total are checked. Multiply-then-divide uses a 128-bit intermediate and an explicit rounding mode (floor, ceil, half up toward +∞, toward zero). Fee allocation uses cumulative floors so parts always sum to the whole. Unknown is a distinct type, never zero. **Divergence from Rust:** `finance::clamp` saturates a result to the int64 range; Go returns an overflow error. A silent saturated number would be a wrong amount shown as exact. Shared cases stay inside the range where both agree, and a Rust test that relies on clamping is `approved-reset` when its module is ported.

**Wire forms.** ISK is a decimal string of hundredths. Unix milliseconds in HTTP bodies are decimal strings; place and character ids are strings, because browsers lose integers above 2^53. A JSON number is accepted for ISK only up to 2^53-1; floats, `null` and exponents are rejected. Job envelopes keep the Rust form (milliseconds as JSON numbers, safe integers only) because they never reach a browser, and the Go decoder refuses values above 2^53-1.

**HTTP.** `contracts/http/v1.openapi.yaml` (OpenAPI 3.1) lists every route and method. `routes.csv` is the inventory. A Go test parses the Rust routers and fails when the router, the inventory and the description disagree. Routes marked `frozen` (sign-in, session, Today, snooze, stock) have complete schemas, golden examples run through the real Rust router, and mutation tests. Routes marked `inventoried` keep method and path; their bodies are frozen module by module before each is ported. There is no market-quote route: the quote is an in-process capability frozen by shared cases, and inventory availability is frozen through `GET /api/v1/stock`.

**Jobs.** `contracts/messages` holds the envelope schema, one payload schema and example per job type (15), and a registry. Rust decodes every example with `JobEnvelope::decode`; Go validates them and refuses unknown types, unsupported versions and malformed envelopes without echoing a payload. A scan fails when a Rust `JOB_TYPE` is missing from the registry.

**Authority.** Only `kernel/authority` can mint an actor; application packages see an alias type and cannot import the minting package. A provider takes an actor, so a consumer cannot invent a workspace.

**Comparison runner.** `internal/compare` runs one scenario in a synthetic world (manual clock, seeded workspaces with fixed ids, recorded ESI answers, recording Discord sink) and compares statuses, normalized bodies, business facts and external effects. A target may generate its own ids if the scenario binds where it reports them. A fixture scan rejects anything shaped like a credential, token, connection string or email address.

## Alternatives
- **Write contracts from the specification only.** Faster, but no independent check; the uneven-partition case shows the risk.
- **Generate Go types from OpenAPI.** Hides wire decisions in generated code and adds a toolchain. Go types are written by hand and checked against the description.
- **Saturate like Rust.** Matches the reference on overflow, but turns an error into a plausible wrong number.
- **One JSON number format everywhere.** Simpler, but unsafe for ids and ISK in browsers.
- **Mock the Rust side with its own recorded outputs.** Cheaper than running Rust, but the case would then test only itself.

## Trade-offs
Every case costs a Rust run (PostgreSQL for reservations and HTTP). Go tests read files outside the Go module, so Go's test cache does not track them: scripts and CI use `-count=1`. The Go workflow is separate from the Rust workflow, but `ci.yml` still runs on every change; a Go-only change does not compile Rust in the Go workflow, and it does not skip the Rust one. Inventoried routes carry no response contract yet.

## Consequences
Changing a field, unit, status, route or job type fails a named test on both sides. Each later stage freezes its module's contract with the same three artifacts: cases, OpenAPI schemas and examples, and a Rust runner. The comparison runner has a toy Go target and no Rust or production target until G02 supplies an HTTP layer.

## Reconsider when
Revisit the overflow rule if a ported Rust test depends on clamping for a user-visible amount. Revisit hand-written Go wire types if the frozen schemas pass about 60 operations.
