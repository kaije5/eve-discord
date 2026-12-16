# syntax=docker/dockerfile:1

# Builder image tag pins the Rust toolchain (rust-toolchain.toml is not copied on purpose).
FROM rust:1.99.1-bookworm AS builder
WORKDIR /src
COPY Cargo.toml Cargo.lock ./
COPY apps ./apps
COPY crates ./crates
COPY modules ./modules
COPY vendor ./vendor
COPY migrations ./migrations
RUN cargo build --release --locked -p companion

FROM debian:bookworm-slim AS runtime
# bash is already present in the base image and is used by the health check below.
# ca-certificates: the TLS client (rustls platform verifier) needs the system trust store; without
# it the EVE SSO client cannot be built and the app exits at start (found by compose-smoke.sh).
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --home-dir /app --shell /usr/sbin/nologin app \
    && mkdir -p /app/data \
    && chown app:app /app/data
WORKDIR /app
COPY --from=builder /src/target/release/companion /usr/local/bin/companion
USER 10001
# Non-secret defaults; secrets and URLs come from the environment at run time.
ENV EVE_COMPANION__APP__BIND_ADDR=0.0.0.0:8080
EXPOSE 8080
STOPSIGNAL SIGTERM
# The port follows the configured bind address, so overriding it keeps the check working.
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
    CMD ["bash", "-c", "exec 3<>/dev/tcp/127.0.0.1/${EVE_COMPANION__APP__BIND_ADDR##*:} && printf 'GET /healthz HTTP/1.0\\r\\n\\r\\n' >&3 && grep -q ' 200 ' <&3"]
ENTRYPOINT ["companion"]
