<img src="assets/icon.svg" width="64" height="64" alt="">

# EVE Companion

A personal Discord application that links your EVE Online character and sends private notifications, starting with market price alerts. Built in Rust as a modular monolith so new use cases can be added as modules.

Status: under construction. See `docs/project-status.md`.

## Build and test
```
cargo build --workspace
cargo test --workspace --all-features
bash scripts/check-docs.sh
```
Toolchain version is pinned in `rust-toolchain.toml`.

## Documentation
Start at [docs/README.md](docs/README.md). Instructions for contributors and coding agents: [AGENTS.md](AGENTS.md).
