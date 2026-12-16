#!/usr/bin/env bash
set -euo pipefail
version=$(sed -n 's/^version = "\(.*\)"/\1/p' Cargo.toml)
if [[ ! $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
   [[ $1 != "v$version" && ! $1 =~ ^v${version//./[.]}-rc\.[1-9][0-9]*$ ]]; then
  echo "Expected v$version or v$version-rc.N (positive N)" >&2
  exit 1
fi
