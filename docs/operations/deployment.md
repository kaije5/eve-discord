# Deployment

Authoritative source for deployment topology, the container image and the public HTTPS callback.

Status: container image implemented in Phase 1. Docker Compose, Redis with AOF, backups and the Funnel setup are planned, Phase 7.

## Container image (Phase 1)
Build: `docker build -t eve-companion:dev .` (podman works the same).
- Multi-stage: `rust:1.99.1-bookworm` builder, `debian:bookworm-slim` runtime. The builder tag pins the toolchain.
- Runs as a non-root user (UID 10001); only `/app/data` is writable.
- Listens on `0.0.0.0:8080` inside the container (`EVE_COMPANION__APP__BIND_ADDR` set in the image). Publish it to a host address of your choice.
- `HEALTHCHECK` fetches `/healthz` through bash's `/dev/tcp`, so the image needs no extra packages. Podman ignores `HEALTHCHECK` in OCI format; build with `--format docker` there.
- No secrets are baked in. Pass every `EVE_COMPANION__*` variable at run time, including `EVE_COMPANION__APP__ENVIRONMENT` (required; set `production` for real deployments so `https` URLs are enforced) (`docs/operations/configuration.md`).
- Graceful stop: `STOPSIGNAL SIGTERM`; the process drains for up to `APP__SHUTDOWN_TIMEOUT_SECS`. Set the container stop timeout above that value.
- Size at the Phase 1 build: about 81 MB.

## Planned (Phase 7)
Compose with the application, Redis (AOF, not published) and a SQLite volume; public HTTPS for the EVE SSO callback through Tailscale Funnel on port 10000 (443 is already used on the owner's host); WAL-safe backups.
