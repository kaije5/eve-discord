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

## Discord and the EVE callback (Phase 3)
- Start-up logs in to Discord and registers the global commands before anything else runs. A refused bot token or application id stops the app with a `discord login failed` message (no token in it). Set `EVE_COMPANION__DISCORD__DEV_GUILD_ID` while developing: commands then appear in that guild immediately; global commands can take up to an hour.
- The app opens an outbound gateway connection to Discord and calls `login.eveonline.com`. It needs outbound HTTPS and nothing else inbound except the callback.
- The EVE callback is served by the same HTTP listener on the path of `EVE_COMPANION__EVE__REDIRECT_URI` (default `/auth/callback`). The URL registered in the EVE developer application must equal `EVE_COMPANION__EVE__REDIRECT_URI` exactly. Publish only that path to the internet; `/healthz` needs no public exposure.
- Tailscale Funnel (owner's host, port 10000) publishes only the callback path, so `/healthz` and every other path stay private (404 from Funnel):
  `tailscale funnel --bg --https=10000 --set-path=/auth/callback http://127.0.0.1:8766/auth/callback`
  The app must listen on `127.0.0.1:8766` (`EVE_COMPANION__APP__BIND_ADDR=127.0.0.1:8766`) and `EVE_COMPANION__EVE__REDIRECT_URI=https://hacktop.halfmoon-justitia.ts.net:10000/auth/callback`. Funnel terminates TLS with a managed certificate. Disable with `tailscale funnel --https=10000 off`. Port 443 is used by another service on this host.
- The image build copies `modules/` as well as `crates/`.

## Planned (Phase 7)
Compose with the application, Redis (AOF, not published) and a SQLite volume; public HTTPS for the EVE SSO callback through Tailscale Funnel on port 10000 (443 is already used on the owner's host); WAL-safe backups.
