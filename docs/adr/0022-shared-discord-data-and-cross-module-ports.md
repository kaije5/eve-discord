# ADR 0022: Shared Discord command data and cross-module ports

## Status
Accepted and implemented in Phase 5 (2026-12-15).

## Context
Poise registers all commands of one client with one data type. In Phase 3 that type was `accounts::BotData`, so another module could not add commands without depending on the accounts module, which ADR 0002 forbids. The alert module also needs two accounts facts: whether a user may receive notifications (consent and "needs attention", design section 10) and the shared per-user command limit. The accounts profile needs the alert count from the alert module, so a direct service dependency in both directions would be a cycle.

## Decision
- `platform-discord` owns `BotData`, a registry of services keyed by type. The composition root registers each module's service; each module's commands fetch their own service (`ctx.data().get::<AlertService>()`). A missing service is a wiring error reported as a command failure. `/eve-help` lists every registered command.
- New `kernel` ports: `NotificationPolicy` (returns `Allowed`, `NoConsent` or `Blocked`) and `CommandAdmission` (counts one command against the shared limit). `AccountsService` implements both.
- `ActiveAlertCount` is implemented by `market_alerts::AlertCounter`, which needs only the database, so the composition root builds it, then the accounts service, then the alert service that uses accounts as its policy and admission.
- `CatalogLookup` gains `region_name` and `station` for validating and displaying alerts.

## Alternatives
- One data struct in `apps/companion` with a field per module: modules would have to name a type from the binary.
- Generic commands over a trait bound: the poise command macro does not support generic command functions.
- A separate rate limiter per module: users could exceed the documented per-user limit by mixing commands.

## Trade-offs
Service lookup is dynamic: a forgotten registration fails at the first command instead of at compile time. A test asserts the wiring; the runtime start-up test exercises it.

## Consequences
A new module adds commands by registering its service in `BotData` and appending its `commands()` in the composition root (see `docs/development/adding-commands.md`).

## Reconsider when
Poise supports per-command data types, or the number of modules makes the registry hard to follow.
