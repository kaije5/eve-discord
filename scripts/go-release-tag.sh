#!/usr/bin/env bash
# Validates the tag of a Go image release: go-v<major>.<minor>.<patch> or go-v<..>-rc.<N>
# (N positive). The Rust release tags (v*) are validated by release-tag.sh and never match here.
set -euo pipefail
tag=${1:?usage: go-release-tag.sh <tag>}
if [[ ! $tag =~ ^go-v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[1-9][0-9]*)?$ ]]; then
  echo "Expected go-vX.Y.Z or go-vX.Y.Z-rc.N (positive N), got: $tag" >&2
  exit 1
fi
