# syntax=docker/dockerfile:1

# The web shell is built once here; the runtime image carries only the static files, no Node.
# The pnpm version equals "packageManager" in apps/web/package.json.
FROM node:24.24.0-bookworm-slim AS web
RUN npm install --global pnpm@10.34.6
WORKDIR /web
COPY apps/web/package.json apps/web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY apps/web ./
RUN pnpm build

# Builder image tag pins the Rust toolchain (rust-toolchain.toml is not copied on purpose).
FROM rust:1.99.1-bookworm AS builder
WORKDIR /src
COPY Cargo.toml Cargo.lock ./
COPY apps ./apps
COPY crates ./crates
COPY modules ./modules
COPY contracts ./contracts
COPY vendor ./vendor
COPY migrations ./migrations
# The SQL checks run in CI against a migrated database (crates/platform-storage/tests/checked_sql.rs)
# and no query macro needs a live database here, so the image builds offline from the lockfile.
ENV SQLX_OFFLINE=true
RUN cargo build --release --locked -p companion

FROM debian:bookworm-slim AS runtime
# bash is already present in the base image and is used by the health check below.
# ca-certificates: the TLS client (rustls platform verifier) needs the system trust store; without
# it the EVE SSO client cannot be built and the app exits at start (found by compose-smoke.sh).
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --home-dir /app --shell /usr/sbin/nologin app
WORKDIR /app
COPY --from=builder /src/target/release/companion /usr/local/bin/companion
# Read at start only when EVE_COMPANION__WEB__ENABLED=true (default directory: web).
COPY --from=web /web/dist /app/web
USER 10001
# Non-secret defaults; secrets and URLs come from the environment at run time.
ENV EVE_COMPANION__APP__BIND_ADDR=0.0.0.0:8080
EXPOSE 8080
STOPSIGNAL SIGTERM
# The port follows the configured bind address, so overriding it keeps the check working.
HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
    CMD ["bash", "-c", "exec 3<>/dev/tcp/127.0.0.1/${EVE_COMPANION__APP__BIND_ADDR##*:} && printf 'GET /healthz HTTP/1.0\\r\\n\\r\\n' >&3 && grep -q ' 200 ' <&3"]
ENTRYPOINT ["companion"]
