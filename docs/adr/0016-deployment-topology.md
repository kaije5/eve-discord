# ADR 0016: Deployment topology

## Status
Accepted and implemented in Phase 7 (`compose.yaml`, `Dockerfile`).

## Context
The MVP runs on one Linux host; the EVE SSO callback needs public HTTPS (master prompt 26; design section 3).

## Decision
Docker Compose with the application, Redis (AOF, not exposed) and a SQLite volume. A multi-stage image runs as a non-root user with a health check. Public HTTPS for the callback uses Tailscale Funnel on the owner's host, port 10000 because 443 is in use there; Funnel terminates TLS, so no reverse proxy is included.

## Alternatives
Kubernetes (excluded); a cloud reverse proxy with a domain (not available yet); a bare process (no isolation, harder restore).

## Trade-offs
Availability depends on the host and its Funnel staying up.

## Consequences
Backups must be WAL-safe; Redis state is rebuildable. Deployment steps live in `docs/operations/deployment.md`.

## Reconsider when
Multi-host operation, a managed domain, or uptime needs beyond one host.
