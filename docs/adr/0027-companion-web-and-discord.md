# ADR 0027: Web and Discord share EVE Companion services

## Status
Accepted direction, 2026-12-16. Browser identity amended by [ADR 0028](0028-web-first-workspaces-and-eve-sign-in.md) (EVE SSO sign-in, workspace-owned data, Discord optional). Not yet implemented.

## Context
The [expansion](../product/expansion-roadmap.md) needs inventory paste, detailed review and manifests as well as fast Discord actions. The personal MVP has no dashboard requirement. ADRs 0002–0007 and 0022 already separate adapters, services and durable state.

## Decision
Add a React/TypeScript frontend built by Vite. Build tooling only: no Node production service. Serve assets and HTTP routes from the existing Rust/Axum application. Keep SQLite authoritative, Redis rebuildable, and a single transactional outbox. Both adapters invoke the same module services; cross-module dependencies use kernel ports/events. Use Discord identity for the browser and the existing linked EVE character model. Preserve personal installs and existing commands.

## Alternatives
A separate logistics backend would duplicate identity, pricing and synchronization. Discord alone makes comparing long inventories cumbersome. A second production web runtime adds deployment and authentication boundaries without a current need.

## Trade-offs
Adds build dependencies, browser security work, accessible UI testing and asset versioning. A shared process needs explicit isolation between public browser routes and operational endpoints.

## Consequences
Pin build tools and lock dependencies. Document the build-only exception before adding dependencies. Keep accounts identity-only until a scoped feature is approved under ADR 0012. Enforce organization and resource permissions in services, not UI visibility. No direct module imports or production database migration to another engine.

## Reconsider when
Measured scaling or availability constraints require independent deployment, or a supported deployment cannot build or ship static assets.