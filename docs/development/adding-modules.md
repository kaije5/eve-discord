# Adding modules

Authoritative source for how to add a new use-case module.

Status: Phase 3 rules recorded; the full walkthrough follows once `modules/accounts` exists.

## Boundaries
A module crate keeps `domain` and `application` code free of `sqlx`, `poise`, `serenity`, `redis` and `reqwest`. SQLite code lives in a `sqlite` folder and Discord command code in a `discord` folder ([ADR 0018](../adr/0018-phase-3-adapters-and-ports.md)). A module reaches other modules and platform services only through `kernel` ports.
