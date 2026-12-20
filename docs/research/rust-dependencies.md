# Rust dependency research

Status: Phase 0. Versions from `cargo info` on 2026-12-14, toolchain `rustc 1.99.1` (stable). Verified = looked up in the registry, **not yet compiled together** except `poise` + `serenity` (compiled in the Discord spike). Pin exact versions and commit `Cargo.lock` once the workspace exists. Set `rust-version` in the workspace to the highest MSRV below.

## Selected baseline

| Need | Crate | Version | MSRV | Notes |
|---|---|---|---|---|
| Runtime | `tokio` | 1.54.2 | 1.85 | |
| Discord | `poise` + `serenity` | 0.7.1 + 0.12.5 | 1.82 | Compiled in spike. `install_context` and `interaction_context` attributes exist in poise. `Http::create_dm_channel` exists in serenity. Spike proved DM delivery. |
| HTTP server | `axum` | 0.8.9 | 1.80 | |
| HTTP client | `reqwest` | 0.13.5 | 1.85 | Use `rustls`, no OpenSSL |
| Serialization | `serde` | 1.0.230 | 1.71 | |
| Database | `sqlx` (sqlite, migrate, runtime-tokio) | 0.9.1 | **1.94** | Highest MSRV in the set. Spec asks for SQLx. |
| Redis | `redis` | **1.8.5** (2.0.0-rc.6 exists) | 1.88 | Use stable 1.x. `streams` feature is default. Re-evaluate 2.0 when released. |
| Decimal | `rust_decimal` | 1.43.0 | 1.67 | Money and prices only |
| Errors | `thiserror` / `anyhow` | 2.0.21 / 1.0.105 | | `anyhow` only in the app binary and tests |
| Logging | `tracing`, `tracing-subscriber` | 0.1.45, 0.3.24 | 1.71 | |
| Metrics | `metrics`, `metrics-exporter-prometheus` | 0.25.1, 0.19.0 | 1.85 | |
| HTTP mocks | `wiremock` | 0.6.5 | n/a | |
| Containers in tests | `testcontainers` | 0.29.2 | 1.89 | **Risk**: this host's `docker` is podman. Needs the podman socket. Fallback: a CI service container and a local `REDIS_URL`. |
| Property tests | `proptest` | 1.12.0 | 1.88 | |
| JWT | `jsonwebtoken` | 12.0.0 | 1.88 | Check its crypto-backend feature choice when added. |
| AEAD encryption | `chacha20poly1305` or `aes-gcm` | 0.11.0 / 0.11.1 | 1.85 | Pick one in the security design. |
| Secrets in memory | `secrecy`, `zeroize` | 0.10.3, 1.9.2 | | `secrecy` wraps tokens so `Debug` never prints them |
| Randomness | `rand` | 0.10.5 | 1.85 | Use the OS RNG for OAuth state and PKCE verifiers. Check `rand_core` version alignment with the AEAD crate. |
| Config | `figment` (0.10.19) or `config` (0.15.27) | | | Choose in the design. `dotenvy` 0.15.7 for `.env`. |
| IDs, time | `uuid` 1.29.3, `time` 0.3.55 | | 1.89, 1.88 | `chrono` 0.4.46 is already pulled in by poise; settle on one time crate in the design. |
| Outbound throttle | `governor` | 0.10.4 | n/a | For Discord and ESI client-side limits |
| Redis pool | `deadpool-redis` | 0.23.1 | n/a | Optional. `redis::aio::ConnectionManager` may suffice. |

## Compatibility notes and risks
- Highest MSRV is `sqlx` 1.94. Current stable 1.99.1 satisfies it. Pin `rust-toolchain.toml` to a stable release, not `stable`, for reproducible CI.
- `reqwest` 0.13 and `serenity` 0.12 may pull two TLS stacks or `reqwest` majors. Check `cargo tree -d` on the first workspace build and enable `rustls` consistently.
- `poise` 0.7.1 depends on `serenity` 0.12.5 only. Do not add a second `serenity` version.
- `redis` 2.0 is a release candidate. Not selected.
- `wiremock` and `testcontainers` are dev-dependencies only.
- Nothing here is a Node, Python, or Go runtime. Spec §4.1 holds.

## Open
- Compile all selected crates together in the first scaffold task and record `cargo tree -d` output in the plan.
- Choose AEAD crate, config crate, and time crate in the design doc.
- Test whether `testcontainers` works against rootless podman on this host.

## Phase 1 compile check (2026-12-15, rustc 1.99.1)
Workspace builds and passes the four CI commands with the Phase 1 set: axum 0.8.9, tokio 1.54.2, figment 0.10.19, secrecy 0.10.3, serde 1.0.230, thiserror 2.0.21, tracing 0.1.45, tracing-subscriber 0.3.24, url 2.5.9, base64, zeroize, tokio-util, dotenvy, tower and http-body-util (tests).

`cargo tree -d --workspace`: the only duplicate is `syn` 2.0.119 and 3.0.10, both pulled in through proc-macro crates (`pear_codegen` via figment, `displaydoc` and `serde_derive` via the icu crates and serde). It affects build time only, not the binary. No duplicate TLS stack or HTTP client is present yet; re-check when `reqwest`, `serenity` and `sqlx` join the workspace.

## Phase 2 compile check (2026-12-15, rustc 1.99.1)
Added: sqlx 0.9.1 (`sqlite`, `runtime-tokio`, `migrate`, `macros`), redis 1.8.5 (`tokio-comp`, `connection-manager`, `streams`, `script`), serde 1, serde_json 1, uuid 1.29.3 (`v4`, `serde`), rand 0.10.5, futures-util 0.3 (`alloc`); dev: proptest 1.12.0, tempfile 3. The workspace builds with `--locked`. `cargo tree -d --workspace` shows only `syn` 2 and 3, `hashbrown` 0.16 and 0.17, and two `futures-*` crates as duplicates. No duplicate TLS or HTTP stack exists yet; re-check when `reqwest` and `serenity` arrive.

`redis` `ConnectionManager` is one multiplexed connection, so a blocking `XREADGROUP BLOCK` would stall every other command; the job system polls instead. `std::sync::atomic::AtomicI64::try_update` needs Rust 1.95 and the workspace MSRV is 1.94, so `ManualClock` uses a `compare_exchange_weak` loop.

## Phase 3 compile check (2026-12-15, rustc 1.99.1)
Added to the workspace: reqwest 0.13.5 (`default-features = false`; `rustls`, `json`, `form`), jsonwebtoken 12.0.0 (`default-features = false`, `aws_lc_rs`), sha2 0.11; dev: wiremock 0.6.5. `reqwest` uses rustls with `aws-lc-rs`, and `jsonwebtoken` uses the same `aws-lc-rs` crate, so `platform-eve` has one crypto and TLS stack: no `ring`, no OpenSSL (the serenity gateway is covered below). `cargo tree -d --workspace` adds only `base64` 0.22 and 0.23, and `untrusted` 0.7 and 0.9, to the Phase 2 duplicates.
`jsonwebtoken` 12.0.0 is used with `default-features = false` and the `aws_lc_rs` backend (RS256 verification from JWK `n` and `e`, no PEM parsing). Its own `exp` check is off; `platform-eve` checks `exp` against the injected clock.

### Phase 3 duplicate TLS and HTTP stacks (platform-discord added)
`serenity` 0.12.5 pins `tokio-tungstenite` 0.21 and so `rustls` 0.22, which has unpatched advisories; it is vendored with `tokio-tungstenite` 0.30 ([ADR 0019](../adr/0019-vendored-serenity.md)). `cargo tree -d --workspace` still shows `reqwest` 0.12.28 (inside serenity) and 0.13.5 (`platform-eve`), `webpki-roots` 0.26 and 1.0, and both `ring` and `aws-lc-rs`, all on `rustls` 0.23. There is no OpenSSL and no native-tls. `cargo audit` runs in CI and reported no vulnerabilities on 2026-12-15 (one allowed warning: `chrono` is unmaintained).

## Phase 4 additions
- `rust_decimal` 1.43.0 (`std` only): decimal ratios in market domain code and `Isk::to_decimal`. Prices themselves are integer hundredths.
- `reqwest` feature `gzip`: the SDE `.jsonl` files are served with `content-encoding: gzip`.
- `flate2` (dev-dependency of `platform-eve`): compresses SDE fixtures in tests only.

## PostgreSQL milestone (assignment 6)
Added as a dev-dependency of `platform-storage` only: `syn` 2 (`full`, `visit`, `parsing`, `printing`, `proc-macro`) and `sha2`, for `tests/checked_sql.rs`, which reads the workspace sources to find every SQL literal ([ADR 0033](../adr/0033-postgresql-and-checked-sql.md#amendment-how-the-sql-is-checked-assignment-6)). `syn` 2.0.119 is already in the lock file through the derive macros, so no new crate enters the build and `cargo tree -d` is unchanged. Nothing reaches the release binary.
