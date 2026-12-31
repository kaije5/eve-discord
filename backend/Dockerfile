# syntax=docker/dockerfile:1

# The Go backend image (ADR 0040). It is independent of the Rust image: build from the repository
# root, because it carries the web shell and the shared SQL history.
#
#   docker build -f backend/Dockerfile -t eve-companion-go:local .

# The web shell is built once here; the runtime image carries only the static files, no Node.
# The pnpm version equals "packageManager" in apps/web/package.json.
FROM node:24.24.0-bookworm-slim AS web
RUN npm install --global pnpm@10.34.6
WORKDIR /web
COPY apps/web/package.json apps/web/pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY apps/web ./
RUN pnpm build

# Keep this version equal to the `go` directive in backend/go.mod (CI reads go.mod).
FROM golang:1.26.12-bookworm AS builder
WORKDIR /src/backend
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=readonly
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend ./
RUN go build -trimpath -ldflags='-s -w' -o /out/companion ./cmd/companion

# No shell, no package manager: the binary, the CA bundle, the shared migrations and the web shell.
FROM gcr.io/distroless/static-debian12:nonroot AS runtime
# Links the package to this repository, which lets the workflow token create it on first push.
LABEL org.opencontainers.image.source="https://github.com/kaije5/eve-discord"
WORKDIR /app
COPY --from=builder /out/companion /usr/local/bin/companion
# One migration history for both backends. The runner refuses a file that differs from the
# checksums compiled into the binary.
COPY migrations/postgres /app/migrations/postgres
# Read at start only when EVE_COMPANION__WEB__ENABLED=true (default directory: web).
COPY --from=web /web/dist /app/web
USER 65532:65532
ENV EVE_COMPANION__APP__BIND_ADDR=0.0.0.0:8080
EXPOSE 8080
STOPSIGNAL SIGTERM
# The port follows the configured bind address, so overriding it keeps the check working.
HEALTHCHECK --interval=30s --timeout=4s --start-period=10s --retries=3 CMD ["companion", "healthcheck"]
ENTRYPOINT ["companion"]
