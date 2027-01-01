# Adding modules

Authoritative source for how to add a new use-case module.

Status: current for the Go backend. Reference modules: `backend/internal/modules/marketalerts` (Discord and jobs) and `backend/internal/modules/planning`.

## Boundaries
A module is the directory `backend/internal/modules/<name>` with three layers: `domain`, `application` and `adapters` ([ADR 0040](../adr/0040-go-backend-migration.md)). `domain` and `application` import only `internal/kernel` and their own module; they know nothing about pgx, Discord, Redis or HTTP. Adapters (`pgstore`, `discord`, `jobs`, `web`, `eve`) implement the ports of `application` and may import `internal/platform`. A module never imports another module, also not through a helper package; it reaches other modules only through `kernel` ports and events. `go run ./cmd/importcheck .` (in `backend/`) enforces these rules and runs in CI.

## Walkthrough
1. Create `backend/internal/modules/<name>/{domain,application,adapters}`. Name tables `<name>_*` in a new file in `migrations/postgres/`; never edit an applied migration.
2. Put types and rules in `domain`, use cases and the ports they need in `application`. Inject the clock and ids; use integer-hundredths for ISK.
3. Implement the storage port in `adapters/pgstore` with statements declared through `pg.Static` or `pg.NewFamily` (see [testing](testing.md#sql-checks-go)), the Discord commands in `adapters/discord` and job handlers in `adapters/jobs`. Keep rendering pure so it is testable without a gateway.
4. Test the domain and application layers with in-memory fakes (`internal/testkit`), and the adapters against a real PostgreSQL and Redis (`TEST_POSTGRES_URL`, `TEST_REDIS_URL`).
5. Wire the constructor, routes, jobs and schedules in `backend/internal/app` (the composition root). Only `cmd` and `internal/app` may import adapters of several modules.
6. Add the module to the [dependency graph](../architecture/dependency-graph.md) and the [database](../architecture/database.md) documents in the same change; see [adding commands](adding-commands.md). A changed route, job type or wire shape also updates `contracts/` and its test.
7. If the module stores anything about a Discord user or workspace, implement the eraser ports of `accounts` (`WorkspaceEraser` or `UserEraser`) in `application`, add it to the list in `internal/app/identity.go`, so account deletion removes it ([ADR 0025](../adr/0025-account-deletion-across-modules.md)). Test that it removes only that user's rows and can be repeated.

## Work verification
For each feature that schedules work, document what is due, how completion is proven, when it becomes overdue and how idle, blocked and failed work differ. Test a silent stall and recovery. Keep evidence aggregated and free of user identifiers. The [Phase 9 proposal](../superpowers/specs/2026-12-16-phase-9-monitoring.md) describes the planned shared reporting contract.
