# Contributing

Read `AGENTS.md` first; it applies to people and coding agents alike.

Before opening a pull request run:

```
cargo fmt --all -- --check
cargo clippy --workspace --all-targets --all-features -- -D warnings
cargo test --workspace --all-features
cargo build --workspace --release --locked
bash scripts/check-docs.sh
```

Write tests first, update the documentation that describes any behavior you change, and add an ADR for architectural decisions.
