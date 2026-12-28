# Getting started

> **Go migration ([ADR 0040](../adr/0040-go-backend-migration.md)).** This document describes the Rust backend (L02 reference). The Go replacement in `backend/` follows the same boundaries with checked package imports; its rules are added in G01. Both backends share the PostgreSQL schema.

Authoritative source for toolchain setup and the first build.

Status: implemented in Phase 1.

## Prerequisites
- `rustup`. The toolchain is pinned in `rust-toolchain.toml` (1.99.1 with `rustfmt` and `clippy`); the first `cargo` command installs it.
- For Phase 2 and later: a local Redis (`redis-server`, or a container) for integration tests.
- Optional: `podman` or `docker` to build the image.

## Build, test, run
```
cargo build --workspace
cargo test --workspace --all-features
bash scripts/check-docs.sh
```
Run the service locally:
```
cp .env.example .env        # then edit .env
openssl rand -base64 32     # put the result in EVE_COMPANION__SECURITY__ENCRYPTION_KEY
cargo run -p companion
curl -s localhost:8080/healthz   # prints: ok
```
Press Ctrl-C (or send SIGTERM) to stop; the process exits 0 after in-flight requests finish. Press Ctrl-C again to stop at once (exit 130). `.env` is git-ignored. Configuration keys: `docs/operations/configuration.md`.

## Before opening a change
Run the four CI commands from `AGENTS.md`. Behavior changes update the matching document in `docs/`.
