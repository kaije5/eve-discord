#!/usr/bin/env bash
# Offline checks of release tag policy and production Compose rendering.
set -euo pipefail
cd "$(dirname "$0")/.."
version=$(sed -n 's/^version = "\(.*\)"/\1/p' Cargo.toml)
for tag in "v$version" "v$version-rc.1"; do
  bash scripts/release-tag.sh "$tag"
done
for tag in latest "v$version-rc.0" "v$version-rc.1-extra" "v$version.1" "v${version//./x}"; do
  if bash scripts/release-tag.sh "$tag" 2>/dev/null; then
    echo "Unexpected release tag accepted: $tag" >&2
    exit 1
  fi
done
export COMPANION_ENV_FILE=.env.example
# Compose needs the variable to render; this value protects nothing.
export POSTGRES_PASSWORD=check-only-not-a-secret
image="ghcr.io/kaije5/eve-discord@sha256:$(printf '%064d' 1)"
COMPANION_IMAGE="$image" docker compose config --images | grep -Fx "$image"
COMPANION_IMAGE='' docker compose config --images | grep -Fx eve-companion:local
