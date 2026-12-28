# Dependency graph

> **Go migration ([ADR 0040](../adr/0040-go-backend-migration.md)).** This document describes the Rust backend (L02 reference). The Go replacement in `backend/` follows the same boundaries with checked package imports; its rules are added in G01. Both backends share the PostgreSQL schema.

Authoritative source for crate dependency rules and the current graph.

Status: updated for Phase 5 ([ADR 0018](../adr/0018-phase-3-adapters-and-ports.md), [ADR 0022](../adr/0022-shared-discord-data-and-cross-module-ports.md)). Rules: modules depend on `kernel` and platform crates, never on each other; `kernel` depends on no platform crate; `redis` only in `platform-jobs`; `sqlx` only in `platform-storage` and a module's `sqlite` adapter folder; `poise` and `serenity` only in `platform-discord` and a module's `discord` adapter folder; `reqwest` only in `platform-eve` (and through serenity in `platform-discord`). A module's domain and application code import none of them.

```mermaid
graph TD
    companion[apps/companion] --> kernel
    companion --> platform-storage
    companion --> platform-jobs
    companion --> observability
    platform-jobs --> kernel
    platform-jobs --> platform-storage
    platform-storage --> kernel
    companion --> platform-eve
    companion --> platform-discord
    companion --> accounts[modules/accounts]
    accounts --> kernel
    accounts --> platform-storage
    accounts --> platform-eve
    accounts --> platform-discord
    companion --> market-data[modules/market-data]
    market-data --> kernel
    market-data --> platform-storage
    market-data --> platform-eve
    companion --> grants[modules/grants]
    grants --> kernel
    grants --> platform-storage
    grants --> platform-eve
    grants --> platform-jobs
    companion --> inventory[modules/inventory]
    inventory --> kernel
    inventory --> platform-storage
    inventory --> platform-eve
    companion --> contracts[modules/contracts]
    contracts --> kernel
    contracts --> platform-storage
    contracts --> platform-eve
    companion --> finance[modules/finance]
    finance --> kernel
    finance --> platform-storage
    finance --> platform-eve

    companion --> planning[modules/planning]
    planning --> kernel
    planning --> platform-storage

    companion --> logistics[modules/logistics]
    logistics --> kernel
    logistics --> platform-storage
    logistics --> platform-discord
    companion --> industry[modules/industry]
    industry --> kernel
    industry --> platform-storage
    companion --> market-alerts[modules/market-alerts]
    market-alerts --> kernel
    market-alerts --> platform-storage
    market-alerts --> platform-discord
    platform-eve --> kernel
    platform-discord --> kernel
```
Modules (`modules/*`) depend on `kernel` and the platform crates only. The Phase 3 crates are planned; they appear in the graph before they exist.
