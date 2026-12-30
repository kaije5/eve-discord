#!/usr/bin/env bash
# A stand-in for `docker compose` that supports only the verbs scripts/backup.sh and
# scripts/restore.sh use, aimed at one disposable PostgreSQL container of the rehearsal
# (scripts/rehearse-cutover.sh). It lets the real scripts run unchanged against a throwaway server.
#
#   REHEARSAL_PG      name of the PostgreSQL container (required)
#   REHEARSAL_DB      database the rendered configuration names, which backup.sh dumps (required for `config`)
#   REHEARSAL_ENGINE  podman (default) or docker
#
# The password in the rendered URL is a fixed placeholder: it is never a credential.
set -eu
engine=${REHEARSAL_ENGINE:-podman}
pg=${REHEARSAL_PG:?REHEARSAL_PG is not set}
verb=${1:?usage: compose-shim.sh ps|exec|config ...}
shift
case "$verb" in
  ps) "$engine" ps --filter "name=^${pg}\$" --filter status=running -q ;;
  exec)
    [ "${1:-}" = -T ] && shift
    [ "${1:-}" = postgres ] && shift
    exec "$engine" exec -i "$pg" "$@" ;;
  config)
    printf 'services:\n  companion:\n    environment:\n      EVE_COMPANION__DATABASE__URL: postgres://eve_companion:placeholder@postgres:5432/%s\n' "${REHEARSAL_DB:?REHEARSAL_DB is not set}" ;;
  *) echo "compose-shim: unsupported verb: $verb" >&2; exit 2 ;;
esac
