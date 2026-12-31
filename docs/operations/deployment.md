# Deployment

Authoritative source for deployment topology, the container image and the public HTTPS callback.

Status: container image (Phase 1), Compose deployment with Redis AOF and backups (Phase 7) implemented. The Funnel setup is a manual step on the owner's host.

## Container image
Build: `docker build -f backend/Dockerfile -t eve-companion-go:local .` from the repository root (podman works the same).
- Multi-stage: the web assets and a static Go binary (`CGO_ENABLED=0`) on a distroless, non-root base (uid 65532). The migration files are copied into the image. The Go toolchain version is pinned in `backend/go.mod`.
- Listens on `0.0.0.0:8080` inside the container. Publish it to a host address of your choice.
- The container health check is `companion healthcheck`, which calls `/healthz` on the configured bind port; no shell or extra package is needed.
- No secrets are baked in. Pass every `EVE_COMPANION__*` variable at run time, including `EVE_COMPANION__APP__ENVIRONMENT` (required; set `production` for real deployments so `https` URLs are enforced) ([configuration](configuration.md)).
- Graceful stop: SIGTERM; the process drains for up to `APP__SHUTDOWN_TIMEOUT_SECS`. `compose.yaml` sets a stop grace period above the default drain; raise both together.

## Discord and the EVE callback (Phase 3)
- Start-up logs in to Discord and registers the global commands before anything else runs. A refused bot token or application id stops the app with a `discord login failed` message (no token in it). Set `EVE_COMPANION__DISCORD__DEV_GUILD_ID` while developing: commands then appear in that guild immediately; global commands can take up to an hour.
- The app calls Discord and `login.eveonline.com` over outbound HTTPS. Discord commands arrive as signed HTTP interactions ([ADR 0043](../adr/0043-http-interactions-ingress.md)); see [Discord interactions](#discord-interactions). Nothing else is inbound except the callback and the interactions endpoint.
- The EVE callback is served by the same HTTP listener on the path of `EVE_COMPANION__EVE__REDIRECT_URI` (default `/auth/callback`). The URL registered in the EVE developer application must equal `EVE_COMPANION__EVE__REDIRECT_URI` exactly. Publish only that path to the internet; `/healthz` needs no public exposure.
- Tailscale Funnel (owner's host, port 10000) publishes only the callback path, so `/healthz` and every other path stay private (404 from Funnel):
  `tailscale funnel --bg --https=10000 --set-path=/auth/callback http://127.0.0.1:8766/auth/callback`
  The app must listen on `127.0.0.1:8766` (`EVE_COMPANION__APP__BIND_ADDR=127.0.0.1:8766`) and `EVE_COMPANION__EVE__REDIRECT_URI=https://hacktop.halfmoon-justitia.ts.net:10000/auth/callback`. Funnel terminates TLS with a managed certificate. Disable with `tailscale funnel --https=10000 off`. Port 443 is used by another service on this host.

## Web sign-in (P01, off by default)
Set `EVE_COMPANION__WEB__ENABLED=true` to expose `/api/v1` (see [web API](../integrations/web-api.md)). Redis must be reachable (sessions live there). `EVE_COMPANION__EVE__REDIRECT_URI` must be on the same origin as `EVE_COMPANION__APP__PUBLIC_BASE_URL` and its path must not start with `/api/`; start-up fails otherwise. The image contains the built web shell in `/app/web` (the default `EVE_COMPANION__WEB__ASSETS_DIR`); a run outside the image needs `pnpm build` in `apps/web` and the setting pointing at `apps/web/dist`. Serve the public URL over https so the `__Host-` cookies are `Secure`. Members linked before this change run `/eve-login` once before web sign-in. See [client addresses behind a proxy](#client-addresses-behind-a-proxy) before exposing the web routes. Take a backup before the first start: migration `0011` rewrites the account tables ([backup](backup-restore.md)).

### Client addresses behind a proxy
Sign-in starts are limited per client address (`WEB__SIGN_IN_PER_ADDRESS_PER_MINUTE`, default 20) as well as globally. The address is the one of the TCP connection. A reverse proxy, Tailscale Funnel or the Compose port mapping makes every visitor arrive from the same address, so without configuration they share one budget of 20 starts a minute. To count visitors separately, list the proxy in `EVE_COMPANION__WEB__TRUSTED_PROXIES` (for example `127.0.0.1`, or the Docker bridge gateway for the Compose port mapping) and make sure it sends `X-Forwarded-For` with the client address. Only requests that arrive from a listed proxy have their header read, from the right, so a client cannot choose its own address by sending the header itself. Do not list a range that internet clients can connect from. The header name is fixed. Whether Tailscale Funnel on the owner's host sends `X-Forwarded-For`, and from which local address it connects, has not been checked; check it before relying on per-visitor budgets there ([project status](../project-status.md)).

## Docker Compose
`compose.yaml` runs the one-shot `migrate` service, the application, PostgreSQL and Redis. Podman works through `docker compose` (compose provider). Production on HACKTOP runs the same images under rootless Podman as `eve-go-companion`, `eve-companion-postgres-1` and `eve-companion-redis-1`.

Setup:
1. Copy `.env.example` to `.env`, set `POSTGRES_PASSWORD` (`openssl rand -hex 32`: it is placed in a URL, so keep it URL-safe) and fill in the `EVE_COMPANION__*` values ([configuration](configuration.md)). The file holds secrets: keep it out of git and readable only by the operator. Use another file with `COMPANION_ENV_FILE=/path`.
2. `docker compose --env-file .env up -d --build`.
3. Check: `docker compose ps` (services `healthy`; `migrate` exited 0) and `curl -s http://127.0.0.1:8766/readyz`.

What the file sets (and what you should not override):
- **PostgreSQL**: `postgres:17`, role `eve_companion`, database `${COMPANION_DB_NAME:-eve_companion}`, page checksums on, no published port, on the `backend` network.
- **Redis**: `redis:7.4`, append-only file on (`appendfsync everysec`, no RDB snapshots), no published port. Redis loss is survivable by design: PostgreSQL is the source of truth and unfinished work is republished from it ([Redis](../architecture/redis.md)). `bash scripts/verify-go-recovery.sh` proves it on a copy.
- **Migrations**: the `migrate` service runs `companion migrate` once and exits; the application starts after it finished and does not migrate itself. There is one designated migrator per environment.
- **Host port**: `127.0.0.1:${COMPANION_HOST_PORT:-8766}` maps to container port 8080, the address the Funnel command above expects. Loopback only, so `/readyz` and `/metrics` are not reachable from the network.
- **Database switch**: to start a restored database, set `COMPANION_DB_NAME` to its name and select a fresh Redis namespace ([backup and restore](backup-restore.md)). The old database stays in the volume as the rollback.
- **Hardening**: non-root, read-only root file system with a tmpfs `/tmp`, all capabilities dropped, `no-new-privileges`.
- **Restarts**: `restart: unless-stopped`; a fatal start-up error makes the container restart in a loop, so read the logs.

### Upgrade and rollback
- Upgrade: take a backup (`scripts/backup.sh`), `git pull`, `docker compose --env-file .env up -d --build`. The `migrate` service applies migrations first; they are forward-only.
- Rollback of the image: only safe while no new migration has been applied. After a migration, roll back by restoring the backup taken before the upgrade into a new database (`docs/operations/backup-restore.md`) and starting the previous image.
- Never edit an applied migration (`docs/architecture/database.md`).

### Resources
No limits are set in `compose.yaml`. Measured usage and the recommended host size are in `docs/development/testing.md#capacity-and-recovery-measurements`.

### Compose smoke test
`bash scripts/go-smoke.sh` builds the image and starts an isolated project (own network, containers and data volume, removed afterwards) with fake credentials: migrate once, serve, probes, refusal of an unmigrated database, backup, restore, graceful stop. It is the `compose-smoke` job of CI.

## The Go backend

[ADR 0040](../adr/0040-go-backend-migration.md) replaced the Rust backend; [ADR 0045](../adr/0045-retire-the-rust-backend.md) records its retirement. Details of the process follow.

- **Image.** `backend/Dockerfile` builds the web assets and a static Go binary (`CGO_ENABLED=0`) and ships them on a distroless, non-root base (uid 65532). The migration files are copied into the image. The container health check is `companion healthcheck`, which calls `/healthz` on the configured bind port.
- **Backup and restore scripts.** `scripts/backup.sh` and `scripts/restore.sh` work against it with `COMPOSE="docker compose --env-file .env"`.
- **Entry point.** `companion` with no argument serves. `companion healthcheck` probes the running server. `companion migrate` applies the migrations and exits. The service refuses to start with a feature switched on that the Go build does not implement yet, and with any mandatory setting missing. Errors name the key, never the value.
- **Migrations.** There is one history, `migrations/postgres/`, inherited from the Rust era. The Go runner reads those files, records `_sqlx_migrations` rows in the SQLx layout (version, description, SHA-384 of the file, success) and takes the SQLx advisory lock, so a database written by the Rust build continues unchanged. Each migration runs in one transaction with its history row. A failed row, a changed checksum or a version this build does not ship stops the run before anything is applied; the error never contains SQL. The files must also match the checksum list built into the binary (`internal/platform/migrate/manifest.json`), so a wrong directory cannot change the schema behind the code. **Designate one migrator per environment:** in `compose.go.yaml` that is the `migrate` service (`companion migrate`), and the application runs with `EVE_COMPANION__DATABASE__MIGRATE_ON_START=false`, which only verifies that the database is complete and refuses to start otherwise. A single-process setup can leave the default (`true`).
- **Backup and restore.** `scripts/backup.sh` and `scripts/restore.sh` need no change: the restore check compares the stored SHA-384 of every migration with the shipped files, which is exactly what the Go runner compares at start. `scripts/go-smoke.sh` runs both against the Go deployment and starts `companion migrate` on the restored database.
- **Probes.** `/healthz` (process is up), `/readyz` (PostgreSQL and Redis answer) and `/metrics` (Prometheus text, no per-user labels). The `/api/v1/monitoring` routes need an authorizer that is not wired in the Go build; they answer 404, as an unknown API route does. The sampler itself runs (`SampleMonitoring`, every minute) and `/metrics` carries its fixed families.
- **Job engine.** The process runs the outbox dispatcher, the scheduler and the worker supervisor (ADR 0042). They start with the process, stop before the database connections close, and take their settings from the `WORKERS__*` and `REDIS__*` keys. The Go build registers every job type of `contracts/messages/registry.json`; four recurring maintenance schedules exist in every process (`retention`, `monitoring-sample`, `sde-sync`, and `grants-rotate-keys` while grants are on or a purge is owed), and `/metrics` shows `outbox_pending`, `jobs_*` and `workers_active`.
- **Work evidence.** `companion work-report` prints, as one line of JSON, the outbox rows by status and queue (with the age of the oldest), the job attempts by status and type, the enabled schedules, and Redis's queue depths, delayed retries and dead letters. It reads only, applies no migration and stays useful when Redis is down (`"available":false`). Run it before and after a restore: `docker compose --env-file .env run --rm --no-deps companion work-report` (the image's entry point is already `companion`).
- **Recovery after a restore.** Restore into a new database and start with a fresh `EVE_COMPANION__REDIS__KEY_NAMESPACE`, as [backup and restore](backup-restore.md) says. The dispatcher sees the new namespace has no epoch marker, marks every published row whose job has not finished as pending, and the supervisor closes attempts left running by the old process once they are older than the longest handler timeout plus the lease lifetime. Finished work is not repeated; interrupted work runs once more at most, so handlers must be idempotent by their key.
- **Stopping.** SIGTERM stops accepting connections and drains requests for `EVE_COMPANION__APP__SHUTDOWN_TIMEOUT_SECS`; after that, connections are closed with a 503 and the process exits non-zero.

## Registry deployment

On HACKTOP (Linux amd64), use a checkout of the matching release tag. Keep the private environment file outside the checkout with mode 0600. Set production mode, JSON logs, the HTTPS Funnel base URL and exact callback above, real Discord and EVE credentials, a contact user agent and a unique encryption key. Keep the key across upgrades. Use a dedicated test Discord application for a private candidate.

Log in to ghcr.io as the operator with a classic token limited to `read:packages` using `docker login ghcr.io -u kaije5` (Podman on HACKTOP). Supply the digest from the successful tag run when prompted below. Keep these exports for backup and maintenance commands.

```bash
export COMPANION_ENV_FILE="$HOME/.config/eve-companion/production.env"
export COMPOSE="docker compose --env-file $COMPANION_ENV_FILE"
read -r -p 'Image digest (sha256:...): ' digest
export COMPANION_GO_IMAGE="ghcr.io/kaije5/eve-discord-go@$digest"
$COMPOSE pull migrate companion &&
  $COMPOSE up -d --no-build &&
  curl --retry 15 --retry-connrefused --retry-delay 2 -fsS http://127.0.0.1:8766/readyz
```

Check all three services and run the live checklist. For upgrades take a backup first (`COMPOSE="docker compose --env-file $COMPANION_ENV_FILE" bash scripts/backup.sh`), record the old tag and digest, then repeat with the new checkout and digest. Follow the migration restrictions under [upgrade and rollback](#upgrade-and-rollback). Stop a failed first deployment with `$COMPOSE down` and preserve volumes. Never use `--build` with a registry reference.

### Discord interactions
The Go backend receives Discord commands as signed HTTP interactions ([ADR 0043](../adr/0043-http-interactions-ingress.md)). Set `EVE_COMPANION__DISCORD__PUBLIC_KEY` (the public key from the application's page in the Discord developer portal; it is not a secret) in the environment file, make `/discord/interactions` reachable from the internet over HTTPS, and only then set the application's "Interactions Endpoint URL" in the developer portal. Discord checks the endpoint when the URL is saved, so the backend must already be running with the key.
