# ADR 0019: Vendored serenity on a supported WebSocket stack

## Status
Accepted and implemented in Phase 3.

## Context
`serenity` 0.12.5 is the newest release and pins `tokio-tungstenite` 0.21, which pulls `rustls` 0.22.4 and `rustls-webpki` 0.102.8. `cargo audit` (a required CI job) reports seven vulnerabilities in those two crates (RUSTSEC-2026-0346, -0349, -0382, -0049, -0104, -0099, -0098). The advisories list no patched 0.22 or 0.102 release: the fixes are in `rustls` 0.23.46 and `rustls-webpki` 0.103. `poise` 0.7.1 requires `serenity` 0.12. The only gateway client in the approved stack therefore carried known TLS vulnerabilities on its connection to Discord.

## Decision
Vendor `serenity` 0.12.5 in `vendor/serenity` and apply it with `[patch.crates-io]`. The copy differs from the published crate in two ways only:
- `tokio-tungstenite` 0.30 instead of 0.21, which uses `rustls` 0.23. The code changes are limited to `src/gateway` (`CloseFrame` has no lifetime, `Message::Text` holds `Utf8Bytes`, `WebSocketConfig` is built with its builder, and the URL is passed as `&str`).
- Lint attributes in `src/lib.rs` relaxed so the vendored crate does not print warnings.
The workspace excludes `vendor/`, so fmt, clippy and tests do not run on it. `platform-discord` installs the `aws-lc-rs` TLS provider at start-up (`install_tls_provider`), because the build now contains both `ring` and `aws-lc-rs` and `rustls` refuses to choose.

## Alternatives
- Ignore the advisories in an audit config. Rejected: the gateway is a long-lived connection to the internet, and ignoring hides real findings in a required check.
- `serenity` and `poise` from their `next` branches (reqwest 0.13, tokio-tungstenite 0.30). Rejected for now: unreleased git dependencies and a large API migration of the Discord glue.
- `native_tls_backend` (OpenSSL). Rejected: breaks the approved "rustls, no OpenSSL" rule and adds a system library to the image.
- A fork on GitHub. Rejected: needs a repository outside this project; the vendored directory is the same thing with the change visible in review.

## Trade-offs
Roughly 3 MB of third-party source in the repository, which we must keep in step with upstream. Security fixes to `serenity` are not picked up automatically.

## Consequences
`rustls` 0.22, `tokio-rustls` 0.25 and `rustls-webpki` 0.102 are gone from the build. Two reqwest versions (0.12 inside serenity, 0.13 in `platform-eve`) remain, both on `rustls` 0.23. The Docker build copies `vendor/`. The live gateway connection was checked with a real bot token on 2026-12-15 (TLS session established, no panic).

## Reconsider when
`serenity` and `poise` release versions that depend on `tokio-tungstenite` 0.26 or newer and `reqwest` 0.13. Then delete `vendor/serenity` and the patch entry.
