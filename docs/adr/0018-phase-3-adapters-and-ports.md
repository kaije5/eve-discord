# ADR 0018: Phase 3 adapters and ports

## Status
Accepted and implemented in Phase 3.

## Context
Phase 3 adds Discord, EVE SSO and the first module (`accounts`). The Phase 2 rule "only `platform-storage` imports `sqlx`" leaves a module no way to own its tables. The design ([section 5.1](../superpowers/specs/2026-12-14-eve-companion-mvp-design.md)) says a module declares its commands through `platform-discord` types, but `kernel` cannot depend on Poise. Login state needs a Redis value that is read once, and only `platform-jobs` imports `redis`.

## Decision
- Import boundaries: `reqwest` only in `platform-eve` and, through serenity, `platform-discord`. `poise` and `serenity` only in `platform-discord` and in a module's `discord` adapter folder. `sqlx` only in `platform-storage` and in a module's `sqlite` adapter folder. `redis` only in `platform-jobs`. A module's domain and application code import none of these. Modules never depend on each other.
- Modules expose Poise commands directly from their `discord` adapter folder. `apps/companion` collects them. There is no second command abstraction in `kernel`.
- `kernel` defines the ports `OneTimeStore`, `NotificationSink` and `ActiveAlertCount`. `platform-jobs` implements `OneTimeStore` over Redis (key prefix `{namespace}:tmp:`, `SET NX PX` and `GETDEL`), because it owns `RedisPool`. `platform-discord` implements `NotificationSink`. The composition root supplies an `ActiveAlertCount` that returns 0 until the alert module exists.

## Alternatives
- A `CommandSpec` layer in `kernel` that hides Poise: speculative, and a second place to keep in step with Poise.
- A `platform-redis` crate for the one-time store: one more crate for one consumer.
- Let modules reach `sqlx` through a platform repository base: hides nothing, since the module writes the SQL.
- Omit the alert count from `/eve-profile` until Phase 5: drops a field the master prompt requires.

## Trade-offs
Module adapters depend on framework types, so replacing Poise touches every module. `platform-jobs` hosts a store that is not about jobs.

## Consequences
`docs/architecture/dependency-graph.md` shows `platform-eve`, `platform-discord` and `modules/accounts`. Phase 5 replaces the zero alert count. Reviews check the import rules above.

## Reconsider when
A third consumer needs short-lived Redis values (extract `platform-redis`), or a second chat transport is added (introduce a command abstraction).
