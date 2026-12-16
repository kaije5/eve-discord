# Adding modules

Authoritative source for how to add a new use-case module.

Status: Phase 3 walkthrough, using `modules/accounts` as the reference.

## Boundaries
A module crate keeps `domain` and `application` code free of `sqlx`, `poise`, `serenity`, `redis` and `reqwest`. SQLite code lives in a `sqlite` folder and Discord command code in a `discord` folder ([ADR 0018](../adr/0018-phase-3-adapters-and-ports.md)). A module reaches other modules and platform services only through `kernel` ports.

## Walkthrough (reference: `modules/accounts`)
1. Create `modules/<name>` with a `Cargo.toml` that depends on `kernel` and platform crates only, never on another module. Name tables `<name>_*` in a new migration.
2. Put types and rules in `domain`, use cases in `service`, and the ports the use cases need in `ports`. None of them imports `sqlx`, `poise`, `serenity`, `redis` or `reqwest`.
3. Implement the SQLite port in `sqlite` and Discord commands in `discord`. Keep rendering pure so it is testable without a gateway.
4. Add an in-memory `testkit` for service tests; test the SQLite adapter against a real database.
5. Expose a constructor and, if the module has HTTP routes, a router; wire both in `apps/companion/src/wiring.rs`.
6. Add the module to the dependency graph and database documents in the same change; see [adding commands](adding-commands.md).
7. If the module stores anything about a Discord user, implement `kernel::UserDataEraser` and add it to the `erasers` list in `wiring::accounts_service`, so `/eve-delete-account` removes it ([ADR 0025](../adr/0025-account-deletion-across-modules.md)). Test that it removes only that user's rows and can be repeated.

## Work verification
For each feature that schedules work, document what is due, how completion is proven, when it becomes overdue and how idle, blocked and failed work differ. Test a silent stall and recovery. Keep evidence aggregated and free of user identifiers. The [Phase 9 proposal](../superpowers/specs/2026-12-16-phase-9-monitoring.md) describes the planned shared reporting contract.
