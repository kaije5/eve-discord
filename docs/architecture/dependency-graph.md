# Dependency graph

Authoritative source for crate dependency rules and the current graph.

Status: updated in Phase 2. Rules: modules depend on `kernel` and platform crates, never on each other; `kernel` depends on no platform crate; only `platform-storage` imports `sqlx` and only `platform-jobs` imports `redis`.

```mermaid
graph TD
    companion[apps/companion] --> kernel
    companion --> platform-storage
    companion --> platform-jobs
    companion --> observability
    platform-jobs --> kernel
    platform-jobs --> platform-storage
    platform-storage --> kernel
```
Modules (`modules/*`, from Phase 3) will depend on `kernel` and the platform crates only.
