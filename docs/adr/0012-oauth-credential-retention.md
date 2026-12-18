# ADR 0012: OAuth credential retention

## Status
Accepted and implemented in Phase 3: login keeps no access or refresh token, and the encryption key stays unused. Retention is reconsidered when a feature needs scopes.

## Context
The MVP needs identity only; public market data needs no token (master prompt 11.6, 16; `docs/research/eve-sso.md`).

## Decision
Do not retain refresh tokens unless a feature requires scopes. If a zero-scope login is unsupported, request the smallest scope and discard the token. Any retained token is encrypted with an authenticated cipher using a key held outside SQLite, and refreshed under a per-character lease.

## Alternatives
Store all tokens by default (larger blast radius if the database leaks).

## Trade-offs
Future scoped features must reintroduce retention deliberately.

## Consequences
Unlinking removes stored credentials and revokes them when the endpoint allows.

## Reconsider when
A feature needs authenticated ESI access.

## Update 2026-12-18
P02 revisits this decision for features that need scopes: see [ADR 0029](0029-credential-retention-and-grants-module.md). Identity-only login still keeps no token.
